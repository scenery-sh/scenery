package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	localagent "scenery.sh/internal/agent"
	"scenery.sh/internal/devdash"
	"scenery.sh/internal/envpolicy"
)

var localPathRouterHTMLRootRefRE = regexp.MustCompile(`\b(src|href)="(/[^"]*)"`)
var localPathRouterHTMLDevRootRefRE = regexp.MustCompile(`"(/(?:@fs/|@id/|@react-refresh|@vite/|node_modules/|src/)[^"]*)"`)
var localPathRouterJSRootImportRE = regexp.MustCompile(`((?:from|import)\s*(?:\(\s*)?["'])(/(?:@fs/|@id/|@react-refresh|@vite/|node_modules/|src/)[^"']*)(["'])`)
var localPathRouterJSRootAssetRefRE = regexp.MustCompile(`(["'])(/[^"'\\]*\.(?:avif|gif|ico|jpe?g|png|svg|webp))(["'])`)

type localPathRouterOptions struct {
	Session          localagent.Session
	PortLease        localagent.PortLease
	EdgeToken        string
	UpstreamAddr     string
	DashboardBackend localagent.Backend
	RedirectURL      string
	// DialRetry bounds how long a request waits out a restarting backend. The
	// zero value means the default policy; tests set it explicitly so they can
	// shorten the window without mutating process-wide state.
	DialRetry localDialRetryPolicy
	// Agent re-resolves the dashboard backend across an agent restart. Nil
	// means the environment's default agent, which is what every command uses;
	// tests pass their own so the router follows a specific agent rather than
	// whichever one the process environment names.
	Agent *localagent.Client
	// Listener is already bound by the worktree owner; no reserve/rebind race.
	Listener net.Listener
	// ErrorWriter receives human-readable rate-limited proxy errors. Nil defaults
	// to os.Stderr; JSONL supervisors pass io.Discard so plain text never mixes
	// into structured log streams.
	ErrorWriter io.Writer
	// OnProxyFault is called when a proxied local backend request fails so callers
	// can emit structured events and telemetry.
	OnProxyFault func(backend string, status int, errClass, phase string)
}

// localDialRetryPolicy bounds the bridged dial-retry window for one router.
type localDialRetryPolicy struct {
	Budget   time.Duration
	Interval time.Duration
	// wait and now are invocation-local test seams. Production uses the
	// cancellable timer and wall clock below; focused retry tests use them to
	// expose failed dials without adding wall-clock padding.
	wait func(context.Context, time.Duration) bool
	now  func() time.Time
}

func (p localDialRetryPolicy) orDefault() localDialRetryPolicy {
	if p.Budget <= 0 {
		p.Budget = 3 * time.Second
	}
	if p.Interval <= 0 {
		p.Interval = 200 * time.Millisecond
	}
	if p.now == nil {
		p.now = time.Now
	}
	return p
}

