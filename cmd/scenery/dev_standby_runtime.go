package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"scenery.sh/internal/machine"
)

// standbyRuntimeServer serves minimal /runtime and /runtime/health diagnostics
// directly on the worktree's browser TCP listener whenever no scenery-kernel
// Host is running (e.g. during initial compile failures or Host crash recovery).
// Pausing wakes Accept() via SetDeadline without closing the underlying socket
// FD so scenery-kernel can inherit the same listener seamlessly.
type standbyRuntimeServer struct {
	mu       sync.Mutex
	listener *net.TCPListener
	active   bool
	cancel   context.CancelFunc
	done     chan struct{}
	server   *http.Server
	conns    map[*websocket.Conn]struct{}
	connsWG  sync.WaitGroup
}

type pausableTCPListener struct {
	*net.TCPListener
	stop <-chan struct{}
}

func (l *pausableTCPListener) Accept() (net.Conn, error) {
	for {
		select {
		case <-l.stop:
			return nil, net.ErrClosed
		default:
		}
		conn, err := l.TCPListener.Accept()
		if err != nil {
			select {
			case <-l.stop:
				return nil, net.ErrClosed
			default:
			}
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				continue
			}
			return nil, err
		}
		return conn, nil
	}
}

// Close is a no-op so http.Server.Shutdown never closes the shared browser FD.
func (l *pausableTCPListener) Close() error { return nil }

func (s *devSupervisor) startStandbyRuntime() {
	if s == nil {
		return
	}
	tcpListener, ok := s.browserListener.(*net.TCPListener)
	if !ok || tcpListener == nil {
		return
	}
	s.standby.mu.Lock()
	// Hold standby.mu while checking Host state so a delayed handleExit can
	// never re-enable standby while a replacement Host is starting or running.
	s.mu.RLock()
	hostBusy := s.host != nil || s.hostStarting
	s.mu.RUnlock()
	if s.standby.active || hostBusy {
		s.standby.mu.Unlock()
		return
	}
	if err := tcpListener.SetDeadline(time.Time{}); err != nil {
		s.standby.mu.Unlock()
		return
	}
	parentCtx := s.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(parentCtx)
	done := make(chan struct{})
	srv := &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.handleStandbyHTTP(ctx, w, r) }),
		ReadHeaderTimeout: 5 * time.Second,
	}
	wrapper := &pausableTCPListener{TCPListener: tcpListener, stop: ctx.Done()}
	s.standby.listener = tcpListener
	s.standby.active = true
	s.standby.cancel = cancel
	s.standby.done = done
	s.standby.server = srv
	if s.standby.conns == nil {
		s.standby.conns = make(map[*websocket.Conn]struct{})
	}
	s.standby.mu.Unlock()

	go func() {
		defer close(done)
		_ = srv.Serve(wrapper)
	}()
}

// pauseStandbyRuntime stops accepting connections on the shared browser
// listener and closes all open standby WebSocket sessions without closing the
// underlying listener FD, ready for scenery-kernel handoff or close.
func (s *devSupervisor) pauseStandbyRuntime() {
	if s == nil {
		return
	}
	s.standby.mu.Lock()
	if !s.standby.active {
		s.standby.mu.Unlock()
		return
	}
	listener := s.standby.listener
	cancel := s.standby.cancel
	done := s.standby.done
	srv := s.standby.server
	conns := make([]*websocket.Conn, 0, len(s.standby.conns))
	for conn := range s.standby.conns {
		conns = append(conns, conn)
	}
	s.standby.active = false
	s.standby.cancel = nil
	s.standby.done = nil
	s.standby.server = nil
	s.standby.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, conn := range conns {
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseServiceRestart, "host handoff"), time.Now().Add(50*time.Millisecond))
		_ = conn.Close()
	}
	if listener != nil {
		_ = listener.SetDeadline(time.Now())
	}
	if srv != nil {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		_ = srv.Shutdown(shutCtx)
		shutCancel()
	}
	if done != nil {
		<-done
	}
	s.standby.connsWG.Wait()
	if listener != nil {
		_ = listener.SetDeadline(time.Time{})
	}
}

