package server

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/guilherme-grimm/graph-go/internal/adapters"
	"github.com/guilherme-grimm/graph-go/internal/config"
	"github.com/guilherme-grimm/graph-go/internal/graph/edges"
	"github.com/guilherme-grimm/graph-go/internal/graph/nodes"
)

func TestProbeConnectionsReportsEachService(t *testing.T) {
	cfg := &config.Config{Connections: []config.ConnectionEntry{
		{Name: "orders-db", Type: "postgres"},
		{Name: "cache", Type: "redis"},
		{Name: "docs", Type: "mongodb"},
		{Name: "assets", Type: "s3"},
	}}

	var out strings.Builder
	failed, err := ProbeConnections(cfg, testLogger, scriptedCatalog(), &out, 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, 2, failed, "redis fails to connect, mongodb to discover")

	report := out.String()
	assert.Contains(t, report, "graph-go: 2 of 4 adapters connected")
	assert.Regexp(t, `✓ orders-db\s+postgres\s+2 tables, 1 database`, report)
	assert.Regexp(t, `✗ cache\s+redis\s+dial tcp 10.0.0.4:6379: connect: connection refused`, report)
	assert.Regexp(t, `✗ docs\s+mongodb\s+list databases: unauthorized`, report)
	assert.Regexp(t, `✓ assets\s+s3\s+connected`, report)
}

// hangingAdapter blocks in Connect or Discover until released, like a dead
// host behind an adapter without its own timeout.
type hangingAdapter struct {
	release           chan struct{}
	inConnect, inDisc bool
}

func (a *hangingAdapter) Connect(adapters.ConnectionConfig) error {
	if a.inConnect {
		<-a.release
	}
	return nil
}
func (a *hangingAdapter) Discover() ([]nodes.Node, []edges.Edge, error) {
	if a.inDisc {
		<-a.release
	}
	return nil, nil, nil
}
func (a *hangingAdapter) Health() (adapters.HealthMetrics, error) { return nil, nil }
func (a *hangingAdapter) Close() error                            { return nil }

func TestProbeConnectionsTimesOut(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	cat := adapters.NewCatalog(map[string]adapters.AdapterConstructor{
		"elasticsearch": func(*zap.SugaredLogger) adapters.Adapter { return &hangingAdapter{release: release, inConnect: true} },
		"postgres":      func(*zap.SugaredLogger) adapters.Adapter { return &hangingAdapter{release: release, inDisc: true} },
		"s3":            func(*zap.SugaredLogger) adapters.Adapter { return &scriptedAdapter{} },
	})

	t.Run("hung connect names the service", func(t *testing.T) {
		cfg := &config.Config{Connections: []config.ConnectionEntry{
			{Name: "search", Type: "elasticsearch"},
			{Name: "assets", Type: "s3"},
		}}
		var out strings.Builder
		start := time.Now()
		_, err := ProbeConnections(cfg, testLogger, cat, &out, 100*time.Millisecond)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "connection probe did not finish within 100ms")
		assert.Contains(t, err.Error(), "still connecting: search (elasticsearch)")
		assert.Less(t, time.Since(start), 2*time.Second, "a hung adapter must not hang the probe")
		assert.Empty(t, out.String(), "no partial report")
	})

	t.Run("hung discover names the service", func(t *testing.T) {
		cfg := &config.Config{Connections: []config.ConnectionEntry{{Name: "db", Type: "postgres"}}}
		_, err := ProbeConnections(cfg, testLogger, cat, io.Discard, 100*time.Millisecond)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "still discovering: db (postgres)")
	})
}

func TestProbeConnectionsNothingConfigured(t *testing.T) {
	var out strings.Builder
	failed, err := ProbeConnections(&config.Config{}, testLogger, scriptedCatalog(), &out, time.Second)
	require.NoError(t, err)
	assert.Zero(t, failed)
	assert.Empty(t, out.String())
}
