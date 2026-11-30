package adapters_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/guilherme-grimm/graph-go/internal/adapters"
)

type wrapped struct {
	adapters.Adapter
	connType string
}

func TestCatalogWrap(t *testing.T) {
	inner := &stubAdapter{}
	cat := adapters.NewCatalog(map[string]adapters.AdapterConstructor{
		"postgres": func(*zap.SugaredLogger) adapters.Adapter { return inner },
	})
	w := cat.Wrap(func(connType string, a adapters.Adapter) adapters.Adapter {
		return &wrapped{Adapter: a, connType: connType}
	})

	got, err := w.New("postgres", nil)
	require.NoError(t, err)
	require.IsType(t, &wrapped{}, got)
	assert.Equal(t, "postgres", got.(*wrapped).connType)
	assert.Same(t, inner, got.(*wrapped).Adapter)

	orig, err := cat.New("postgres", nil)
	require.NoError(t, err)
	assert.Same(t, inner, orig, "the original catalog is unchanged")

	_, err = w.New("kafka", nil)
	assert.Error(t, err, "unknown types stay unknown")
}
