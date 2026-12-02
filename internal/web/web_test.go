package web

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dmakeienko/tabularium/internal/config"
	"github.com/dmakeienko/tabularium/internal/inventory"
	"github.com/dmakeienko/tabularium/internal/store"
)

const testCfg = `
title: Test inventory
clusters:
  - {name: prod-k8s-alpha, title: alpha, labels: {type: platform}}
  - {name: old-k8s-omega, retired: true}
services:
  - {key: argocd, title: Argo CD, category: Platform, icon: "🚀"}
  - {key: logs, title: Logs, category: Platform, path: /app}
expected: {platform: [argocd, logs]}
sources: [{name: manual, kind: static}]
`

type fixed struct{ s *inventory.Snapshot }

func (f fixed) Snapshot() *inventory.Snapshot { return f.s }

var now = time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

func ep(id int64, host, svc, cluster string) store.Endpoint {
	return store.Endpoint{ID: id, Source: "dns", Key: host, Host: host, URL: "https://" + host, Service: svc, Cluster: cluster,
		Labels: map[string]string{}, FirstSeen: now.Add(-48 * time.Hour), LastSeen: now, Initial: true}
}

func stray() store.Endpoint {
	e := ep(2, "stray.example.com", "", "")
	e.Unassigned, e.Rule = "no-service", "global"
	return e
}

func newServer(t *testing.T, ready bool, eps ...store.Endpoint) *httptest.Server {
	t.Helper()
	cfg, err := config.Parse([]byte(testCfg))
	if err != nil {
		t.Fatal(err)
	}
	snap := &inventory.Snapshot{At: now, Config: cfg, ConfigLoadedAt: now, Ready: ready, Endpoints: eps,
		Changes: []store.Change{{At: now.Add(-time.Hour), Kind: "added", Host: "x.example.com", URL: "https://x.example.com", Service: "argocd", Cluster: "prod-k8s-alpha", Source: "dns"}},
		Sources: []inventory.SourceStatus{{Name: "dns", Kind: "activedirectory", State: inventory.SourceOK, Records: 3}}}
	srv, err := New(fixed{snap}, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts
}

func get(t *testing.T, url string) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func TestPagesRender(t *testing.T) {
	evil := ep(3, "evil.example.com", "argocd", "")
	evil.Labels = map[string]string{"note": `<script>alert(1)</script>`}
	ts := newServer(t, true,
		ep(1, "alpha-argocd.example.com", "argocd", "prod-k8s-alpha"),
		stray(),
		evil,
	)
	want := map[string][]string{
		"/":           {"Test inventory", "alpha-argocd.example.com", "missing", "Argo CD"},
		"/shared":     {"evil.example.com"},
		"/list":       {"alpha-argocd.example.com", "Export CSV"},
		"/list?q=zzz": {"No endpoints match"},
		"/changes":    {"x.example.com", "added"},
		"/unassigned": {"stray.example.com", "no service was captured"},
		"/sources":    {"activedirectory", "ok"},
	}
	for path, needles := range want {
		code, body, hdr := get(t, ts.URL+path)
		if code != 200 || !strings.HasPrefix(hdr.Get("Content-Type"), "text/html") {
			t.Errorf("%s: %d %s", path, code, hdr.Get("Content-Type"))
		}
		for _, n := range needles {
			if !strings.Contains(body, n) {
				t.Errorf("%s: missing %q", path, n)
			}
		}
		if strings.Contains(body, "<script>alert") {
			t.Errorf("%s: unescaped content", path)
		}
	}
}

func TestSecurityHeadersAndMethods(t *testing.T) {
	ts := newServer(t, true)
	_, _, h := get(t, ts.URL+"/")
	if !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers: %v", h)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/endpoints", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST must be refused, got %d", resp.StatusCode)
	}
	if code, _, _ := get(t, ts.URL+"/nope"); code != 404 {
		t.Errorf("unknown path: %d", code)
	}
}