func (p localDialRetryPolicy) waitForRetry(ctx context.Context) bool {
	if p.wait != nil {
		return p.wait(ctx, p.Interval)
	}
	timer := time.NewTimer(p.Interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// localRouterAllowedHosts collects explicit non-loopback hostnames permitted on
// the loopback router (from configured base/redirect URLs and SCENERY_ROUTER_ALLOWED_HOSTS).
func localRouterAllowedHosts(port int, urls ...string) []string {
	seen := make(map[string]struct{})
	var extra []string
	add := func(host string) {
		host = strings.ToLower(strings.TrimSpace(host))
		if host == "" {
			return
		}
		if _, ok := seen[host]; ok {
			return
		}
		seen[host] = struct{}{}
		extra = append(extra, host)
	}
	for _, raw := range urls {
		if u, err := url.Parse(strings.TrimSpace(raw)); err == nil && u.Hostname() != "" {
			add(u.Hostname())
		}
	}
	for raw := range strings.SplitSeq(envpolicy.Get("SCENERY_ROUTER_ALLOWED_HOSTS"), ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if h, _, err := net.SplitHostPort(raw); err == nil {
			add(h)
		} else {
			add(strings.Trim(raw, "[]"))
		}
	}
	_ = port
	return extra
}

func isAllowedLoopbackHost(rawHost string, leasePort int, extraAllowed []string) bool {
	rawHost = strings.TrimSpace(rawHost)
	if rawHost == "" {
		return false
	}
	var host string
	portStr := ""
	if h, p, err := net.SplitHostPort(rawHost); err == nil {
		host = h
		portStr = p
	} else {
		host = strings.Trim(rawHost, "[]")
	}
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	isLoopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if isLoopback {
		if portStr != "" && leasePort > 0 && portStr != strconv.Itoa(leasePort) {
			return false
		}
		return true
	}
	for _, allowed := range extraAllowed {
		if strings.HasPrefix(allowed, "*.") {
			suffix := allowed[1:]
			if len(host) > len(suffix) && strings.HasSuffix(host, suffix) {
				return true
			}
			continue
		}
		if host == allowed {
			return true
		}
	}
	return false
}

func localPathRouterValidateHost(next http.Handler, leasePort int, extraAllowed []string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !isAllowedLoopbackHost(req.Host, leasePort, extraAllowed) {
			http.Error(w, "scenery: host header is not allowed on loopback router", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, req)
	})
}

func startLocalPathRouter(ctx context.Context, opts localPathRouterOptions) (func(), error) {
	session := opts.Session
	lease := opts.PortLease
	if lease.Port <= 0 {
		return nil, fmt.Errorf("local path router port lease is missing")
	}
	baseURL := strings.TrimSpace(firstNonEmpty(lease.URL, session.RouteManifest.BaseURL))
	if baseURL == "" {
		baseURL = fmt.Sprintf("http://localhost:%d", lease.Port)
	}
	upstreamAddr := strings.TrimSpace(opts.UpstreamAddr)
	if upstreamAddr == "" {
		return nil, fmt.Errorf("local path router requires the selected worktree upstream")
	}
	token := strings.TrimSpace(opts.EdgeToken)
	if token == "" {
		return nil, fmt.Errorf("local path router token is missing")
	}
	upstream, err := url.Parse("http://" + upstreamAddr)
	if err != nil {
		return nil, err
	}
	agentClient := opts.Agent
	ln := opts.Listener
	if ln == nil {
		ln, err = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(lease.Port)))
		if err != nil {
			return nil, fmt.Errorf("start local path router on %s: %w", baseURL, err)
		}
	}
	errorWriter := opts.ErrorWriter
	if errorWriter == nil {
		errorWriter = os.Stderr
	}
	upstreamProxyFor := func(localagent.Backend) *httputil.ReverseProxy {
		proxy := &httputil.ReverseProxy{Transport: localTCPTransport}
		proxy.Rewrite = func(request *httputil.ProxyRequest) {
			originalHost := request.In.Host
			request.SetURL(upstream)
			request.SetXForwarded()
			req := request.Out
			req.Host = originalHost
			req.Header.Set("X-Forwarded-Host", originalHost)
			req.Header.Set("X-Forwarded-Proto", "http")
			req.Header.Set("X-Forwarded-Port", strconv.Itoa(lease.Port))
			req.Header.Set("X-Scenery-Local-Route-Mode", string(localagent.RouteModePath))
			req.Header.Set("X-Scenery-Session", session.SessionID)
			req.Header.Set("X-Scenery-Base-URL", baseURL)
			req.Header.Set("X-Scenery-Edge-Token", token)
		}
		configureQuietLocalProxyWith(proxy, "agent router "+upstreamAddr, "router", "running", errorWriter, opts.OnProxyFault)
		return proxy
	}
	// A supervised agent restart briefly refuses router dials; the bounded
	// dial retry bridges that window instead of surfacing raw 502s.
	upstreamHandler := newLocalDialRetryHandler(upstreamProxyFor, nil, opts.DialRetry)
	handler := http.Handler(upstreamHandler)
	if strings.TrimSpace(opts.DashboardBackend.Addr) != "" {
		// An agent restart moves the dashboard to a new loopback address, so
		// the backend captured at router start must never be trusted for the
		// lifetime of this router: re-resolve it from agent health per
		// request, falling back to the last known backend when the agent is
		// briefly unreachable.
		dashboardBackends := newDashboardBackendSource(agentClient, opts.DashboardBackend)
		dashboardProxyFor := func(backend localagent.Backend) *httputil.ReverseProxy {
			dashboardProxy := reverseProxyForLocalBackend(backend)
			configureQuietLocalProxyWith(dashboardProxy, "dashboard backend "+backend.Addr, "dashboard", "running", errorWriter, opts.OnProxyFault)
			dashboardRewrite := dashboardProxy.Rewrite
			dashboardProxy.Rewrite = func(request *httputil.ProxyRequest) {
				originalHost := request.In.Host
				originalPath := cleanLocalPath(request.In.URL.Path)
				dashboardRewrite(request)
				req := request.Out
				req.Host = originalHost
				req.Header.Set("X-Forwarded-Host", originalHost)
				req.Header.Set("X-Forwarded-Proto", "http")
				req.Header.Set("X-Forwarded-Port", strconv.Itoa(lease.Port))
				req.Header.Set("X-Scenery-Base-URL", baseURL)
				switch originalPath {
				case localagent.PathModeRuntimePrefix:
					req.URL.Path = devdash.WebSocketPath
				case localagent.PathModeRuntimeStoragePath:
					req.URL.Path = dashboardStoragePath
				}
				req.URL.RawPath = ""
			}
			return dashboardProxy
		}
		dashboardHandler := newLocalDialRetryHandler(dashboardProxyFor, dashboardBackends, opts.DialRetry)
		handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			requestPath := cleanLocalPath(req.URL.Path)
			refreshCtx, cancel := context.WithTimeout(req.Context(), 200*time.Millisecond)
			currentSession, sessionFresh := localPathRouterCurrentSession(refreshCtx, agentClient, session)
			dashboardBackend := dashboardBackends.refresh(refreshCtx)
			cancel()
			// The development runtime RPC and its storage transfers go straight
			// to the worktree's runtime control backend.
			if requestPath == localagent.PathModeRuntimePrefix && isUpgradeRequest(req) {
				if tunnelErr := tunnelLocalBackendUpgrade(w, req, dashboardBackend, devdash.WebSocketPath); tunnelErr != nil {
					if opts.OnProxyFault != nil {
						opts.OnProxyFault("dashboard", http.StatusBadGateway, classifyLocalProxyError(tunnelErr), "running")
					}
					http.Error(w, "scenery: runtime backend unavailable", http.StatusBadGateway)
				}
				return
			}
			if requestPath == localagent.PathModeRuntimePrefix || requestPath == localagent.PathModeRuntimeStoragePath {
				dashboardHandler.ServeHTTP(w, req)
				return
			}
			if localPathRouterProxySessionBackendWithFreshness(w, req, currentSession, sessionFresh, requestPath, lease.Port, baseURL, opts.DialRetry, errorWriter, opts.OnProxyFault) {
				return
			}
			upstreamHandler.ServeHTTP(w, req)
		})
	}
	handler = localPathRouterRedirect(handler, opts.RedirectURL)
	allowedHosts := localRouterAllowedHosts(lease.Port, baseURL, opts.RedirectURL)
	handler = localPathRouterValidateHost(handler, lease.Port, allowedHosts)
	server := &http.Server{Handler: handler}
	done := make(chan error, 1)
	go func() {
		err := server.Serve(ln)
		if err != nil && err != http.ErrServerClosed {
			done <- err
			return
		}
		done <- nil
	}()
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = server.Shutdown(shutdownCtx)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				_ = server.Close()
			}
		})
	}
	go func() {
		<-ctx.Done()
		cleanup()
	}()
	return cleanup, nil
}

