package server

import (
	"fmt"
	"io"
	"time"

	"go.uber.org/zap"

	"github.com/guilherme-grimm/graph-go/internal/adapters"
	"github.com/guilherme-grimm/graph-go/internal/config"
)

// ProbeConnections connects every connection declared in cfg the way serve
// does, runs one discovery pass over them, and writes the startup report for
// them to w. Docker and Kubernetes are not consulted: this checks the config.
// It returns how many adapters failed to connect or discover.
//
// Adapters bound their own Connect and Discover calls, but Connect takes no
// context, so timeout is a backstop over the whole probe: past it, the probe
// is abandoned and an error returned. Nothing is closed then, since adapters
// may still be mid-call; the caller is expected to exit.
func ProbeConnections(cfg *config.Config, logger *zap.SugaredLogger, cat adapters.Catalog, w io.Writer, timeout time.Duration) (failed int, err error) {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	reg := adapters.NewRegistry(logger)

	type outcome struct {
		lines []reportLine
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		res := newServiceSync(reg, cat, yamlEntries(cfg), logger).apply(nil, "")
		g, err := reg.DiscoverAll()
		if err != nil {
			done <- outcome{err: fmt.Errorf("discover: %w", err)}
			return
		}
		done <- outcome{lines: startupReport(res, g)}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case o := <-done:
		defer func() {
			if err := reg.CloseAll(); err != nil {
				logger.Warnw("error closing adapters", "err", err)
			}
		}()
		if o.err != nil {
			return 0, o.err
		}
		for _, l := range o.lines {
			if !l.ok {
				failed++
			}
		}
		if err := writeStartupReport(w, o.lines); err != nil {
			return failed, fmt.Errorf("write report: %w", err)
		}
		return failed, nil
	case <-timer.C:
		return 0, fmt.Errorf("connection probe did not finish within %s", timeout)
	}
}
