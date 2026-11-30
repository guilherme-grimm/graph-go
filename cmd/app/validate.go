package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/guilherme-grimm/graph-go/internal/adapters/catalog"
	"github.com/guilherme-grimm/graph-go/internal/config"
	"github.com/guilherme-grimm/graph-go/internal/logging"
	"github.com/guilherme-grimm/graph-go/internal/server"
)

func newValidateCmd() *cobra.Command {
	var (
		connect bool
		timeout time.Duration
	)

	cmd := &cobra.Command{
		Use:          "validate",
		Short:        "Check the config file and exit; no server is started.",
		Long:         "validate parses the config file and reports every problem it finds: missing required fields, unknown connection types, and unknown keys (which serve silently ignores). With --connect it then connects to every configured service the way serve does and reports ✓/✗ per service, in the format of serve's startup report; Docker and Kubernetes are not consulted. Exits non-zero when the config is invalid or a connection fails. The report goes to stderr.",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			configPath, _ := cmd.Flags().GetString("config")
			if connect && timeout <= 0 {
				return errors.New("--timeout must be positive")
			}
			if err := runValidate(cmd, configPath); err != nil {
				return err
			}
			if !connect {
				return nil
			}
			return runConnectProbe(cmd, configPath, timeout)
		},
	}

	cmd.Flags().BoolVar(&connect, "connect", false, "also connect to every configured service and report ✓/✗ per service")
	cmd.Flags().DurationVar(&timeout, "timeout", 60*time.Second, "give up on --connect after this long, if an adapter's own timeouts don't fire first")

	return cmd
}

func runValidate(cmd *cobra.Command, configPath string) error {
	problems, err := config.Check(configPath)
	if err != nil {
		return err
	}

	var report strings.Builder
	if len(problems) == 0 {
		fmt.Fprintf(&report, "✓ %s is valid\n", configPath)
	} else {
		fmt.Fprintf(&report, "✗ %s has %d problem(s):\n", configPath, len(problems))
		for _, p := range problems {
			fmt.Fprintf(&report, "  - %s\n", p)
		}
	}
	if _, err := io.WriteString(cmd.ErrOrStderr(), report.String()); err != nil {
		return fmt.Errorf("write report: %w", err)
	}

	if len(problems) > 0 {
		return fmt.Errorf("invalid config: %s", configPath)
	}
	return nil
}

// runConnectProbe probes the connections of an already validated config.
func runConnectProbe(cmd *cobra.Command, configPath string, timeout time.Duration) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if len(cfg.Connections) == 0 {
		_, err := io.WriteString(cmd.ErrOrStderr(), "no connections configured, nothing to probe\n")
		return err
	}

	// Adapter logs would repeat each ✗ line; show them only when asked for,
	// by the flag or by LOG_LEVEL (which only sets the flag's default).
	logger := zap.NewNop().Sugar()
	if f := cmd.Flag("log-level"); f != nil && (f.Changed || os.Getenv("LOG_LEVEL") != "") {
		logFormat, _ := cmd.Flags().GetString("log-format")
		if logger, err = logging.New(f.Value.String(), logFormat); err != nil {
			return err
		}
		defer logger.Sync() //nolint:errcheck // stderr sync may fail on some TTYs
	}
	logging.RouteLibraries(logger)

	failed, err := server.ProbeConnections(cfg, logger, catalog.Default(), cmd.ErrOrStderr(), timeout)
	if err != nil {
		return err
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d connection(s) failed", failed, len(cfg.Connections))
	}
	return nil
}