func (s *devSupervisor) standbyAllowedHosts() (int, []string) {
	leasePort := s.portLease.Port
	baseURL := strings.TrimSpace(s.portLease.URL)
	if session := s.currentAgentSession(); session != nil && baseURL == "" {
		baseURL = strings.TrimSpace(session.RouteManifest.BaseURL)
	}
	return leasePort, localRouterAllowedHosts(leasePort, baseURL)
}

func isAllowedStandbyWSOrigin(req *http.Request, leasePort int, allowedHosts []string) bool {
	if !isAllowedLoopbackHost(req.Host, leasePort, allowedHosts) {
		return false
	}
	origin := strings.TrimSpace(req.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return false
	}
	originHostPort := parsed.Hostname()
	if port := parsed.Port(); port != "" {
		originHostPort = net.JoinHostPort(originHostPort, port)
	}
	if !isAllowedLoopbackHost(originHostPort, leasePort, allowedHosts) {
		return false
	}
	return strings.EqualFold(originHostPort, strings.TrimSpace(req.Host))
}

func (s *devSupervisor) handleStandbyHTTP(standbyCtx context.Context, w http.ResponseWriter, req *http.Request) {
	leasePort, allowedHosts := s.standbyAllowedHosts()
	if !isAllowedLoopbackHost(req.Host, leasePort, allowedHosts) {
		http.Error(w, "scenery: host header is not allowed on loopback router", http.StatusForbidden)
		return
	}
	switch req.URL.Path {
	case "/runtime/health":
		sessionID := s.currentSessionID()
		baseURL := strings.TrimRight(strings.TrimSpace(s.portLease.URL), "/")
		payload := map[string]any{
			"kind":            "scenery.local.health",
			"schema_revision": "sha256:af2ff38e2a1d33b3657300d2a12b8d249a94cb13be536dec4680b030a5275569",
			"spec_revision":   currentMachineSpecRevision(),
			"status":          "starting",
			"session_id":      sessionID,
			"base_url":        baseURL,
			"producer":        machine.RuntimeProducer(),
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_ = json.NewEncoder(w).Encode(payload)
	case "/runtime", "/__scenery":
		s.handleStandbyWS(standbyCtx, w, req, leasePort, allowedHosts)
	default:
		s.mu.RLock()
		compileErr := s.status.CompileError
		s.mu.RUnlock()
		msg := "scenery: application host is starting or recovering\n"
		if compileErr != "" {
			msg = fmt.Sprintf("scenery: application build failed:\n%s\n", compileErr)
		}
		http.Error(w, msg, http.StatusServiceUnavailable)
	}
}

func (s *devSupervisor) handleStandbyWS(standbyCtx context.Context, w http.ResponseWriter, req *http.Request, leasePort int, allowedHosts []string) {
	if !isAllowedStandbyWSOrigin(req, leasePort, allowedHosts) {
		http.Error(w, "scenery: origin is not allowed on loopback router", http.StatusForbidden)
		return
	}
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return isAllowedStandbyWSOrigin(r, leasePort, allowedHosts)
		},
	}
	conn, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		return
	}
	s.standby.mu.Lock()
	if !s.standby.active || standbyCtx.Err() != nil {
		s.standby.mu.Unlock()
		_ = conn.Close()
		return
	}
	s.standby.conns[conn] = struct{}{}
	s.standby.connsWG.Add(1)
	s.standby.mu.Unlock()
	defer func() {
		s.standby.mu.Lock()
		delete(s.standby.conns, conn)
		s.standby.mu.Unlock()
		_ = conn.Close()
		s.standby.connsWG.Done()
	}()
	conn.SetReadLimit(1 << 20)

	var writeMu sync.Mutex
	writeJSON := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
		return conn.WriteJSON(v)
	}

	connCtx, cancel := context.WithCancel(standbyCtx)
	defer cancel()
	stopOnReqDone := context.AfterFunc(req.Context(), cancel)
	defer stopOnReqDone()

	for {
		var rpcReq rpcRequest
		if err := conn.ReadJSON(&rpcReq); err != nil {
			return
		}
		if rpcReq.JSONRPC != "2.0" || rpcReq.Method == "" {
			_ = writeJSON(rpcResponse{
				JSONRPC: "2.0",
				ID:      rpcReq.ID,
				Error:   &rpcError{Code: -32600, Message: "invalid request"},
			})
			continue
		}
		result, rpcErr := s.dispatchStandbyRPC(connCtx, rpcReq.Method, rpcReq.Params)
		if rpcErr != nil {
			if err := writeJSON(rpcErrorResponse(rpcReq.ID, rpcErr)); err != nil {
				return
			}
			continue
		}
		if err := writeJSON(rpcResponse{JSONRPC: "2.0", ID: rpcReq.ID, Result: result}); err != nil {
			return
		}
	}
}

