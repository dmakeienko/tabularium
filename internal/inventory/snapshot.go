// Package inventory holds the immutable snapshot that the engine publishes
// and the read-only views (matrix, lists, changes) derived from it.
package inventory

import (
	"sync"
	"time"

	"github.com/dmakeienko/tabularium/internal/config"
	"github.com/dmakeienko/tabularium/internal/store"
)

// Source states reported by /sources.
const (
	SourcePending  = "pending"
	SourceOK       = "ok"
	SourceDegraded = "degraded" // some zones could not be read
	SourceError    = "error"
	SourceStatic   = "static"
)

// ZoneStatus is the last read result of one zone.
type ZoneStatus struct {
	Name  string `json:"name"`
	Error string `json:"error,omitempty"`
}

// SourceStatus is the sync status of one source.
type SourceStatus struct {
	Name        string       `json:"name"`
	Kind        string       `json:"kind"`
	State       string       `json:"state"`
	Interval    string       `json:"interval,omitempty"`
	LastAttempt *time.Time   `json:"last_attempt,omitempty"`
	LastSuccess *time.Time   `json:"last_success,omitempty"`
	LastError   string       `json:"last_error,omitempty"`
	DurationMS  int64        `json:"duration_ms,omitempty"`
	Records     int          `json:"records"`
	Endpoints   int          `json:"endpoints"`
	Zones       []ZoneStatus `json:"zones,omitempty"`
	SyncsOK     int64        `json:"syncs_ok"`
	SyncsFailed int64        `json:"syncs_failed"`
}

// Snapshot is the complete state shown by the UI and the API. It is never
// modified after it has been published.
type Snapshot struct {
	At                 time.Time
	Config             *config.Config
	ConfigLoadedAt     time.Time
	ConfigError        string // error of the last rejected reload, if any
	ConfigReloadErrors int64
	Ready              bool // the first sync cycle has finished
	Endpoints          []store.Endpoint
	Changes            []store.Change
	Sources            []SourceStatus

	once  sync.Once
	model *Model
}

// Model returns the derived views of the snapshot, built once.
func (s *Snapshot) Model() *Model {
	s.once.Do(func() { s.model = buildModel(s) })
	return s.model
}