func localPathRouterRedirect(next http.Handler, target string) http.Handler {
	target = strings.TrimRight(strings.TrimSpace(target), "/")
	if target == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if localPathRouterLocalOnlyPath(req.URL.Path) {
			next.ServeHTTP(w, req)
			return
		}
		http.Redirect(w, req, target+req.URL.RequestURI(), http.StatusTemporaryRedirect)
	})
}

func localPathRouterLocalOnlyPath(value string) bool {
	requestPath := cleanLocalPath(value)
	for _, prefix := range []string{localagent.PathModeRuntimePrefix, "/__scenery"} {
		if requestPath == prefix || strings.HasPrefix(requestPath, prefix+"/") {
			return true
		}
	}
	return false
}

// dashboardBackendSource tracks the agent's current dashboard backend across
// agent restarts. It keeps the last known-good backend when the agent is
// briefly unreachable so requests degrade to a retry instead of a nil target.
type dashboardBackendSource struct {
	mu      sync.Mutex
	client  *localagent.Client
	backend localagent.Backend
}

func newDashboardBackendSource(client *localagent.Client, seed localagent.Backend) *dashboardBackendSource {
	return &dashboardBackendSource{client: client, backend: seed}
}

func (s *dashboardBackendSource) current() localagent.Backend {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.backend
}

