package web

import (
	"encoding/csv"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/dmakeienko/tabularium/internal/config"
	"github.com/dmakeienko/tabularium/internal/inventory"
)

type listResponse struct {
	GeneratedAt time.Time `json:"generated_at"`
	Total       int       `json:"total"`
	Items       any       `json:"items"`
}

type matrixResponse struct {
	GeneratedAt time.Time `json:"generated_at"`
	inventory.Matrix
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) model(w http.ResponseWriter) (*inventory.Snapshot, *inventory.Model, bool) {
	snap := s.p.Snapshot()
	if snap == nil {
		writeError(w, http.StatusServiceUnavailable, "starting")
		return nil, nil, false
	}
	return snap, snap.Model(), true
}

func list[T any](snap *inventory.Snapshot, items []T) listResponse {
	if items == nil {
		items = []T{}
	}
	return listResponse{GeneratedAt: snap.At, Total: len(items), Items: items}
}

func (s *Server) apiEndpoints(w http.ResponseWriter, r *http.Request) {
	snap, m, ok := s.model(w)
	if !ok {
		return
	}
	eps := m.Select(filterFromQuery(r))
	if r.URL.Query().Get("format") == "csv" {
		writeCSV(w, eps)
		return
	}
	writeJSON(w, http.StatusOK, list(snap, eps))
}

func writeCSV(w http.ResponseWriter, eps []inventory.Endpoint) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="endpoints.csv"`)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"url", "service", "service_title", "category", "cluster", "hosted_on", "source", "state",
		"unassigned", "first_seen", "last_seen", "source_created_at", "removed_at", "labels"})
	ts := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	}
	for _, e := range eps {
		keys := make([]string, 0, len(e.Labels))
		for k := range e.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var labels []string
		for _, k := range keys {
			labels = append(labels, k+"="+e.Labels[k])
		}
		_ = cw.Write([]string{csvSafe(e.URL), csvSafe(e.Service), csvSafe(e.ServiceTitle), csvSafe(e.Category), csvSafe(e.Cluster),
			csvSafe(e.HostedOn), csvSafe(e.Source), e.State, e.Unassigned, e.FirstSeen.UTC().Format(time.RFC3339),
			e.LastSeen.UTC().Format(time.RFC3339), ts(e.SourceCreated), ts(e.RemovedAt), csvSafe(strings.Join(labels, ";"))})
	}
	cw.Flush()
}

// csvSafe defuses spreadsheet formula injection: a cell that starts with a
// formula character gets a leading quote.
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func (s *Server) apiClusters(w http.ResponseWriter, _ *http.Request) {
	if snap, m, ok := s.model(w); ok {
		writeJSON(w, http.StatusOK, list(snap, m.Clusters))
	}
}

func (s *Server) apiServices(w http.ResponseWriter, _ *http.Request) {
	if snap, m, ok := s.model(w); ok {
		writeJSON(w, http.StatusOK, list(snap, m.Services))
	}
}

func (s *Server) apiMatrix(w http.ResponseWriter, _ *http.Request) {
	if snap, m, ok := s.model(w); ok {
		writeJSON(w, http.StatusOK, matrixResponse{GeneratedAt: snap.At, Matrix: m.Matrix})
	}
}

func (s *Server) apiChanges(w http.ResponseWriter, r *http.Request) {
	snap, m, ok := s.model(w)
	if !ok {
		return
	}
	win, err := windowParam(r, m.NewWindow())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list(snap, m.ChangesWithin(win)))
}

func (s *Server) apiUnassigned(w http.ResponseWriter, _ *http.Request) {
	if snap, m, ok := s.model(w); ok {
		writeJSON(w, http.StatusOK, list(snap, m.Unassigned))
	}
}

func (s *Server) apiSources(w http.ResponseWriter, _ *http.Request) {
	snap := s.p.Snapshot()
	if snap == nil {
		writeError(w, http.StatusServiceUnavailable, "starting")
		return
	}
	writeJSON(w, http.StatusOK, list(snap, snap.Sources))
}

// windowParam reads ?window=7d; def is used when it is absent.
func windowParam(r *http.Request, def time.Duration) (time.Duration, error) {
	v := r.URL.Query().Get("window")
	if v == "" {
		return def, nil
	}
	return config.ParseDuration(v)
}
