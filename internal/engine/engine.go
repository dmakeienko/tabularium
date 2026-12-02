// Package engine runs the sources on a schedule, classifies what they return,
// reconciles it with the database and publishes snapshots for the web layer.
package engine

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dmakeienko/tabularium/internal/classify"
	"github.com/dmakeienko/tabularium/internal/config"
	"github.com/dmakeienko/tabularium/internal/inventory"
	"github.com/dmakeienko/tabularium/internal/source"
	"github.com/dmakeienko/tabularium/internal/source/ad"
	"github.com/dmakeienko/tabularium/internal/store"
)

// Factory builds a source from its configuration.
type Factory func(config.Source) (source.Source, error)

// DefaultFactory builds the sources that ship with Tabularium.
func DefaultFactory(c config.Source) (source.Source, error) {
	if c.Kind == config.KindActiveDirectory {
		return ad.New(c)
	}
	return nil, fmt.Errorf("source kind %q cannot be read", c.Kind)
}

// Options configure an Engine.
type Options struct {
	ConfigPath string
	Store      *store.Store
	Logger     *slog.Logger
	Factory    Factory          // defaults to DefaultFactory
	Now        func() time.Time // defaults to time.Now
	// ReadTimeout bounds one read of one source. Default 5 minutes.
	ReadTimeout time.Duration
}

// srcState is everything remembered about one source between cycles.
type srcState struct {
	cfg    config.Source
	src    source.Source // nil for static
	zones  map[string]source.Zone
	nextAt time.Time
	have   bool // at least one successful read since start

	lastAttempt, lastSuccess time.Time
	lastErr                  string
	duration                 time.Duration
	zoneStatus               []inventory.ZoneStatus
	okCount, failCount       int64
}

// readOutcome is what one read contributed to the current cycle.
type readOutcome struct {
	read       map[string]bool
	listed     map[string]bool
	complete   bool
	tombstones []source.Tombstone
	happened   bool
}

// Engine owns the sync loop.
type Engine struct {
	opt  Options
	log  *slog.Logger
	now  func() time.Time
	snap atomic.Pointer[inventory.Snapshot]

	mu             sync.Mutex // serialises cycles and reloads
	cfg            *config.Config
	cfgHash        [32]byte
	cfgLoadedAt    time.Time
	cfgErr         string
	reloadErrors   int64
	cls            *classify.Classifier
	srcs           map[string]*srcState
	order          []string // source names in config order
	ready          bool
	dirty          bool // the config changed since the last reconcile
	reloadRequests chan struct{}
}

// New loads the initial configuration. It fails if the configuration is
// invalid, so a bad first start is loud.
func New(opt Options) (*Engine, error) {
	if opt.Logger == nil {
		opt.Logger = slog.Default()
	}
	if opt.Factory == nil {
		opt.Factory = DefaultFactory
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.ReadTimeout == 0 {
		opt.ReadTimeout = 5 * time.Minute
	}
	e := &Engine{opt: opt, log: opt.Logger, now: opt.Now, srcs: map[string]*srcState{}, reloadRequests: make(chan struct{}, 1)}
	raw, err := os.ReadFile(opt.ConfigPath)
	if err != nil {
		return nil, err
	}
	cfg, err := config.Parse(raw)
	if err != nil {
		return nil, err
	}
	if err := e.apply(context.Background(), cfg, raw); err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.publish(context.Background())
	e.mu.Unlock()
	return e, nil
}

// Snapshot returns the latest published snapshot.
func (e *Engine) Snapshot() *inventory.Snapshot { return e.snap.Load() }

// Config returns the active configuration.
func (e *Engine) Config() *config.Config {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg
}

// Run syncs until ctx is cancelled. It runs a first cycle immediately.
func (e *Engine) Run(ctx context.Context) {
	e.Sync(ctx, false)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	configCheck := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.reloadRequests:
			e.CheckConfig(ctx)
			e.Sync(ctx, false)
		case <-tick.C:
			if time.Since(configCheck) >= 5*time.Second {
				configCheck = time.Now()
				if e.CheckConfig(ctx) {
					e.Sync(ctx, false)
					continue
				}
			}
			e.Sync(ctx, false)
		}
	}
}

// RequestReload asks the run loop to re-read the configuration soon.
func (e *Engine) RequestReload() {
	select {
	case e.reloadRequests <- struct{}{}:
	default:
	}
}

