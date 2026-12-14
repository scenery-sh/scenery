package playground

import (
	_ "embed"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"scenery.sh/internal/compiler"
)

//go:embed playground.html
var page string

//go:embed playground.mjs
var editor string

//go:embed validator.mjs
var validator string

//go:embed worker.mjs
var worker string

// Handler serves only the UI and source snapshots. Drafts never leave the browser.
func Handler(root, host string, wasm []byte, serving func() string) http.Handler {
	html := strings.Replace(page, "connect-src 'none'", "connect-src 'self'", 1)
	html = strings.Replace(html, "● Offline", "Connecting…", 1)
	html += `<script id="wasm" type="application/octet-stream">` + base64.StdEncoding.EncodeToString(wasm) + `</script><script id="worker" type="text/plain">` + validator + worker + `</script><script type="module">` + editor + `</script></body></html>`
	var mu sync.Mutex
	var snapshot *compiler.Result
	var data []byte
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		w.Header().Set("X-Frame-Options", "DENY")
		origin := r.Header.Get("Origin")
		if r.Host != host || (origin != "" && origin != "http://"+host) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(html))
			return
		}
		if r.URL.Path != "/contract" || r.Header.Get("X-Scenery-Playground") != "1" {
			http.NotFound(w, r)
			return
		}
		// The runtime may still serve an older revision. Never publish an invalid
		// or torn declaration snapshot, and never walk implementation trees here.
		mu.Lock()
		defer mu.Unlock()
		if r.Context().Err() != nil {
			return
		}
		if same, err := compiler.SnapshotUnchanged(snapshot); !same || err != nil {
			next, err := compiler.CompileDeclarationsUnvalidatedContext(r.Context(), root)
			if err != nil || !next.Valid() {
				http.Error(w, "Invalid source contract", http.StatusUnprocessableEntity)
				return
			}
			payload, err := Contract(next.Manifest)
			if err != nil {
				http.Error(w, "Cannot project contract", http.StatusUnprocessableEntity)
				return
			}
			if ok, err := compiler.SnapshotUnchanged(next); err != nil || !ok {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			snapshot, data = next, payload
		}
		revision := snapshot.Manifest.ContractRevision
		tag := fmt.Sprintf("%q", revision)
		w.Header().Set("ETag", tag)
		w.Header().Set("X-Scenery-Serving", serving())
		if r.Header.Get("If-None-Match") == tag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})
}