func (s *devSupervisor) dispatchStandbyRPC(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "status":
		var params struct {
			AppID string `json:"app_id"`
		}
		if err := decodeRuntimeParams(raw, &params); err != nil {
			return nil, err
		}
		return s.standbyRuntimeStatus(ctx), nil
	case "wait":
		var params struct {
			AppID     string `json:"app_id"`
			TimeoutMS int64  `json:"timeout_ms"`
		}
		if err := decodeRuntimeParams(raw, &params); err != nil {
			return nil, err
		}
		if params.TimeoutMS < 0 || params.TimeoutMS > maxSourceWaitTimeout.Milliseconds() {
			return nil, fmt.Errorf("invalid params: timeout_ms must be between 0 and %d", maxSourceWaitTimeout.Milliseconds())
		}
		return s.waitForSourceSnapshot(ctx, time.Duration(params.TimeoutMS)*time.Millisecond)
	default:
		s.mu.RLock()
		compileErr := strings.TrimSpace(s.status.CompileError)
		s.mu.RUnlock()
		if compileErr != "" {
			return nil, fmt.Errorf("application host is unavailable because the last build failed: %s", compileErr)
		}
		return nil, fmt.Errorf("application host is not running yet")
	}
}

func (s *devSupervisor) standbyRuntimeStatus(ctx context.Context) runtimeStatus {
	s.mu.RLock()
	st := s.status
	var blockCopy *devBuildBlock
	if s.buildBlock != nil {
		copied := *s.buildBlock
		blockCopy = &copied
	}
	var failure *devBuildFailure
	if s.lastBuild != nil {
		failure = s.lastBuild.Failure
	}
	timing := s.rebuildTiming
	session := s.agentSession
	s.mu.RUnlock()

	sessionStatus := "starting"
	if st.CompileError != "" {
		sessionStatus = "compile-error"
	} else if blockCopy != nil {
		sessionStatus = "degraded"
	}
	routes := map[string]string{}
	if session != nil {
		for name, route := range session.RouteManifest.Routes {
			if route.URL != "" && name != "dashboard" {
				routes[name] = route.URL
			}
		}
	}
	_, freshness := s.currentServingState(ctx)
	if freshness == "unknown" && st.CompileError != "" {
		freshness = "stale"
	}
	out := runtimeStatus{
		cliPayloadIdentity: newCLIPayloadIdentity("scenery.dev-runtime.status"),
		AppID:              firstNonEmpty(st.SessionID, st.ID),
		BaseAppID:          firstNonEmpty(st.BaseAppID, st.ID),
		SessionID:          st.SessionID,
		AppRoot:            s.root,
		Running:            false,
		SessionStatus:      sessionStatus,
		Compiling:          st.Compiling,
		CompileError:       st.CompileError,
		Routes:             routes,
		ServiceProcesses:   []runtimeServiceProcess{},
		SourceFreshness:    freshness,
		RebuildTiming:      timing,
		BuildFailure:       failure,
	}
	if blockCopy != nil {
		out.BuildBlock = &runtimeBuildBlock{
			Reason:          blockCopy.Reason,
			Cause:           blockCopy.Cause,
			Since:           blockCopy.Since.UTC().Format(time.RFC3339),
			PreventedBuilds: blockCopy.Prevented,
		}
	}
	return out
}
