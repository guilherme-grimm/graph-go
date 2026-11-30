//go:build integration

package s3_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/guilherme-grimm/graph-go/internal/adapters"
	"github.com/guilherme-grimm/graph-go/internal/adapters/adaptertest"
	s3adapter "github.com/guilherme-grimm/graph-go/internal/adapters/s3"
)

// rustfsImage is the S3-compatible server the adapter is tested against.
// MinIO no longer publishes pullable images, so any S3 API implementation
// works here: the adapter only speaks the S3 protocol through the AWS SDK.
const (
	rustfsImage  = "rustfs/rustfs:1.0.0"
	rustfsAccess = "graphgo"
	rustfsSecret = "graphgo-secret"
)

var (
	testAdapter adapters.Adapter
	testConfig  adapters.ConnectionConfig
)

func TestMain(m *testing.M) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	container, err := testcontainers.Run(ctx, rustfsImage,
		testcontainers.WithExposedPorts("9000/tcp"),
		testcontainers.WithEnv(map[string]string{
			"RUSTFS_ACCESS_KEY": rustfsAccess,
			"RUSTFS_SECRET_KEY": rustfsSecret,
		}),
		testcontainers.WithWaitStrategy(
			wait.ForHTTP("/health").WithPort("9000/tcp").WithStartupTimeout(time.Minute),
		),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to start rustfs container: %v\n", err)
		os.Exit(1)
	}
	defer container.Terminate(ctx)

	endpoint, err := container.PortEndpoint(ctx, "9000/tcp", "")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to get rustfs endpoint: %v\n", err)
		os.Exit(1)
	}

	// Seed: create buckets and objects with prefixes
	cfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion("us-east-1"),
		awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(rustfsAccess, rustfsSecret, ""),
		),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load aws config: %v\n", err)
		os.Exit(1)
	}

	client := awss3.NewFromConfig(cfg, func(o *awss3.Options) {
		o.BaseEndpoint = aws.String("http://" + endpoint)
		o.UsePathStyle = true
	})

	buckets := []string{"test-bucket-1", "test-bucket-2"}
	for _, b := range buckets {
		if _, err := client.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String(b)}); err != nil {
			fmt.Fprintf(os.Stderr, "failed to create bucket %s: %v\n", b, err)
			os.Exit(1)
		}
	}

	// Add objects with prefixes to test-bucket-1
	prefixes := []string{"data/file1.txt", "logs/file2.txt"}
	for _, key := range prefixes {
		if _, err := client.PutObject(ctx, &awss3.PutObjectInput{
			Bucket: aws.String("test-bucket-1"),
			Key:    aws.String(key),
			Body:   strings.NewReader("content"),
		}); err != nil {
			fmt.Fprintf(os.Stderr, "failed to put object %s: %v\n", key, err)
			os.Exit(1)
		}
	}

	// Connect the adapter under test
	testConfig = adapters.ConnectionConfig{
		"region":            "us-east-1",
		"access_key_id":     rustfsAccess,
		"secret_access_key": rustfsSecret,
		"endpoint":          "http://" + endpoint,
	}
	testAdapter = s3adapter.New(zap.NewNop().Sugar())
	if err := testAdapter.Connect(testConfig); err != nil {
		fmt.Fprintf(os.Stderr, "failed to connect adapter: %v\n", err)
		os.Exit(1)
	}

	code := m.Run()

	testAdapter.Close()
	os.Exit(code)
}

func TestContract(t *testing.T) {
	adaptertest.RunContractTests(t, testAdapter, func() adapters.Adapter { return s3adapter.New(zap.NewNop().Sugar()) }, testConfig, adaptertest.ContractOpts{
		MinNodes:           4, // 2 buckets + 2 prefixes
		MinEdges:           2, // 2 contains (prefixes in test-bucket-1)
		RootNodeType:       "bucket",
		ChildNodeTypes:     []string{"storage"},
		MultiRoot:          true,
		SkipConnectMissing: true,
		RequiredHealthKeys: []string{
			"status",
			"bucket_count",
		},
	})
}

func TestDiscover_BucketNodeIDs(t *testing.T) {
	allNodes, _, err := testAdapter.Discover()
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}

	for _, n := range allNodes {
		if !strings.HasPrefix(n.Id, "s3-") {
			t.Errorf("node ID %q does not start with \"s3-\"", n.Id)
		}
	}
}

func TestHealth_BucketCount(t *testing.T) {
	metrics, err := testAdapter.Health()
	if err != nil {
		t.Fatalf("Health returned error: %v", err)
	}

	count, ok := metrics["bucket_count"].(int)
	if !ok {
		t.Fatal("bucket_count missing or not an int")
	}
	if count < 2 {
		t.Errorf("bucket_count = %d, want at least 2", count)
	}
}

// #76: the SDK logs through the adapter's zap logger, not its own stderr one.
func TestConnect_SDKLogsGoThroughZap(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	a := s3adapter.New(zap.New(core, zap.AddCaller()).Sugar())
	require.NoError(t, a.Connect(testConfig))
	defer a.Close()

	// Ask the SDK to log this one request; it does so through the logger the
	// client was configured with.
	_, err := s3adapter.ClientOf(a).ListBuckets(context.Background(), &awss3.ListBucketsInput{},
		func(o *awss3.Options) { o.ClientLogMode = aws.LogRequest })
	require.NoError(t, err)

	// Other SDK warnings (a bad Date header, say) could also arrive; pick the
	// request log.
	got := logs.FilterLoggerName("aws-sdk").FilterMessageSnippet("GET /").All()
	require.NotEmpty(t, got, "SDK logs should reach zap")
	assert.Equal(t, zapcore.DebugLevel, got[0].Level)
	assert.Contains(t, got[0].Message, "GET /")
	assert.False(t, got[0].Caller.Defined, "the bridge's own func is no useful caller")
}