func TestAPI(t *testing.T) {
	ts := newServer(t, true, ep(1, "alpha-argocd.example.com", "argocd", "prod-k8s-alpha"), stray())

	var eps struct {
		Total int                  `json:"total"`
		Items []inventory.Endpoint `json:"items"`
	}
	_, body, _ := get(t, ts.URL+"/api/v1/endpoints?cluster=prod-k8s-alpha")
	if err := json.Unmarshal([]byte(body), &eps); err != nil || eps.Total != 1 || eps.Items[0].ServiceTitle != "Argo CD" {
		t.Fatalf("%v %s", err, body)
	}
	_, body, _ = get(t, ts.URL+"/api/v1/endpoints?unassigned=1")
	if !strings.Contains(body, "stray.example.com") || strings.Contains(body, "alpha-argocd") {
		t.Errorf("unassigned filter: %s", body)
	}

	var mx struct {
		Missing int `json:"missing"`
		Columns []struct{ Name string }
		Rows    []struct {
			Service string
			Cells   []struct{ Missing bool }
		}
	}
	_, body, _ = get(t, ts.URL+"/api/v1/matrix")
	if err := json.Unmarshal([]byte(body), &mx); err != nil || mx.Missing != 1 || len(mx.Columns) != 2 {
		t.Fatalf("%v %s", err, body)
	}
	for _, path := range []string{"/api/v1/clusters", "/api/v1/services", "/api/v1/changes", "/api/v1/unassigned", "/api/v1/sources"} {
		code, body, h := get(t, ts.URL+path)
		if code != 200 || !strings.HasPrefix(h.Get("Content-Type"), "application/json") || !json.Valid([]byte(body)) {
			t.Errorf("%s: %d", path, code)
		}
	}
	if code, _, _ := get(t, ts.URL+"/api/v1/changes?window=banana"); code != 400 {
		t.Errorf("bad window: %d", code)
	}
	// The link of a service with a path gets the path appended.
	_, body, _ = get(t, ts.URL+"/api/v1/services")
	if !strings.Contains(body, `"path": "/app"`) {
		t.Errorf("services: %s", body)
	}
}

func TestCSV(t *testing.T) {
	e := ep(1, "alpha-argocd.example.com", "argocd", "prod-k8s-alpha")
	e.Labels = map[string]string{"note": "=HYPERLINK(\"http://evil\")"}
	e.Service = "argocd"
	e2 := ep(2, "=cmd.example.com", "argocd", "")
	ts := newServer(t, true, e, e2)
	code, body, h := get(t, ts.URL+"/api/v1/endpoints?format=csv")
	if code != 200 || !strings.HasPrefix(h.Get("Content-Type"), "text/csv") {
		t.Fatalf("%d %v", code, h)
	}
	if !strings.HasPrefix(body, "url,service,") || !strings.Contains(body, "alpha-argocd.example.com") {
		t.Errorf("csv: %s", body)
	}
	for _, line := range strings.Split(body, "\n")[1:] {
		for _, cell := range strings.Split(line, ",") {
			if strings.HasPrefix(cell, "=") {
				t.Errorf("formula cell not defused: %q", cell)
			}
		}
	}
}

func TestReadiness(t *testing.T) {
	if code, _, _ := get(t, newServer(t, false).URL+"/readyz"); code != 503 {
		t.Errorf("not ready: %d", code)
	}
	ts := newServer(t, true)
	if code, _, _ := get(t, ts.URL+"/readyz"); code != 200 {
		t.Errorf("ready: %d", code)
	}
	if code, body, _ := get(t, ts.URL+"/healthz"); code != 200 || body != "ok\n" {
		t.Errorf("healthz: %d %q", code, body)
	}
}

func TestMetrics(t *testing.T) {
	ts := newServer(t, true, ep(1, "alpha-argocd.example.com", "argocd", "prod-k8s-alpha"))
	_, body, _ := get(t, ts.URL+"/metrics")
	for _, want := range []string{
		`tabularium_build_info{version="test"} 1`, "tabularium_ready 1", "tabularium_config_valid 1",
		`tabularium_source_up{source="dns",kind="activedirectory"} 1`,
		`tabularium_cluster_missing_services{cluster="prod-k8s-alpha"} 1`, `tabularium_endpoints{state="active"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q\n%s", want, body)
		}
	}
}

func TestStaticAssets(t *testing.T) {
	ts := newServer(t, true)
	for _, p := range []string{"/static/style.css", "/static/htmx.min.js", "/static/favicon.svg"} {
		if code, body, _ := get(t, ts.URL+p); code != 200 || body == "" {
			t.Errorf("%s: %d", p, code)
		}
	}
}
