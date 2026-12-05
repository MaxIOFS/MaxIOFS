package s3compat

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A part of one byte is read as that byte, and an object written in a single
// part tells it has one.
func TestS3APartOfOneByteAndASinglePartAreRead(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	require.NoError(t, env.bucketManager.CreateBucket(t.Context(), env.tenantID, "small", env.userID))
	w := env.uploadInParts(t, "/small/two", nil, bytes.Repeat([]byte("1"), 5<<20), []byte("x"))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := env.sendSigned("GET", "/small/two?partNumber=2", nil, nil)
	require.Equal(t, http.StatusPartialContent, got.Code, got.Body.String())
	assert.Equal(t, "x", got.Body.String())
	assert.Equal(t, "2", got.Header().Get("X-Amz-Mp-Parts-Count"))

	w = env.uploadInParts(t, "/small/one", nil, []byte("the only part"))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got = env.sendSigned("GET", "/small/one?partNumber=1", nil, nil)
	require.Equal(t, http.StatusPartialContent, got.Code, got.Body.String())
	assert.Equal(t, "the only part", got.Body.String())
	assert.Equal(t, "1", got.Header().Get("X-Amz-Mp-Parts-Count"))
}
