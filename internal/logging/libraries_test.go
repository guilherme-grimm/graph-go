package logging

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"k8s.io/klog/v2"
)

func observed(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	RouteLibraries(zap.New(core).Sugar())
	t.Cleanup(klog.ClearLogger)
	return logs
}

// #74: go-redis's pool used to print its dial retries straight to stderr.
func TestRouteLibrariesRedis(t *testing.T) {
	logs := observed(t)

	// Nothing listens on port 1, so the dial fails and the pool logs it.
	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: time.Second})
	defer c.Close()
	require.Error(t, c.Ping(context.Background()).Err())

	got := logs.FilterLoggerName("go-redis").All()
	require.NotEmpty(t, got, "go-redis logs should reach zap")
	for _, e := range got {
		assert.Equal(t, zapcore.DebugLevel, e.Level)
	}
	assert.Contains(t, got[0].Message, "127.0.0.1:1")
}

func TestRouteLibrariesKlog(t *testing.T) {
	logs := observed(t)

	klog.InfoS("watch restarted", "resource", "pods")
	klog.ErrorS(errors.New("forbidden"), "failed to list", "resource", "secrets")
	klog.Flush()

	got := logs.FilterLoggerName("client-go").All()
	require.Len(t, got, 2)
	assert.Equal(t, zapcore.DebugLevel, got[0].Level)
	assert.Equal(t, "watch restarted", got[0].Message)
	assert.Equal(t, "pods", got[0].ContextMap()["resource"])
	assert.Equal(t, zapcore.WarnLevel, got[1].Level)
	assert.Equal(t, "failed to list", got[1].Message)
	assert.Equal(t, "forbidden", got[1].ContextMap()["err"])
}

func TestRouteLibrariesMySQLBridge(t *testing.T) {
	// The driver logs only mid-protocol failures, which need a misbehaving
	// server to trigger; check the bridge it is handed instead.
	core, logs := observer.New(zapcore.DebugLevel)
	mysqlLogger{zap.New(core).Sugar()}.Print("packets.go:58: ", "unexpected EOF\n")
	require.Equal(t, 1, logs.Len())
	assert.Equal(t, "packets.go:58: unexpected EOF", logs.All()[0].Message)
	assert.Equal(t, zapcore.DebugLevel, logs.All()[0].Level)
}
