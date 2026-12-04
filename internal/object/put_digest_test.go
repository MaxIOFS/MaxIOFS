package object

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"testing"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A PUT whose content is not what its Content-MD5 or its checksum names stores
// nothing. One that is keeps the checksum it was sent with.
func TestAPutChecksTheDigestsItIsSent(t *testing.T) {
	om, store, cleanup := setupTestManagerWithStore(t)
	defer cleanup()
	ctx := context.Background()
	const bucket = "digests"
	require.NoError(t, store.CreateBucket(ctx, &metadata.BucketMetadata{Name: bucket, OwnerID: "u"}))

	body := []byte("the content sent")
	md5Sum, shaSum := md5.Sum(body), sha256.Sum256(body)
	b64 := base64.StdEncoding.EncodeToString
	put := func(key string, headers http.Header) (*Object, error) {
		return om.PutObject(ctx, bucket, key, bytes.NewReader(body), headers)
	}

	_, err := put("wrong-md5", http.Header{"Content-Md5": {b64(make([]byte, md5.Size))}})
	assert.ErrorIs(t, err, ErrBadDigest)
	_, err = put("wrong-sha", http.Header{"X-Amz-Checksum-Sha256": {b64(make([]byte, sha256.Size))}})
	assert.ErrorIs(t, err, ErrBadDigest)
	for _, key := range []string{"wrong-md5", "wrong-sha"} {
		_, _, err := om.GetObject(ctx, bucket, key)
		assert.ErrorIs(t, err, ErrObjectNotFound, key)
	}

	obj, err := put("right", http.Header{"Content-Md5": {b64(md5Sum[:])}, "X-Amz-Checksum-Sha256": {b64(shaSum[:])}})
	require.NoError(t, err)
	assert.Equal(t, "SHA256", obj.ChecksumAlgorithm)
	assert.Equal(t, b64(shaSum[:]), obj.ChecksumValue)
	stored, err := om.GetObjectMetadata(ctx, bucket, "right")
	require.NoError(t, err)
	assert.Equal(t, b64(shaSum[:]), stored.ChecksumValue)
}
