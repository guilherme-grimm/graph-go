package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateCommand(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantErr    bool
		wantStderr []string
	}{
		{
			name: "valid config exits zero",
			body: `
connections:
  - name: db
    type: postgres
    dsn: postgres://localhost/db
`,
			wantStderr: []string{"✓", "is valid"},
		},
		{
			name: "invalid config exits non-zero and lists every problem",
			body: `
connections:
  - name: db
    type: postgres
  - name: queue
    type: kafka
`,
			wantErr: true,
			wantStderr: []string{
				"2 problem(s)",
				"(db): 'dsn' is required for postgres",
				`(queue): unknown type "kafka"`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tt.body), 0o600))

			stdout, stderr, err := executeCommand(newRootCmd(), "validate", "-c", path)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Empty(t, stdout, "stdout should stay empty")
			for _, sub := range tt.wantStderr {
				assert.Contains(t, stderr, sub)
			}
		})
	}
}

func TestValidateMissingFileFails(t *testing.T) {
	_, _, err := executeCommand(newRootCmd(), "validate", "-c", filepath.Join(t.TempDir(), "nope.yaml"))
	require.Error(t, err, "missing config file")
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func TestValidateConnect(t *testing.T) {
	t.Run("dead service: ✗ with the error, exits non-zero", func(t *testing.T) {
		// Nothing listens on port 1, so the real redis adapter is refused at once.
		path := writeConfig(t, `
connections:
  - name: cache
    type: redis
    uri: redis://127.0.0.1:1
`)
		stdout, stderr, err := executeCommand(newRootCmd(), "validate", "--connect", "-c", path)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "1 of 1 connection(s) failed")
		assert.Empty(t, stdout, "stdout should stay empty")
		assert.Contains(t, stderr, "is valid")
		assert.Contains(t, stderr, "graph-go: 0 of 1 adapters connected")
		assert.Regexp(t, `✗ cache\s+redis\s+.*connection refused`, stderr)
		assert.NotContains(t, stderr, "adapter register failed", "adapter logs stay quiet by default")
	})

	t.Run("invalid config: no probe", func(t *testing.T) {
		path := writeConfig(t, `
connections:
  - name: cache
    type: redis
`)
		_, stderr, err := executeCommand(newRootCmd(), "validate", "--connect", "-c", path)
		require.Error(t, err)
		assert.Contains(t, stderr, "1 problem(s)")
		assert.NotContains(t, stderr, "adapters connected")
	})

	t.Run("no connections: nothing to probe, exits zero", func(t *testing.T) {
		path := writeConfig(t, "server:\n  port: 8080\n")
		_, stderr, err := executeCommand(newRootCmd(), "validate", "--connect", "-c", path)
		require.NoError(t, err)
		assert.Contains(t, stderr, "nothing to probe")
	})

	t.Run("non-positive timeout is rejected", func(t *testing.T) {
		path := writeConfig(t, "connections:\n  - name: cache\n    type: redis\n    uri: redis://127.0.0.1:1\n")
		_, _, err := executeCommand(newRootCmd(), "validate", "--connect", "--timeout", "0s", "-c", path)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--timeout must be positive")
	})
}
