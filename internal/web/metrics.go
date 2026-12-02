package web

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/dmakeienko/tabularium/internal/inventory"
)

// metrics writes the Prometheus text exposition. Values are computed from the
// current snapshot, so there is no separate registry to keep in step.
func (s *Server) metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	snap := s.p.Snapshot()
	mw := &metricWriter{w: w}
	mw.family("tabularium_build_info", "gauge", "Build information.")
	mw.sample("tabularium_build_info", 1, "version", s.version)
	if snap == nil {
		return
	}
	mw.family("tabularium_ready", "gauge", "1 once the first sync cycle has finished.")
	mw.sample("tabularium_ready", b2f(snap.Ready))
	mw.family("tabularium_config_valid", "gauge", "0 when the last configuration change was rejected.")
	mw.sample("tabularium_config_valid", b2f(snap.ConfigError == ""))
	mw.family("tabularium_config_reload_errors_total", "counter", "Rejected configuration reloads.")
	mw.sample("tabularium_config_reload_errors_total", float64(snap.ConfigReloadErrors))
	mw.family("tabularium_config_last_reload_timestamp_seconds", "gauge", "When the active configuration was loaded.")
	mw.sample("tabularium_config_last_reload_timestamp_seconds", float64(snap.ConfigLoadedAt.Unix()))

	mw.family("tabularium_source_up", "gauge", "1 when the last read of the source was complete and successful.")
	for _, st := range snap.Sources {
		if st.State != inventory.SourceStatic {
			mw.sample("tabularium_source_up", b2f(st.State == inventory.SourceOK), "source", st.Name, "kind", st.Kind)
		}
	}
	mw.family("tabularium_source_last_success_timestamp_seconds", "gauge", "Time of the last complete successful read.")
	for _, st := range snap.Sources {
		if st.LastSuccess != nil {
			mw.sample("tabularium_source_last_success_timestamp_seconds", float64(st.LastSuccess.Unix()), "source", st.Name)
		}
	}
	mw.family("tabularium_source_sync_duration_seconds", "gauge", "Duration of the last read.")
	mw.family("tabularium_source_records", "gauge", "Cached DNS records (static: configured entries).")
	mw.family("tabularium_source_zone_errors", "gauge", "Zones that failed in the last read.")
	mw.family("tabularium_source_syncs_total", "counter", "Reads by result.")
	for _, st := range snap.Sources {
		mw.sample("tabularium_source_records", float64(st.Records), "source", st.Name)
		if st.State == inventory.SourceStatic {
			continue
		}
		zerr := 0
		for _, z := range st.Zones {
			if z.Error != "" {
				zerr++
			}
		}
		mw.sample("tabularium_source_sync_duration_seconds", float64(st.DurationMS)/1000, "source", st.Name)
		mw.sample("tabularium_source_zone_errors", float64(zerr), "source", st.Name)
		mw.sample("tabularium_source_syncs_total", float64(st.SyncsOK), "source", st.Name, "result", "ok")
		mw.sample("tabularium_source_syncs_total", float64(st.SyncsFailed), "source", st.Name, "result", "error")
	}

	m := snap.Model()
	counts := map[string]int{inventory.StateActive: 0, inventory.StateNew: 0, inventory.StateRemoved: 0}
	for _, e := range m.Endpoints {
		counts[e.State]++
	}
	mw.family("tabularium_endpoints", "gauge", "Endpoints by state.")
	for _, state := range []string{inventory.StateActive, inventory.StateNew, inventory.StateRemoved} {
		mw.sample("tabularium_endpoints", float64(counts[state]), "state", state)
	}
	mw.family("tabularium_endpoints_unassigned", "gauge", "Live endpoints that need attention (unknown cluster or no service).")
	mw.sample("tabularium_endpoints_unassigned", float64(len(m.Unassigned)))
	mw.family("tabularium_cluster_missing_services", "gauge", "Expected services that were not found, per cluster.")
	for _, c := range m.Clusters {
		mw.sample("tabularium_cluster_missing_services", float64(len(c.Missing)), "cluster", c.Name)
	}
}

type metricWriter struct{ w io.Writer }

func (m *metricWriter) family(name, typ, help string) {
	_, _ = fmt.Fprintf(m.w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
}

func (m *metricWriter) sample(name string, v float64, labels ...string) {
	var sb strings.Builder
	sb.WriteString(name)
	if len(labels) > 0 {
		sb.WriteByte('{')
		for i := 0; i+1 < len(labels); i += 2 {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `%s="%s"`, labels[i], escapeLabel(labels[i+1]))
		}
		sb.WriteByte('}')
	}
	_, _ = fmt.Fprintf(m.w, "%s %g\n", sb.String(), v)
}

func escapeLabel(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