// CheckConfig re-reads the config file and applies it if it changed and is
// valid. An invalid file keeps the last good configuration and records the
// error. It reports whether a new configuration was applied.
func (e *Engine) CheckConfig(ctx context.Context) bool {
	raw, err := os.ReadFile(e.opt.ConfigPath)
	if err != nil {
		e.rejectConfig(ctx, fmt.Errorf("read config: %w", err))
		return false
	}
	e.mu.Lock()
	same := sha256.Sum256(raw) == e.cfgHash
	e.mu.Unlock()
	if same {
		return false
	}
	cfg, err := config.Parse(raw)
	if err != nil {
		e.rejectConfig(ctx, err)
		// Remember the hash so a broken file is reported once, not every poll.
		e.mu.Lock()
		e.cfgHash = sha256.Sum256(raw)
		e.mu.Unlock()
		return false
	}
	if err := e.apply(ctx, cfg, raw); err != nil {
		e.rejectConfig(ctx, err)
		return false
	}
	e.log.Info("configuration reloaded")
	e.mu.Lock()
	e.publish(ctx) // clears a previous config error right away
	e.mu.Unlock()
	return true
}

func (e *Engine) rejectConfig(ctx context.Context, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cfgErr == err.Error() {
		return
	}
	e.cfgErr = err.Error()
	e.reloadErrors++
	e.log.Error("configuration rejected, keeping the last good one", "error", err)
	e.publish(ctx)
}

// apply makes cfg the active configuration. Sources whose settings did not
// change keep their cache and schedule.
func (e *Engine) apply(ctx context.Context, cfg *config.Config, raw []byte) error {
	cls, err := classify.New(cfg)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	next := map[string]*srcState{}
	var order []string
	for _, sc := range cfg.Sources {
		order = append(order, sc.Name)
		if sc.Kind == config.KindStatic {
			next[sc.Name] = &srcState{cfg: sc}
			continue
		}
		if old, ok := e.srcs[sc.Name]; ok && reflect.DeepEqual(old.cfg, sc) {
			next[sc.Name] = old
			continue
		}
		src, err := e.opt.Factory(sc)
		if err != nil {
			return fmt.Errorf("source %q: %w", sc.Name, err)
		}
		next[sc.Name] = &srcState{cfg: sc, src: src, zones: map[string]source.Zone{}}
	}
	if len(cfg.Static) > 0 && cfg.StaticSource() == config.StaticSourceName {
		if _, ok := next[config.StaticSourceName]; !ok {
			order = append(order, config.StaticSourceName)
			next[config.StaticSourceName] = &srcState{cfg: config.Source{Name: config.StaticSourceName, Kind: config.KindStatic}}
		}
	}
	if e.opt.Store != nil {
		if err := e.opt.Store.DeleteSourcesNotIn(ctx, order); err != nil {
			return fmt.Errorf("drop removed sources: %w", err)
		}
	}
	if e.cfg != nil {
		if e.cfg.Server.Listen != cfg.Server.Listen || e.cfg.Storage.Path != cfg.Storage.Path {
			e.log.Warn("server.listen and storage.path only change after a restart")
		}
	}
	e.cfg, e.cls, e.srcs, e.order = cfg, cls, next, order
	e.cfgHash = sha256.Sum256(raw)
	e.cfgLoadedAt = e.now()
	e.cfgErr = ""
	e.dirty = true
	return nil
}

// Sync runs one cycle: read the sources that are due (all of them when force
// is set), classify, reconcile and publish. Errors are recorded per source and
// never abort the cycle.
func (e *Engine) Sync(ctx context.Context, force bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	outcomes := map[string]*readOutcome{}
	for _, name := range e.order {
		s := e.srcs[name]
		if s.src == nil {
			continue
		}
		if !force && now.Before(s.nextAt) {
			continue
		}
		outcomes[name] = e.read(ctx, s, now)
	}
	if len(outcomes) == 0 && !e.dirty && e.ready {
		return // nothing is due and nothing changed
	}
	e.dirty = false
	if err := e.reconcile(ctx, now, outcomes); err != nil {
		e.log.Error("reconcile failed", "error", err)
	}
	e.ready = true
	e.publish(ctx)
}

// read performs one read of one source and updates its cache.
func (e *Engine) read(ctx context.Context, s *srcState, now time.Time) *readOutcome {
	out := &readOutcome{read: map[string]bool{}, listed: map[string]bool{}}
	rctx, cancel := context.WithTimeout(ctx, e.opt.ReadTimeout)
	defer cancel()
	start := time.Now()
	res, err := s.src.Read(rctx)
	s.duration = time.Since(start)
	s.lastAttempt = now
	s.nextAt = now.Add(s.cfg.Interval.D())
	if err != nil {
		s.lastErr = err.Error()
		s.failCount++
		s.zoneStatus = nil
		e.log.Warn("source read failed", "source", s.cfg.Name, "error", err)
		return out
	}
	out.happened = true
	out.complete = res.Complete
	s.zoneStatus = s.zoneStatus[:0]
	var zoneErrs int
	for _, z := range res.Zones {
		out.listed[z.Name] = true
		st := inventory.ZoneStatus{Name: z.Name}
		if z.Err != nil {
			zoneErrs++
			st.Error = z.Err.Error()
			e.log.Warn("zone read failed, keeping cached records", "source", s.cfg.Name, "zone", z.Name, "error", z.Err)
		} else {
			s.zones[z.Name] = z
			out.read[z.Name] = true
			out.tombstones = append(out.tombstones, z.Tombstones...)
		}
		s.zoneStatus = append(s.zoneStatus, st)
	}
	if res.Complete {
		for name := range s.zones {
			if !out.listed[name] {
				delete(s.zones, name)
			}
		}
	}
	s.have = true
	if zoneErrs > 0 {
		s.lastErr = fmt.Sprintf("%d of %d zones could not be read", zoneErrs, len(res.Zones))
		s.failCount++
		return out
	}
	s.lastErr = ""
	s.lastSuccess = now
	s.okCount++
	return out
}