func (s *dashboardBackendSource) refresh(ctx context.Context) localagent.Backend {
	if s.client != nil {
		if health, err := s.client.Health(ctx); err == nil && strings.TrimSpace(health.DashboardBackend.Addr) != "" {
			s.mu.Lock()
			s.backend = health.DashboardBackend
			s.mu.Unlock()
		}
	}
	return s.current()
}

// localProxyFailureLog rate-limits backend-unavailable logging so a dead
// backend explains itself without flooding the runtime log on every request.
var localProxyFailureLog = newComponentFailureLog("scenery-local-router", 30*time.Second, time.Now)

type componentFailureLog struct {
	component string
	interval  time.Duration
	now       func() time.Time
	mu        sync.Mutex
	last      map[string]time.Time
	dropped   map[string]int
}

func newComponentFailureLog(component string, interval time.Duration, now func() time.Time) *componentFailureLog {
	return &componentFailureLog{
		component: component,
		interval:  interval,
		now:       now,
		last:      map[string]time.Time{},
		dropped:   map[string]int{},
	}
}

func (l *componentFailureLog) report(w io.Writer, listenAddr, reason string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.last) > 128 {
		l.last = map[string]time.Time{}
		l.dropped = map[string]int{}
	}
	key := listenAddr + "|" + reason + "|" + err.Error()
	now := l.now()
	if last, ok := l.last[key]; ok && now.Sub(last) < l.interval {
		l.dropped[key]++
		return
	}
	suppressed := l.dropped[key]
	delete(l.dropped, key)
	l.last[key] = now
	if suppressed > 0 {
		_, _ = fmt.Fprintf(w, "%s %s %s on %s: %v (%d similar suppressed in the last %s)\n", now.UTC().Format(time.RFC3339), l.component, reason, listenAddr, err, suppressed, l.interval)
		return
	}
	_, _ = fmt.Fprintf(w, "%s %s %s on %s: %v\n", now.UTC().Format(time.RFC3339), l.component, reason, listenAddr, err)
}

func ensureEdgeToken(path string) (string, error) {
	if data, err := os.ReadFile(path); err == nil {
		if token := strings.TrimSpace(string(data)); token != "" {
			return token, nil
		}
	}
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(buf[:])
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		return "", err
	}
	return token, nil
}

// configureQuietLocalProxy replaces the default httputil error behavior
// (a log line per request plus an empty 502) with rate-limited logging and a
// terse response body.
func configureQuietLocalProxy(proxy *httputil.ReverseProxy, label string) {
	configureQuietLocalProxyWith(proxy, label, label, "running", os.Stderr, nil)
}

