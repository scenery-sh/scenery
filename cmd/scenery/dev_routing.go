package main

import (
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"

	localagent "scenery.sh/internal/agent"
	"scenery.sh/internal/envpolicy"
	"scenery.sh/internal/machine"
	"scenery.sh/internal/workerplan"
)

func pathRouteManifestForLease(lease localagent.PortLease, rootFrontend string) localagent.RouteManifest {
	manifest := localagent.RouteManifest{
		ArtifactIdentity: localagent.NewRouteManifestIdentity(),
		Mode:             localagent.RouteModePath,
		BaseURL:          lease.URL,
		PortLease:        &lease,
	}
	if rootFrontend = localagentLabel(rootFrontend); rootFrontend != "" {
		manifest.Root = rootFrontend
		manifest.Routes = map[string]localagent.RouteRecord{
			"root": {
				Name:    "root",
				Kind:    "frontend",
				URL:     strings.TrimRight(lease.URL, "/") + "/",
				Path:    "/",
				Backend: rootFrontend,
			},
		}
	}
	return manifest
}

func isValidWildcardHost(pattern string) bool {
	if !strings.HasPrefix(pattern, "*.") {
		return false
	}
	domain := pattern[2:]
	return domain != "" && !strings.HasPrefix(domain, ".") && !strings.HasSuffix(domain, ".") && !strings.Contains(domain, "*")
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
		if strings.Contains(host, "*") && !isValidWildcardHost(host) {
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
		if strings.Contains(allowed, "*") {
			if isValidWildcardHost(allowed) {
				suffix := allowed[1:]
				if len(host) > len(suffix) && strings.HasSuffix(host, suffix) {
					return true
				}
			}
			continue
		}
		if host == allowed {
			return true
		}
	}
	return false
}

type workerDevRouterRoute struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Path        string `json:"path"`
	StripPrefix string `json:"strip_prefix,omitempty"`
	URL         string `json:"url,omitempty"`
	Backend     string `json:"backend,omitempty"`
	Upstream    string `json:"upstream,omitempty"`
}

type workerDevRouterConfig struct {
	FD            int                     `json:"fd"`
	LeasePort     int                     `json:"lease_port"`
	BaseURL       string                  `json:"base_url"`
	SessionID     string                  `json:"session_id"`
	App           string                  `json:"app"`
	AppRoot       string                  `json:"app_root"`
	Worktree      string                  `json:"worktree,omitempty"`
	RedirectURL   string                  `json:"redirect_url,omitempty"`
	AllowedHosts  []string                `json:"allowed_hosts,omitempty"`
	DashboardAddr string                  `json:"dashboard_addr,omitempty"`
	StatusSchema  string                  `json:"status_schema,omitempty"`
	SpecRevision  string                  `json:"spec_revision,omitempty"`
	Producer      machine.Producer        `json:"producer"`
	FrontendCSP   *workerplan.FrontendCSP `json:"frontend_csp,omitempty"`
	Routes        []workerDevRouterRoute  `json:"routes"`
}

type workerDevRouterUpdate struct {
	Routes           []workerDevRouterRoute  `json:"routes,omitempty"`
	DashboardAddr    *string                 `json:"dashboard_addr,omitempty"`
	FrontendCSP      *workerplan.FrontendCSP `json:"frontend_csp,omitempty"`
	ClearFrontendCSP bool                    `json:"clear_frontend_csp,omitempty"`
}

func buildWorkerDevRouterRoutes(session *localagent.Session) []workerDevRouterRoute {
	if session == nil {
		return nil
	}
	names := make([]string, 0, len(session.RouteManifest.Routes))
	for name := range session.RouteManifest.Routes {
		names = append(names, name)
	}
	sort.Strings(names)
	routes := make([]workerDevRouterRoute, 0, len(names))
	for _, name := range names {
		record := session.RouteManifest.Routes[name]
		entry := workerDevRouterRoute{
			Name:        firstNonEmpty(record.Name, name),
			Kind:        strings.TrimSpace(record.Kind),
			Path:        strings.TrimSpace(record.Path),
			StripPrefix: strings.TrimSpace(record.StripPrefix),
			URL:         strings.TrimSpace(record.URL),
			Backend:     strings.TrimSpace(record.Backend),
		}
		if entry.Kind == "frontend" && entry.Backend != "" {
			if backend, ok := session.Backends[entry.Backend]; ok {
				entry.Upstream = strings.TrimSpace(backend.Addr)
			}
		}
		routes = append(routes, entry)
	}
	return routes
}

func buildWorkerDevRouterConfig(session *localagent.Session, lease localagent.PortLease, dashboardAddr, redirectURL string, frontendCSP *workerplan.FrontendCSP) *workerDevRouterConfig {
	if session == nil || lease.Port <= 0 {
		return nil
	}
	baseURL := strings.TrimSpace(firstNonEmpty(lease.URL, session.RouteManifest.BaseURL))
	if baseURL == "" {
		baseURL = fmt.Sprintf("http://localhost:%d", lease.Port)
	}
	csp := frontendCSP
	if csp == nil {
		csp = session.FrontendCSP
	}
	return &workerDevRouterConfig{
		LeasePort:     lease.Port,
		BaseURL:       baseURL,
		SessionID:     session.SessionID,
		App:           session.BaseAppID,
		AppRoot:       session.AppRoot,
		Worktree:      session.RouteManifest.Worktree,
		RedirectURL:   strings.TrimSpace(redirectURL),
		AllowedHosts:  localRouterAllowedHosts(lease.Port, baseURL, redirectURL),
		DashboardAddr: strings.TrimSpace(dashboardAddr),
		StatusSchema:  newCLIPayloadIdentity("scenery.dev-runtime.status").SchemaRevision,
		SpecRevision:  currentMachineSpecRevision(),
		Producer:      machine.RuntimeProducer(),
		FrontendCSP:   csp,
		Routes:        buildWorkerDevRouterRoutes(session),
	}
}
