package logging

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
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
	// AddCaller, as logging.New's config does, so dropping it is observable.
	RouteLibraries(zap.New(core, zap.AddCaller()).Sugar())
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

func TestRouteLibrariesMySQL(t *testing.T) {
	logs := observed(t)

	// The driver copies its logger into each config it builds, which is what
	// sql.Open does from a DSN; the driver itself logs only mid-protocol
	// failures, which need a misbehaving server to trigger.
	mysql.NewConfig().Logger.Print("packets.go:58: ", "unexpected EOF\n")

	got := logs.FilterLoggerName("mysql").All()
	require.Len(t, got, 1, "RouteLibraries installs the mysql logger")
	assert.Equal(t, "packets.go:58: unexpected EOF", got[0].Message)
	assert.Equal(t, zapcore.WarnLevel, got[0].Level, "the cause of 'invalid connection' must stay visible")
}

func TestRouteLibrariesKlogEdgeCases(t *testing.T) {
	logs := observed(t)

	klog.InfoS("dangling key", "k")  // odd-length list
	klog.InfoS("number key", 1, "v") // non-string key
	klog.Error("plain error")        // klog passes a nil error
	klog.Background().WithValues("a", 1).WithName("x").Info("scoped")
	klog.Flush()

	assert.Empty(t, logs.FilterLevelExact(zapcore.ErrorLevel).All(), "no stray zap error for odd lists or non-string keys")
	got := logs.FilterLoggerName("client-go").All()
	require.Len(t, got, 4)
	assert.Equal(t, "(MISSING)", got[0].ContextMap()["k"])
	assert.Equal(t, "v", got[1].ContextMap()["1"])
	assert.Equal(t, zapcore.WarnLevel, got[2].Level)
	assert.NotContains(t, got[2].ContextMap(), "err", "no err key for a nil error")
	scoped := logs.FilterMessage("scoped").All()
	require.Len(t, scoped, 1)
	assert.Equal(t, int64(1), scoped[0].ContextMap()["a"])
	assert.Equal(t, "x", scoped[0].ContextMap()["logger"], "klogr passes names as a key")
	for _, e := range logs.All() {
		assert.False(t, e.Caller.Defined, "the bridge's own file is no useful caller")
	}
}