func localSessionStartingPhase(status string) (string, bool) {
	switch strings.TrimSpace(status) {
	case "starting", "reloading", "handoff":
		return strings.TrimSpace(status), true
	default:
		return "running", false
	}
}

func configureQuietLocalProxyWith(proxy *httputil.ReverseProxy, label, backend, phase string, errOut io.Writer, onFault func(backend string, status int, errClass, phase string)) {
	proxy.ErrorHandler = func(w http.ResponseWriter, req *http.Request, err error) {
		if req.Context().Err() != nil {
			// The client went away; nothing useful can be written or logged.
			return
		}
		if errOut != nil {
			localProxyFailureLog.report(errOut, label, "proxy request failed", err)
		}
		status := http.StatusBadGateway
		message := "scenery: " + label + " is unavailable"
		if startingPhase, starting := localSessionStartingPhase(phase); starting && isLocalBackendUnavailable(err) {
			status = http.StatusServiceUnavailable
			message = "scenery: " + label + " is " + startingPhase
			w.Header().Set("Retry-After", "2")
		} else if isLocalBackendUnavailable(err) {
			w.Header().Set("Retry-After", "1")
		}
		if onFault != nil {
			onFault(backend, status, classifyLocalProxyError(err), phase)
		}
		http.Error(w, message, status)
	}
}

func classifyLocalProxyError(err error) string {
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection_reset"
	case errors.Is(err, syscall.EPIPE):
		return "broken_pipe"
	case errors.Is(err, io.EOF):
		return "eof"
	case isLocalDialFailure(err):
		return "dial_error"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return "timeout"
		}
		return "proxy_error"
	}
}

// isLocalBackendUnavailable matches a backend that is briefly gone: a fresh dial
// failure, or a reused keep-alive connection that broke because the backend
// restarted on the same socket path (ECONNRESET/EPIPE/EOF).
func isLocalBackendUnavailable(err error) bool {
	return isLocalDialFailure(err) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.EOF)
}

// isLocalDialFailure matches a failure that happened before any bytes reached
// the backend, so retrying can never replay a delivered request.
func isLocalDialFailure(err error) bool {
	opErr, ok := errors.AsType[*net.OpError](err)
	return ok && opErr.Op == "dial"
}

// localRequestRetryable limits retries to requests whose body is guaranteed
// empty, so a retry never replays a partially consumed body. A dial failure
// provably never reached the backend, so any bodyless request may retry.
// Reset/EPIPE/EOF on a reused connection are ambiguous — the backend may have
// processed the request before the connection died — so only safe methods
// retry; a bodyless mutation must surface the failure rather than run twice.
func localRequestRetryable(req *http.Request, err error) bool {
	if req.ContentLength != 0 || len(req.TransferEncoding) != 0 {
		return false
	}
	if isLocalDialFailure(err) {
		return true
	}
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	}
	return false
}

// newLocalDialRetryHandler retries backend dial failures for a bounded window
// before answering, re-resolving the backend between attempts when a source
// is provided. build must return a fresh proxy per call; the retry handler
// owns its ErrorHandler for the duration of one request.
func newLocalDialRetryHandler(build func(localagent.Backend) *httputil.ReverseProxy, source *dashboardBackendSource, policy localDialRetryPolicy) http.Handler {
	policy = policy.orDefault()
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		deadline := policy.now().Add(policy.Budget)
		for {
			var backend localagent.Backend
			if source != nil {
				backend = source.current()
			}
			proxy := build(backend)
			quietErrorHandler := proxy.ErrorHandler
			retry := false
			proxy.ErrorHandler = func(pw http.ResponseWriter, preq *http.Request, err error) {
				if isLocalBackendUnavailable(err) && localRequestRetryable(req, err) && policy.now().Before(deadline) && preq.Context().Err() == nil {
					retry = true
					return
				}
				if quietErrorHandler != nil {
					quietErrorHandler(pw, preq, err)
					return
				}
				http.Error(pw, "scenery: backend is unavailable", http.StatusBadGateway)
			}
			proxy.ServeHTTP(w, req)
			if !retry {
				return
			}
			if !policy.waitForRetry(req.Context()) {
				return
			}
			if source != nil {
				refreshCtx, cancel := context.WithTimeout(req.Context(), 500*time.Millisecond)
				source.refresh(refreshCtx)
				cancel()
			}
		}
	})
}

