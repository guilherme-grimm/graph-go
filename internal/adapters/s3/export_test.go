package s3

import (
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/guilherme-grimm/graph-go/internal/adapters"
)

// ClientOf exposes a connected adapter's SDK client to the external tests.
func ClientOf(a adapters.Adapter) *s3.Client { return a.(*adapter).client }
