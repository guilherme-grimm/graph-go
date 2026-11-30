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
// log level and format and stay out of reports. go-redis (pool dial retries)
// and the MySQL driver log at debug: the adapter already reports the error
// that matters. client-go (klog) logs at debug, its errors at warn, since a
// failing watch or a forbidden list is worth seeing.
//
// The libraries keep these loggers in package globals, so call it once, at
// the composition root, right after building the logger.
func RouteLibraries(logger *zap.SugaredLogger) {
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
	m.l.Debug(strings.TrimSpace(fmt.Sprint(v...)))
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
	s.logger.Debugw(msg, append(s.kv[:len(s.kv):len(s.kv)], kv...)...)
}

func (s *klogSink) Error(err error, msg string, kv ...any) {
	s.logger.Warnw(msg, append(append(s.kv[:len(s.kv):len(s.kv)], "err", err), kv...)...)
}

func (s *klogSink) WithValues(kv ...any) logr.LogSink {
	return &klogSink{logger: s.logger, kv: append(s.kv[:len(s.kv):len(s.kv)], kv...)}
}

func (s *klogSink) WithName(name string) logr.LogSink {
	return &klogSink{logger: s.logger.Named(name), kv: s.kv}
}