func localPathRouterCurrentSession(ctx context.Context, client *localagent.Client, fallback localagent.Session) (localagent.Session, bool) {
	if client == nil || strings.TrimSpace(fallback.SessionID) == "" {
		return fallback, true
	}
	sessions, err := client.List(ctx, fallback.AppRoot)
	if err != nil {
		return fallback, false
	}
	for _, candidate := range sessions {
		if candidate.SessionID == fallback.SessionID {
			return candidate, true
		}
	}
	return fallback, false
}

func isUpgradeRequest(req *http.Request) bool {
	return strings.EqualFold(req.Header.Get("Upgrade"), "websocket") ||
		strings.Contains(strings.ToLower(req.Header.Get("Connection")), "upgrade")
}

func tunnelLocalBackendUpgrade(w http.ResponseWriter, req *http.Request, backend localagent.Backend, rewritePath string) error {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return fmt.Errorf("response writer does not support connection hijacking")
	}
	network := strings.TrimSpace(backend.Network)
	if network == "" {
		network = "tcp"
	}
	backendConn, err := net.Dial(network, backend.Addr)
	if err != nil {
		return err
	}
	clientConn, _, err := hijacker.Hijack()
	if err != nil {
		_ = backendConn.Close()
		return err
	}
	out := req.Clone(req.Context())
	out.RequestURI = ""
	out.URL.Scheme = ""
	out.URL.Host = ""
	if rewritePath != "" {
		out.URL.Path = rewritePath
		out.URL.RawPath = ""
	}
	if err := out.Write(backendConn); err != nil {
		_ = backendConn.Close()
		_ = clientConn.Close()
		return err
	}
	go func() {
		_, _ = io.Copy(backendConn, clientConn)
		_ = backendConn.Close()
		_ = clientConn.Close()
	}()
	go func() {
		_, _ = io.Copy(clientConn, backendConn)
		_ = backendConn.Close()
		_ = clientConn.Close()
	}()
	return nil
}

func localPathRouterProxySessionBackend(w http.ResponseWriter, req *http.Request, session localagent.Session, requestPath string, port int, baseURL string, dialRetry localDialRetryPolicy, errOut io.Writer, onFault func(backend string, status int, errClass, phase string)) bool {
	return localPathRouterProxySessionBackendWithFreshness(w, req, session, true, requestPath, port, baseURL, dialRetry, errOut, onFault)
}

