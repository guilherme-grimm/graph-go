package logging

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	"github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"k8s.io/klog/v2"
)

// RouteLibraries sends the logs that client libraries write on their own,
// straight to stderr by default, through logger instead, so they honour the
// log level and format and stay out of reports.
//
//   - go-redis logs at debug: its pool dial retries repeat the error the
//     adapter already reports.
//   - The MySQL driver logs at warn: a dropped connection is reported to the
//     caller only as "invalid connection", and this line is the one place
//     the cause (EOF, reset, timeout) appears.
//   - client-go (klog) logs its errors at warn, so a failing watch or a
//     forbidden list stays visible, and the rest at debug. klog hands Info,
//     Warning and Fatal to logr the same way, so its warnings land at debug.
//
// The libraries keep these loggers in package globals, so call it once, at
// the composition root, right after building the logger and before any
// client is created (the MySQL driver copies its logger into each parsed
// DSN).
func RouteLibraries(logger *zap.SugaredLogger) {
	// The caller would always be this file, not the library's.
	logger = logger.WithOptions(zap.WithCaller(false))
	redis.SetLogger(redisLogger{logger.Named("go-redis")})
	_ = mysql.SetLogger(mysqlLogger{logger.Named("mysql")}) // errors only on nil
	klog.SetLogger(logr.New(&klogSink{logger: logger.Named("client-go")}))
}

type redisLogger struct{ l *zap.SugaredLogger }

func (r redisLogger) Printf(_ context.Context, format string, v ...any) {
	r.l.Debug(strings.TrimSpace(fmt.Sprintf(format, v...)))
}

type mysqlLogger struct{ l *zap.SugaredLogger }

func (m mysqlLogger) Print(v ...any) {
	m.l.Warn(strings.TrimSpace(fmt.Sprint(v...)))
}

// klogSink is the logr sink klog writes through once RouteLibraries ran.
// klog filters by its own -v verbosity (0 unless set) before calling it.
type klogSink struct {
	logger *zap.SugaredLogger
	kv     []any
}

func (s *klogSink) Init(logr.RuntimeInfo) {}
func (s *klogSink) Enabled(int) bool      { return true }

func (s *klogSink) Info(_ int, msg string, kv ...any) {
	s.logger.Debugw(msg, s.with(kv)...)
}

func (s *klogSink) Error(err error, msg string, kv ...any) {
	if err != nil {
		kv = append([]any{"err", err}, kv...)
	}
	s.logger.Warnw(msg, s.with(kv)...)
}

func (s *klogSink) WithValues(kv ...any) logr.LogSink {
	return &klogSink{logger: s.logger, kv: s.with(kv)}
}

func (s *klogSink) WithName(name string) logr.LogSink {
	return &klogSink{logger: s.logger.Named(name), kv: s.kv}
}

// with appends kv to the sink's values in a new slice. An odd-length list
// gets a "(MISSING)" value, as klog itself does, and non-string keys are
// stringified, since zap would otherwise log a separate error for either.
func (s *klogSink) with(kv []any) []any {
	out := make([]any, 0, len(s.kv)+len(kv)+1)
	out = append(out, s.kv...)
	for i, v := range kv {
		if _, ok := v.(string); i%2 == 0 && !ok {
			v = fmt.Sprint(v)
		}
		out = append(out, v)
	}
	if len(kv)%2 == 1 {
		out = append(out, "(MISSING)")
	}
	return out
}
