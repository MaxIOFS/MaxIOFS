package s3compat

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A chunk of one byte is a chunk, not the end of the body. A chunk may be as
// large as the largest size, and no larger.
func TestAwsChunkedReaderChunkSizes(t *testing.T) {
	output, err := io.ReadAll(NewAwsChunkedReader(strings.NewReader("1\r\nH\r\n1\r\ni\r\n0\r\n\r\n")))
	require.NoError(t, err)
	assert.Equal(t, "Hi", string(output))

	_, err = io.ReadAll(NewAwsChunkedReader(strings.NewReader(fmt.Sprintf("%x\r\n", maxAwsChunkedChunkSize))))
	require.Error(t, err, "the chunk's data is missing")
	assert.NotErrorIs(t, err, ErrInvalidAwsChunkedSize, "the largest size is taken")
	_, err = io.ReadAll(NewAwsChunkedReader(strings.NewReader(fmt.Sprintf("%x\r\n", maxAwsChunkedChunkSize+1))))
	assert.ErrorIs(t, err, ErrInvalidAwsChunkedSize, "one byte more is not")
}

// An aws-chunked body whose chunk size is not hexadecimal, or above the
// limit, is the client's error: 400 for an object and for a part, and nothing
// is stored.
func TestS3AnAwsChunkedBodyWithABadChunkSizeIsRefused(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	require.NoError(t, env.bucketManager.CreateBucket(t.Context(), env.tenantID, "chunks", env.userID))
	headers := map[string]string{
		"Content-Encoding":             "aws-chunked",
		"X-Amz-Decoded-Content-Length": "11",
		"X-Amz-Content-Sha256":         "STREAMING-UNSIGNED-PAYLOAD-TRAILER",
	}
	upload, err := env.objectManager.CreateMultipartUpload(t.Context(), env.tenantID+"/chunks", "parts", http.Header{})
	require.NoError(t, err)
	for name, size := range map[string]string{
		"not hexadecimal": "zz",
		"above the limit": fmt.Sprintf("%x", maxAwsChunkedChunkSize+1),
	} {
		body := []byte(size + "\r\nhello world\r\n0\r\n\r\n")
		w := env.sendSigned("PUT", "/chunks/object", body, headers)
		assert.Equal(t, http.StatusBadRequest, w.Code, "%s: %s", name, w.Body.String())
		assert.Contains(t, w.Body.String(), "<Code>InvalidRequest</Code>", name)
		_, err := env.objectManager.GetObjectMetadata(t.Context(), env.tenantID+"/chunks", "object")
		assert.Error(t, err, "%s: nothing is stored", name)

		w = env.sendSigned("PUT", "/chunks/parts?partNumber=1&uploadId="+upload.UploadID, body, headers)
		assert.Equal(t, http.StatusBadRequest, w.Code, "%s, a part: %s", name, w.Body.String())
		assert.Contains(t, w.Body.String(), "<Code>InvalidRequest</Code>", name)
		parts, err := env.objectManager.ListParts(t.Context(), upload.UploadID)
		require.NoError(t, err)
		assert.Empty(t, parts, "%s: no part is stored", name)
	}
}
