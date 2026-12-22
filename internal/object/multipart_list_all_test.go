package object

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every upload in progress is listed: the S3 API makes its pages of them, and
// the lifecycle aborts the old ones among them.
func TestEveryMultipartUploadInProgressIsListed(t *testing.T) {
	om, buckets, cleanup := setupObjectIntegrationTest(t)
	defer cleanup()
	ctx := context.Background()
	require.NoError(t, buckets.CreateBucket(ctx, "", "many-uploads", ""))
	const started = 1005
	for i := range started {
		_, err := om.CreateMultipartUpload(ctx, "many-uploads", fmt.Sprintf("k%04d", i), http.Header{})
		require.NoError(t, err)
	}
	uploads, err := om.ListMultipartUploads(ctx, "many-uploads")
	require.NoError(t, err)
	assert.Len(t, uploads, started)
}