func localPathRouterProxySessionBackendWithFreshness(w http.ResponseWriter, req *http.Request, session localagent.Session, sessionFresh bool, requestPath string, port int, baseURL string, dialRetry localDialRetryPolicy, errOut io.Writer, onFault func(backend string, status int, errClass, phase string)) bool {
	record, ok := localPathRouterRouteForSession(session.RouteManifest, requestPath)
	if !ok || record.Name == "root" || record.Backend == "" || record.Backend == localagent.RouteDashboard {
		return false
	}
	// Never serve a named frontend directly from Vite with a stale fallback
	// session when the live session refresh failed: fall through to the machine
	// agent upstream which holds authoritative FrontendCSP state.
	if strings.TrimSpace(record.Kind) == "frontend" && !sessionFresh {
		return false
	}
	backend, ok := session.Backends[record.Backend]
	if !ok || strings.TrimSpace(backend.Addr) == "" {
		return false
	}
	phase, starting := localSessionStartingPhase(session.Status)
	buildProxy := func(localagent.Backend) *httputil.ReverseProxy {
		proxy := reverseProxyForLocalBackend(backend)
		configureQuietLocalProxyWith(proxy, fmt.Sprintf("backend %s (%s)", record.Backend, backend.Addr), record.Backend, phase, errOut, onFault)
		rewrite := proxy.Rewrite
		isFrontend := strings.TrimSpace(record.Kind) == "frontend"
		var frontendCSP = localagent.ActiveDevFrontendCSP(session.FrontendCSP)
		if !isFrontend {
			frontendCSP = nil
		}
		if isFrontend {
			proxy.ModifyResponse = func(resp *http.Response) error {
				if frontendCSP != nil {
					var rewriteHTML func([]byte) []byte
					if record.StripPrefix != "" {
						rewriteHTML = func(body []byte) []byte {
							return localPathRouterRewriteHTMLRootRefs(body, record.StripPrefix)
						}
					}
					if err := localagent.ApplyFrontendCSPResponse(resp, frontendCSP, rewriteHTML); err != nil {
						return err
					}
				}
				contentType := strings.ToLower(resp.Header.Get("Content-Type"))
				if frontendCSP == nil && strings.Contains(contentType, "text/html") {
					return localPathRouterRewriteResponseBody(resp, func(body []byte) []byte {
						return localPathRouterRewriteHTMLRootRefs(body, record.StripPrefix)
					})
				}
				if localPathRouterJavaScriptContentType(contentType) {
					resp.Header.Set("Cache-Control", "no-store")
					return localPathRouterRewriteResponseBody(resp, func(body []byte) []byte {
						return localPathRouterRewriteJSRootRefs(body, record.StripPrefix)
					})
				}
				return nil
			}
		}
		proxy.Rewrite = func(request *httputil.ProxyRequest) {
			originalHost := request.In.Host
			originalPath := cleanLocalPath(request.In.URL.Path)
			rewrite(request)
			out := request.Out
			out.Host = originalHost
			out.Header.Set("X-Forwarded-Host", originalHost)
			out.Header.Set("X-Forwarded-Proto", "http")
			out.Header.Set("X-Forwarded-Port", strconv.Itoa(port))
			out.Header.Set("X-Forwarded-Prefix", strings.TrimSpace(record.StripPrefix))
			out.Header.Set("X-Scenery-Route-Prefix", strings.TrimSpace(record.StripPrefix))
			out.Header.Set("X-Scenery-Base-URL", baseURL)
			out.Header.Set("X-Scenery-Public-URL", strings.TrimSpace(record.URL))
			if record.StripPrefix != "" && localPathRouterShouldStripPrefix(record) {
				out.URL.Path = strings.TrimPrefix(originalPath, record.StripPrefix)
				if out.URL.Path == "" {
					out.URL.Path = "/"
				}
			}
			localagent.PrepareFrontendCSPRequest(request.In, out, frontendCSP)
		}
		return proxy
	}
	// While a session is still compiling/starting, fail fast with 503 instead
	// of stalling every poll on a 3s dial retry; once running, bridge brief
	// generation restarts transparently via the bounded dial-retry policy.
	if starting {
		buildProxy(backend).ServeHTTP(w, req)
		return true
	}
	newLocalDialRetryHandler(buildProxy, nil, dialRetry).ServeHTTP(w, req)
	return true
}

func localPathRouterRewriteResponseBody(resp *http.Response, rewrite func([]byte) []byte) error {
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return err
	}
	body = rewrite(body)
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

func localPathRouterJavaScriptContentType(contentType string) bool {
	contentType = strings.ToLower(contentType)
	return strings.Contains(contentType, "javascript") || strings.Contains(contentType, "ecmascript")
}

func localPathRouterShouldStripPrefix(record localagent.RouteRecord) bool {
	return strings.TrimSpace(record.Kind) != "frontend"
}

