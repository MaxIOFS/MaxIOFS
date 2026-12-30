package object

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMultipartUploadMissingUploadDoesNotLeavePartFile(t *testing.T) {
	ctx := context.Background()
	om, _, cleanup := setupTestManagerWithStore(t)
	defer cleanup()

	_, err := om.UploadPart(ctx, "missing-upload", 1, bytes.NewReader([]byte("orphan")))
	require.ErrorIs(t, err, ErrUploadNotFound)

	exists, existsErr := om.storage.PartExists(ctx, "missing-upload", 1)
	require.NoError(t, existsErr)
	assert.False(t, exists, "UploadPart should reject missing uploads before writing part data")
}

func TestMultipartListAndAbortMissingUploadReturnNoSuchUpload(t *testing.T) {
	ctx := context.Background()
	om, _, cleanup := setupTestManagerWithStore(t)
	defer cleanup()

	_, err := om.ListParts(ctx, "missing-upload")
	require.ErrorIs(t, err, ErrUploadNotFound)

	err = om.AbortMultipartUpload(ctx, "missing-upload")
	require.ErrorIs(t, err, ErrUploadNotFound)
}

func TestCompleteMultipartUploadValidatesETagAndOrder(t *testing.T) {
	ctx := context.Background()
	om, metaStore, cleanup := setupTestManagerWithStore(t)
	defer cleanup()

	bucket := "multipart-validation-bucket"
	key := "object.bin"
	require.NoError(t, metaStore.CreateBucket(ctx, &metadata.BucketMetadata{
		Name:     bucket,
		TenantID: "tenant-1",
		OwnerID:  "user-1",
	}))
	bucket = "tenant-1/" + bucket

	upload, err := om.CreateMultipartUpload(ctx, bucket, key, http.Header{"Content-Type": []string{"application/octet-stream"}})
	require.NoError(t, err)
	part1, err := om.UploadPart(ctx, upload.UploadID, 1, bytes.NewReader([]byte("part-one")))
	require.NoError(t, err)
	part2, err := om.UploadPart(ctx, upload.UploadID, 2, bytes.NewReader([]byte("part-two")))
	require.NoError(t, err)

	_, err = om.CompleteMultipartUpload(ctx, upload.UploadID, []Part{
		{PartNumber: 1, ETag: "00000000000000000000000000000000"},
		*part2,
	})
	require.ErrorIs(t, err, ErrInvalidPart)

	_, err = om.CompleteMultipartUpload(ctx, upload.UploadID, []Part{*part2, *part1})
	require.ErrorIs(t, err, ErrInvalidPartOrder)

	_, err = om.metadataStore.GetMultipartUpload(ctx, upload.UploadID)
	require.NoError(t, err, "failed completions must leave the upload available for retry")

	obj, err := om.CompleteMultipartUpload(ctx, upload.UploadID, []Part{*part1, *part2})
	require.NoError(t, err)
	require.NotNil(t, obj)

	_, err = om.metadataStore.GetMultipartUpload(ctx, upload.UploadID)
	assert.True(t, errors.Is(err, metadata.ErrUploadNotFound), "successful completion should remove upload metadata")
}

func TestMultipartUploadFiltersRequestHeadersFromFinalUserMetadata(t *testing.T) {
	ctx := context.Background()
	om, metaStore, cleanup := setupTestManagerWithStore(t)
	defer cleanup()

	bucket := "multipart-metadata-bucket"
	key := "object.bin"
	require.NoError(t, metaStore.CreateBucket(ctx, &metadata.BucketMetadata{
		Name:     bucket,
		TenantID: "tenant-1",
		OwnerID:  "user-1",
	}))
	bucket = "tenant-1/" + bucket

	headers := http.Header{
		"Authorization":    []string{"AWS4-HMAC-SHA256 Credential=should-not-persist"},
		"User-Agent":       []string{"aws-cli/test"},
		"X-Amz-Date":       []string{"20260503T120000Z"},
		"Host":             []string{"localhost:8080"},
		"Content-Type":     []string{"text/plain"},
		"X-Amz-Acl":        []string{"public-read"},
		"X-Amz-Grant-Read": []string{"id=a", "id=b"},
		"X-Amz-Meta-Owner": []string{
			"release-test",
		},
	}

	upload, err := om.CreateMultipartUpload(ctx, bucket, key, headers)
	require.NoError(t, err)
	require.Equal(t, "public-read", UploadPolicyHeaders(upload.Metadata).Get("x-amz-acl"), "multipart state must preserve canned ACL for S3 handler")
	require.Equal(t, "id=a,id=b", UploadPolicyHeaders(upload.Metadata).Get("x-amz-grant-read"), "a grant header sent twice is one list")
	require.NotContains(t, upload.Metadata, "authorization")
	require.NotContains(t, upload.Metadata, "user-agent")
	require.NotContains(t, upload.Metadata, "x-amz-date")
	require.NotContains(t, upload.Metadata, "host")

	part, err := om.UploadPart(ctx, upload.UploadID, 1, bytes.NewReader([]byte("multipart metadata payload")))
	require.NoError(t, err)

	obj, err := om.CompleteMultipartUpload(ctx, upload.UploadID, []Part{*part})
	require.NoError(t, err)
	require.NotNil(t, obj)
	require.Equal(t, "text/plain", obj.ContentType)
	require.Equal(t, map[string]string{"owner": "release-test"}, obj.Metadata)

	stored, err := om.GetObjectMetadata(ctx, bucket, key)
	require.NoError(t, err)
	require.Equal(t, "text/plain", stored.ContentType)
	require.Equal(t, map[string]string{"owner": "release-test"}, stored.Metadata)
	assert.NotContains(t, stored.Metadata, "authorization")
	assert.NotContains(t, stored.Metadata, "user-agent")
	assert.NotContains(t, stored.Metadata, "x-amz-date")
	assert.NotContains(t, stored.Metadata, "content-type")
	assert.NotContains(t, stored.Metadata, "x-amz-acl")
}