func (e *Engine) reconcile(ctx context.Context, now time.Time, outcomes map[string]*readOutcome) error {
	if e.opt.Store == nil {
		return errors.New("no store")
	}
	var inputs []classify.SourceRecords
	for _, name := range e.order {
		s := e.srcs[name]
		if s.src == nil || !s.have {
			continue
		}
		sr := classify.SourceRecords{Source: name}
		for _, z := range s.zones {
			sr.Records = append(sr.Records, z.Records...)
		}
		inputs = append(inputs, sr)
	}
	bySource := map[string][]classify.Candidate{}
	for _, c := range e.cls.Classify(inputs) {
		bySource[c.Source] = append(bySource[c.Source], c)
	}

	var firstErr error
	for _, name := range e.order {
		s := e.srcs[name]
		in := store.SyncInput{Source: name, Now: now, NewWindow: e.cfg.NewWindow.D()}
		if s.src == nil {
			in.Static = true
			in.Candidates = e.cls.Static()
		} else {
			if !s.have {
				continue // nothing read yet: leave the stored endpoints alone
			}
			in.Candidates = bySource[name]
			if o := outcomes[name]; o != nil && o.happened {
				in.Coverage = store.Coverage{Read: o.read, Listed: o.listed, Complete: o.complete}
				in.Tombstones = o.tombstones
			}
		}
		st, err := e.opt.Store.Reconcile(ctx, in)
		if err != nil {
			e.log.Error("reconcile source failed", "source", name, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if st.Added+st.Removed+st.Relabelled > 0 {
			e.log.Info("source reconciled", "source", name, "added", st.Added, "removed", st.Removed, "relabelled", st.Relabelled)
		}
	}
	if err := e.opt.Store.Purge(ctx, now.Add(-e.cfg.Retention.D())); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// publish rebuilds the snapshot from the database. The caller holds e.mu.
func (e *Engine) publish(ctx context.Context) {
	now := e.now()
	snap := &inventory.Snapshot{
		At: now, Config: e.cfg, ConfigLoadedAt: e.cfgLoadedAt, ConfigError: e.cfgErr,
		ConfigReloadErrors: e.reloadErrors, Ready: e.ready,
	}
	if e.opt.Store != nil {
		eps, err := e.opt.Store.Endpoints(ctx)
		if err != nil {
			e.log.Error("load endpoints", "error", err)
			return
		}
		ch, err := e.opt.Store.Changes(ctx, now.Add(-e.cfg.Retention.D()))
		if err != nil {
			e.log.Error("load changes", "error", err)
			return
		}
		snap.Endpoints, snap.Changes = eps, ch
	}
	perSource := map[string]int{}
	for _, ep := range snap.Endpoints {
		if ep.RemovedAt.IsZero() {
			perSource[ep.Source]++
		}
	}
	for _, name := range e.order {
		s := e.srcs[name]
		st := inventory.SourceStatus{Name: name, Kind: s.cfg.Kind, Endpoints: perSource[name]}
		if s.src == nil {
			st.State = inventory.SourceStatic
			st.Records = len(e.cfg.Static)
			snap.Sources = append(snap.Sources, st)
			continue
		}
		st.Interval = s.cfg.Interval.D().String()
		st.LastError, st.DurationMS = s.lastErr, s.duration.Milliseconds()
		st.SyncsOK, st.SyncsFailed = s.okCount, s.failCount
		st.Zones = append([]inventory.ZoneStatus(nil), s.zoneStatus...)
		if !s.lastAttempt.IsZero() {
			t := s.lastAttempt
			st.LastAttempt = &t
		}
		if !s.lastSuccess.IsZero() {
			t := s.lastSuccess
			st.LastSuccess = &t
		}
		for _, z := range s.zones {
			st.Records += len(z.Records)
		}
		switch {
		case s.lastAttempt.IsZero():
			st.State = inventory.SourcePending
		case s.lastErr == "":
			st.State = inventory.SourceOK
		case s.have && len(s.zoneStatus) > 0:
			st.State = inventory.SourceDegraded
		default:
			st.State = inventory.SourceError
		}
		snap.Sources = append(snap.Sources, st)
	}
	e.snap.Store(snap)
}