func localPathRouterRewriteHTMLRootRefs(body []byte, prefix string) []byte {
	prefix = strings.TrimRight(cleanLocalPath(prefix), "/")
	if prefix == "" || prefix == "/" {
		return body
	}
	body = localPathRouterHTMLRootRefRE.ReplaceAllFunc(body, func(match []byte) []byte {
		parts := localPathRouterHTMLRootRefRE.FindSubmatch(match)
		if len(parts) != 3 {
			return match
		}
		refPath := string(parts[2])
		if refPath == prefix || strings.HasPrefix(refPath, prefix+"/") || strings.HasPrefix(refPath, "//") {
			return match
		}
		return []byte(string(parts[1]) + "=\"" + prefix + refPath + "\"")
	})
	return localPathRouterRewriteDevRootRefs(body, prefix, localPathRouterHTMLDevRootRefRE, 1)
}

func localPathRouterRewriteJSRootRefs(body []byte, prefix string) []byte {
	prefix = strings.TrimRight(cleanLocalPath(prefix), "/")
	if prefix == "" || prefix == "/" {
		return body
	}
	body = localPathRouterRewriteDevRootRefs(body, prefix, localPathRouterJSRootImportRE, 2)
	return localPathRouterRewriteDevRootRefs(body, prefix, localPathRouterJSRootAssetRefRE, 2)
}

func localPathRouterRewriteDevRootRefs(body []byte, prefix string, re *regexp.Regexp, pathIndex int) []byte {
	return re.ReplaceAllFunc(body, func(match []byte) []byte {
		parts := re.FindSubmatch(match)
		if len(parts) <= pathIndex {
			return match
		}
		refPath := string(parts[pathIndex])
		if refPath == prefix || strings.HasPrefix(refPath, prefix+"/") || strings.HasPrefix(refPath, "//") {
			return match
		}
		return bytes.Replace(match, parts[pathIndex], []byte(prefix+refPath), 1)
	})
}

func localPathRouterRouteForSession(manifest localagent.RouteManifest, requestPath string) (localagent.RouteRecord, bool) {
	requestPath = cleanLocalPath(requestPath)
	var best localagent.RouteRecord
	bestLen := -1
	for _, record := range manifest.Routes {
		routePath := cleanLocalPath(record.Path)
		if routePath == "/" {
			continue
		}
		trimmed := strings.TrimSuffix(routePath, "/")
		if requestPath == trimmed || strings.HasPrefix(requestPath, routePath) {
			if len(routePath) > bestLen {
				best = record
				bestLen = len(routePath)
			}
		}
	}
	if bestLen < 0 {
		return localagent.RouteRecord{}, false
	}
	return best, true
}

// localUnixTransports reuses one transport per unix socket path across the
// router's per-request proxies. This process is scoped to one `scenery up`
// session, so its handful of socket paths never need eviction.
var (
	localUnixTransports localagent.UnixTransportCache
	localTCPTransport   = localagent.NewLocalTCPTransport()
)

func reverseProxyForLocalBackend(backend localagent.Backend) *httputil.ReverseProxy {
	target := &url.URL{Scheme: "http", Host: backend.Addr}
	proxy := &httputil.ReverseProxy{
		Transport: localTCPTransport,
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(target)
			request.Out.Host = request.In.Host
			request.SetXForwarded()
			request.Out.Header.Del("X-Scenery-Client-IP")
			if host, _, err := net.SplitHostPort(strings.TrimSpace(request.In.RemoteAddr)); err == nil && host != "" {
				request.Out.Header.Set("X-Scenery-Client-IP", host)
			}
		},
	}
	if strings.TrimSpace(backend.Network) == "unix" {
		target.Host = "unix"
		proxy.Transport = localUnixTransports.For(backend.Addr)
	}
	return proxy
}

func cleanLocalPath(value string) string {
	if value == "" {
		return "/"
	}
	if !strings.HasPrefix(value, "/") {
		value = "/" + value
	}
	return path.Clean(value)
}
