package web

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/dmakeienko/tabularium/internal/inventory"
)

//go:embed templates
var templateFS embed.FS

var pages = []string{"matrix", "shared", "list", "changes", "unassigned", "sources"}

type renderer struct {
	t map[string]*template.Template
}

func newRenderer() (*renderer, error) {
	r := &renderer{t: map[string]*template.Template{}}
	for _, p := range pages {
		t, err := template.New(p).Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/"+p+".html")
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", p, err)
		}
		r.t[p] = t
	}
	return r, nil
}

var funcs = template.FuncMap{
	"add": func(a, b int) int { return a + b },
	"ago": func(t time.Time) string { return ago(time.Since(t)) },
	"agoPtr": func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return ago(time.Since(*t))
	},
	"stamp": func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") },
	"stampPtr": func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.UTC().Format("2006-01-02 15:04 UTC")
	},
	"isImage": func(icon string) bool { return strings.HasPrefix(icon, "https://") },
	"detail":  formatDetail,
	"reason":  reasonText,
	"dur":     shortDuration,
	"join":    strings.Join,
	"sortedLabels": func(m map[string]string) []string {
		out := make([]string, 0, len(m))
		for k, v := range m {
			out = append(out, k+"="+v)
		}
		sort.Strings(out)
		return out
	},
}

func ago(d time.Duration) string {
	switch {
	case d < 0, d < 45*time.Second:
		return "just now"
	case d < 90*time.Minute:
		return fmt.Sprintf("%dm ago", int(d.Round(time.Minute).Minutes()))
	case d < 36*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Round(time.Hour).Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Round(24*time.Hour).Hours()/24))
}

func shortDuration(d time.Duration) string {
	if d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
	}
	return d.String()
}

// formatDetail renders the JSON diff of a relabel entry as readable text.
func formatDetail(s string) string {
	if s == "" || s[0] != '{' {
		return s
	}
	var d map[string][2]string
	if err := json.Unmarshal([]byte(s), &d); err != nil {
		return s
	}
	keys := make([]string, 0, len(d))
	for k := range d {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s: %s → %s", k, orDash(d[k][0]), orDash(d[k][1])))
	}
	return strings.Join(parts, "; ")
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func reasonText(e inventory.Endpoint) string {
	switch e.Unassigned {
	case "unknown-cluster":
		return fmt.Sprintf("The cluster %q is not declared in the configuration.", e.ClusterRaw)
	case "no-service":
		return fmt.Sprintf("Rule %q matched, but no service was captured.", e.Rule)
	}
	return e.Unassigned
}

// page is the data every template receives.
type page struct {
	Title      string
	PageTitle  string
	Active     string
	Version    string
	Snap       *inventory.Snapshot
	M          *inventory.Model
	Unassigned int
	Problems   []string
	Data       any
}

func (s *Server) render(w http.ResponseWriter, name, pageTitle string, data any) {
	snap := s.p.Snapshot()
	if snap == nil {
		http.Error(w, "starting", http.StatusServiceUnavailable)
		return
	}
	m := snap.Model()
	p := page{Title: snap.Config.Title, PageTitle: pageTitle, Active: name, Version: s.version, Snap: snap, M: m,
		Unassigned: len(m.Unassigned), Data: data}
	if !snap.Ready {
		p.Problems = append(p.Problems, "The first sync is still running; data may be incomplete.")
	}
	if snap.ConfigError != "" {
		p.Problems = append(p.Problems, "The last configuration change was rejected, so the configuration from "+
			snap.ConfigLoadedAt.UTC().Format("2006-01-02 15:04 UTC")+" is still active: "+firstLine(snap.ConfigError))
	}
	for _, st := range snap.Sources {
		switch st.State {
		case inventory.SourceError, inventory.SourceDegraded:
			msg := "Source " + st.Name + ": " + st.LastError + "."
			if st.LastSuccess != nil {
				msg += " Showing data from the last complete read, " + ago(time.Since(*st.LastSuccess)) + "."
			}
			p.Problems = append(p.Problems, msg)
		}
	}
	var buf bytes.Buffer
	if err := s.ui.t[name].ExecuteTemplate(&buf, "layout", p); err != nil {
		s.log.Error("render page", "page", name, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(buf.Bytes())
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

func (s *Server) pageMatrix(w http.ResponseWriter, r *http.Request) {
	s.render(w, "matrix", "Matrix", nil)
}
func (s *Server) pageShared(w http.ResponseWriter, r *http.Request) {
	s.render(w, "shared", "Shared services", nil)
}
func (s *Server) pageUnassigned(w http.ResponseWriter, r *http.Request) {
	s.render(w, "unassigned", "Unassigned", nil)
}
func (s *Server) pageSources(w http.ResponseWriter, r *http.Request) {
	s.render(w, "sources", "Sources", nil)
}

type listData struct {
	Filter    inventory.Filter
	Options   inventory.Options
	Endpoints []inventory.Endpoint
	Query     string
}

func (s *Server) pageList(w http.ResponseWriter, r *http.Request) {
	snap := s.p.Snapshot()
	if snap == nil {
		http.Error(w, "starting", http.StatusServiceUnavailable)
		return
	}
	m := snap.Model()
	f := filterFromQuery(r)
	d := listData{Filter: f, Options: m.FilterOptions(), Endpoints: m.Select(f), Query: r.URL.RawQuery}
	s.render(w, "list", "List", d)
}

type changesData struct {
	Window  time.Duration
	Windows []time.Duration
	Changes []inventory.Change
}

func (s *Server) pageChanges(w http.ResponseWriter, r *http.Request) {
	snap := s.p.Snapshot()
	if snap == nil {
		http.Error(w, "starting", http.StatusServiceUnavailable)
		return
	}
	m := snap.Model()
	win, err := windowParam(r, m.NewWindow())
	if err != nil {
		http.Error(w, "invalid window", http.StatusBadRequest)
		return
	}
	if win > m.Retention() {
		win = m.Retention()
	}
	wins := []time.Duration{24 * time.Hour, m.NewWindow(), m.Retention()}
	sort.Slice(wins, func(i, j int) bool { return wins[i] < wins[j] })
	uniq := wins[:0]
	for i, w := range wins {
		if i == 0 || w != wins[i-1] {
			uniq = append(uniq, w)
		}
	}
	s.render(w, "changes", "Changes", changesData{Window: win, Windows: uniq, Changes: m.ChangesWithin(win)})
}
