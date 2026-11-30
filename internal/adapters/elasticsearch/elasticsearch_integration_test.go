//go:build integration

package elasticsearch_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	es "github.com/elastic/go-elasticsearch/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcelastic "github.com/testcontainers/testcontainers-go/modules/elasticsearch"
	"go.uber.org/zap"

	"github.com/guilherme-grimm/graph-go/internal/adapters"
	"github.com/guilherme-grimm/graph-go/internal/adapters/adaptertest"
	elasticsearchadapter "github.com/guilherme-grimm/graph-go/internal/adapters/elasticsearch"
)

var (
	testAdapter adapters.Adapter
	testConfig  adapters.ConnectionConfig
)

func TestMain(m *testing.M) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	container, err := tcelastic.Run(ctx, "elasticsearch:8.12.0",
		testcontainers.WithEnv(map[string]string{
			"xpack.security.enabled":               "false",
			"xpack.security.http.ssl.enabled":      "false",
			"xpack.security.transport.ssl.enabled": "false",
		}),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to start elasticsearch container: %v\n", err)
		os.Exit(1)
	}
	defer container.Terminate(ctx)

	endpoint := container.Settings.Address

	// Seed indices using the ES client directly
	client, err := es.NewClient(
		es.Config{Addresses: []string{endpoint}},
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create seed client: %v\n", err)
		os.Exit(1)
	}

	indices := []string{"test-index-1", "test-index-2", "test-index-3"}
	for _, idx := range indices {
		res, err := client.Indices.Create(idx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to create index %s: %v\n", idx, err)
			os.Exit(1)
		}
		res.Body.Close()

		res, err = client.Index(idx, strings.NewReader(`{"field":"value"}`))
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to index document in %s: %v\n", idx, err)
			os.Exit(1)
		}
		res.Body.Close()
	}

	// Refresh to make documents searchable
	res, err := client.Indices.Refresh()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to refresh indices: %v\n", err)
		os.Exit(1)
	}
	res.Body.Close()

	// Connect the adapter under test
	testConfig = adapters.ConnectionConfig{"endpoint": endpoint}
	testAdapter = elasticsearchadapter.New(zap.NewNop().Sugar())
	if err := testAdapter.Connect(testConfig); err != nil {
		fmt.Fprintf(os.Stderr, "failed to connect adapter: %v\n", err)
		os.Exit(1)
	}

	code := m.Run()

	testAdapter.Close()
	os.Exit(code)
}

func TestContract(t *testing.T) {
	adaptertest.RunContractTests(t, testAdapter, func() adapters.Adapter { return elasticsearchadapter.New(zap.NewNop().Sugar()) }, testConfig, adaptertest.ContractOpts{
		MinNodes:       4, // 1 root + 3 indices
		MinEdges:       3, // 3 contains
		RootNodeType:   "elasticsearch",
		ChildNodeTypes: []string{"index"},
		RequiredHealthKeys: []string{
			"status",
			"cluster_name",
			"cluster_status",
			"number_of_nodes",
			"active_shards",
		},
	})
}

func TestDiscover_SkipsSystemIndices(t *testing.T) {
	nodes, _, err := testAdapter.Discover()
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}

	for _, n := range nodes {
		if n.Parent != "" && strings.HasPrefix(n.Name, ".") {
			t.Errorf("system index %q should have been filtered out", n.Name)
		}
	}
}

func TestHealth_ClusterMetrics(t *testing.T) {
	metrics, err := testAdapter.Health()
	if err != nil {
		t.Fatalf("Health returned error: %v", err)
	}

	numNodes, ok := metrics["number_of_nodes"].(int)
	if !ok {
		t.Fatal("number_of_nodes missing or not an int")
	}
	if numNodes != 1 {
		t.Errorf("number_of_nodes = %d, want 1 (single-node cluster)", numNodes)
	}

	clusterStatus, ok := metrics["cluster_status"].(string)
	if !ok {
		t.Fatal("cluster_status missing or not a string")
	}
	if clusterStatus != "green" && clusterStatus != "yellow" {
		t.Errorf("cluster_status = %q, want green or yellow", clusterStatus)
	}
}

// #71: IDs don't carry the endpoint, which for a container is an IP that
// changes on every recreate.
func TestDiscover_IDsDontCarryTheEndpoint(t *testing.T) {
	ns, es, err := testAdapter.Discover()
	require.NoError(t, err)
	var nodeIDs, edgeIDs []string
	for _, n := range ns {
		nodeIDs = append(nodeIDs, n.Id)
	}
	for _, e := range es {
		edgeIDs = append(edgeIDs, e.Id)
	}
	assert.Subset(t, nodeIDs, []string{"es", "es-test-index-1", "es-test-index-2", "es-test-index-3"})
	assert.Subset(t, edgeIDs, []string{"es-contains-test-index-1", "es-contains-test-index-2", "es-contains-test-index-3"})
}
