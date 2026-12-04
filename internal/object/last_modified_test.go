package object

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A write keeps its Last-Modified in whole seconds, as HTTP dates give it: a
// conditional request made with the date a client was given finds the object
// not modified since. A PUT and a multipart upload alike.
func TestAWriteKeepsItsLastModifiedInWholeSeconds(t *testing.T) {
	om, store, cleanup := setupTestManagerWithStore(t)
	defer cleanup()
	ctx := context.Background()
	require.NoError(t, store.CreateBucket(ctx, &metadata.BucketMetadata{Name: "dates", OwnerID: "u"}))

	put, err := om.PutObject(ctx, "dates", "put", strings.NewReader("data"), http.Header{})
	require.NoError(t, err)
	upload, err := om.CreateMultipartUpload(ctx, "dates", "multipart", http.Header{})
	require.NoError(t, err)
	part, err := om.UploadPart(ctx, upload.UploadID, 1, strings.NewReader("data"))
	require.NoError(t, err)
	completed, err := om.CompleteMultipartUpload(ctx, upload.UploadID, []Part{{PartNumber: 1, ETag: part.ETag}})
	require.NoError(t, err)

	for _, written := range []*Object{put, completed} {
		stored, err := om.GetObjectMetadata(ctx, "dates", written.Key)
		require.NoError(t, err)
		for _, obj := range []*Object{written, stored} {
			assert.Zero(t, obj.LastModified.Nanosecond(), written.Key)
		}
	}
}
