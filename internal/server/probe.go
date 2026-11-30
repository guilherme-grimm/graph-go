package server

import (
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/guilherme-grimm/graph-go/internal/adapters"
	"github.com/guilherme-grimm/graph-go/internal/config"
	"github.com/guilherme-grimm/graph-go/internal/discovery"
	"github.com/guilherme-grimm/graph-go/internal/graph/edges"
	"github.com/guilherme-grimm/graph-go/internal/graph/nodes"
)

// ProbeConnections connects every connection declared in cfg the way serve
// does, runs one discovery pass over them, and writes the startup report for
// them to w. Docker and Kubernetes are not consulted: this checks the config.
// It returns how many adapters failed to connect or discover.
//
// Adapters bound their own Connect and Discover calls, but Connect takes no
// context, so timeout is a backstop over the whole probe: past it, the probe
// is abandoned and the error names the services still connecting or
// discovering. Nothing is closed then, since adapters may still be mid-call;
// the caller is expected to exit.
func ProbeConnections(cfg *config.Config, logger *zap.SugaredLogger, cat adapters.Catalog, w io.Writer, timeout time.Duration) (failed int, err error) {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	reg := adapters.NewRegistry(logger)
	entries := yamlEntries(cfg)
	tracker := newProbeTracker(entries)

	type outcome struct {
		lines []reportLine
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		res := newServiceSync(reg, cat.Wrap(tracker.wrap), entries, logger).apply(nil, "")
		g, err := reg.DiscoverAll()
		if err != nil {
			done <- outcome{err: fmt.Errorf("discover: %w", err)}
			return
		}
		done <- outcome{lines: startupReport(res, g)}
	}()

	finish := func(o outcome) (int, error) {
		defer func() {
			if err := reg.CloseAll(); err != nil {
				logger.Warnw("error closing adapters", "err", err)
			}
		}()
		if o.err != nil {
			return 0, o.err
		}
		failed := 0
		for _, l := range o.lines {
			if !l.ok {
				failed++
			}
		}
		if err := writeStartupReport(w, o.lines); err != nil {
			return failed, fmt.Errorf("write report: %w", err)
		}
		return failed, nil
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case o := <-done:
		return finish(o)
	case <-timer.C:
		// Both may be ready at once; a probe that just made it still counts.
		select {
		case o := <-done:
			return finish(o)
		default:
		}
		msg := fmt.Sprintf("connection probe did not finish within %s", timeout)
		if pending := tracker.pending(); pending != "" {
			msg += "; " + pending
		}
		return 0, fmt.Errorf("%s", msg)
	}
}

// probeTracker records which phase each probed adapter is in, so a probe that
// times out can say which services it was still waiting on.
type probeTracker struct {
	names map[uintptr]string // a YAML entry's config map → its name

	mu     sync.Mutex
	phases map[string]probePhase // service name → phase
}

type probePhase struct {
	connType, phase string
}

const (
	phaseConnecting  = "connecting"
	phaseConnected   = "connected"
	phaseDiscovering = "discovering"
	phaseDone        = "done"
)

func newProbeTracker(entries []discovery.YAMLEntry) *probeTracker {
	t := &probeTracker{names: make(map[uintptr]string, len(entries)), phases: map[string]probePhase{}}
	for _, e := range entries {
		t.names[configID(e.Config)] = e.Name
	}
	return t
}

// configID identifies a config map. The sync hands each YAML entry's map to
// Register, and Register to Connect, unchanged; that is how an adapter,
// which isn't told its name, is matched to its service.
func configID(c adapters.ConnectionConfig) uintptr {
	return reflect.ValueOf(c).Pointer()
}

func (t *probeTracker) wrap(connType string, a adapters.Adapter) adapters.Adapter {
	return &trackedAdapter{Adapter: a, connType: connType, tracker: t}
}

func (t *probeTracker) set(name, connType, phase string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.phases[name] = probePhase{connType: connType, phase: phase}
}

// pending describes the services still connecting or discovering, e.g.
// "still connecting: search (elasticsearch)", or "" when there are none.
func (t *probeTracker) pending() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	byPhase := map[string][]string{}
	for name, p := range t.phases {
		if p.phase == phaseConnecting || p.phase == phaseDiscovering {
			byPhase[p.phase] = append(byPhase[p.phase], fmt.Sprintf("%s (%s)", name, p.connType))
		}
	}
	var parts []string
	for _, phase := range []string{phaseConnecting, phaseDiscovering} {
		if names := byPhase[phase]; len(names) > 0 {
			slices.Sort(names)
			parts = append(parts, fmt.Sprintf("still %s: %s", phase, strings.Join(names, ", ")))
		}
	}
	return strings.Join(parts, "; ")
}

// trackedAdapter reports its Connect and Discover calls to a probeTracker.
type trackedAdapter struct {
	adapters.Adapter
	connType string
	tracker  *probeTracker
	name     string // set by Connect, which always comes first
}

func (a *trackedAdapter) Connect(c adapters.ConnectionConfig) error {
	a.name = a.tracker.names[configID(c)]
	if a.name == "" {
		a.name = "unnamed " + a.connType
	}
	a.tracker.set(a.name, a.connType, phaseConnecting)
	err := a.Adapter.Connect(c)
	phase := phaseConnected
	if err != nil {
		phase = phaseDone
	}
	a.tracker.set(a.name, a.connType, phase)
	return err
}

func (a *trackedAdapter) Discover() ([]nodes.Node, []edges.Edge, error) {
	a.tracker.set(a.name, a.connType, phaseDiscovering)
	defer a.tracker.set(a.name, a.connType, phaseDone)
	return a.Adapter.Discover()
}
