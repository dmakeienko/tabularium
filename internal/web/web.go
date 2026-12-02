// Package web serves the read-only JSON API, the server-rendered UI and the
// operational endpoints.
package web

import (
	"embed"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/dmakeienko/tabularium/internal/inventory"
)

//go:embed static
var staticFS embed.FS

// Provider hands out the latest snapshot.
type Provider interface {
	Snapshot() *inventory.Snapshot
}

// Server is the HTTP handler of Tabularium.
type Server struct {
	p       Provider
	log     *slog.Logger
	version string
	ui      *renderer
	mux     *http.ServeMux
}

// New builds the handler. version is shown in the footer and in metrics.
func New(p Provider, log *slog.Logger, version string) (*Server, error) {
	r, err := newRenderer()
	if err != nil {
		return nil, err
	}
	s := &Server{p: p, log: log, version: version, ui: r, mux: http.NewServeMux()}
	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, err
	}
	s.mux.Handle("GET /static/", http.StripPrefix("/static/", cacheFor(time.Hour, http.FileServerFS(static))))

	// Operations.
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})
	s.mux.HandleFunc("GET /readyz", s.readyz)
	s.mux.HandleFunc("GET /metrics", s.metrics)

	// API.
	s.mux.HandleFunc("GET /api/v1/endpoints", s.apiEndpoints)
	s.mux.HandleFunc("GET /api/v1/clusters", s.apiClusters)
	s.mux.HandleFunc("GET /api/v1/services", s.apiServices)
	s.mux.HandleFunc("GET /api/v1/matrix", s.apiMatrix)
	s.mux.HandleFunc("GET /api/v1/changes", s.apiChanges)
	s.mux.HandleFunc("GET /api/v1/unassigned", s.apiUnassigned)
	s.mux.HandleFunc("GET /api/v1/sources", s.apiSources)

	// UI.
	s.mux.HandleFunc("GET /{$}", s.pageMatrix)
	s.mux.HandleFunc("GET /shared", s.pageShared)
	s.mux.HandleFunc("GET /list", s.pageList)
	s.mux.HandleFunc("GET /changes", s.pageChanges)
	s.mux.HandleFunc("GET /unassigned", s.pageUnassigned)
	s.mux.HandleFunc("GET /sources", s.pageSources)
	return s, nil
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' https: data:; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	s.mux.ServeHTTP(w, r)
}

func cacheFor(d time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age="+itoa(int(d.Seconds())))
		next.ServeHTTP(w, r)
	})
}

func itoa(n int) string {
	var b [20]byte
	i := len(b)
	if n == 0 {
		return "0"
	}
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func (s *Server) readyz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	snap := s.p.Snapshot()
	if snap == nil || !snap.Ready {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("initial sync not finished\n"))
		return
	}
	_, _ = w.Write([]byte("ready\n"))
}

// filterFromQuery reads the list filters from URL parameters.
func filterFromQuery(r *http.Request) inventory.Filter {
	q := r.URL.Query()
	u := strings.ToLower(q.Get("unassigned"))
	return inventory.Filter{
		Q: q.Get("q"), Cluster: q.Get("cluster"), Service: q.Get("service"), Category: q.Get("category"),
		Source: q.Get("source"), State: q.Get("state"), Unassigned: u == "1" || u == "true" || u == "on",
	}
}
