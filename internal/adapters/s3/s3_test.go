package s3

import (
	"testing"

	"github.com/aws/smithy-go/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestSDKLoggerLevels(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	l := sdkLogger(zap.New(core).Sugar())
	l.Logf(logging.Warn, "Response has no supported checksum. Not validating response payload.")
	l.Logf(logging.Debug, "Request\n%v", "GET / HTTP/1.1\r\n\r\n")

	require.Equal(t, 2, logs.Len())
	assert.Equal(t, zapcore.WarnLevel, logs.All()[0].Level)
	assert.Equal(t, zapcore.DebugLevel, logs.All()[1].Level)
	assert.Equal(t, "Request\nGET / HTTP/1.1", logs.All()[1].Message, "trailing blank lines trimmed")
}
