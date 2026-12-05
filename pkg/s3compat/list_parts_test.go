package s3compat

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An upload's parts are listed a page at a time: max-parts at most, never
// more than 1000, from after part-number-marker. A marker or a page size that
// is not a number, or is out of range, is refused; an upload that is not
// there is NoSuchUpload.
func TestAnUploadsPartsAreListedAPageAtATime(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	require.NoError(t, env.bucketManager.CreateBucket(context.Background(), env.tenantID, "parts", env.userID))
	code, body := s3Call(t, env, "POST", "/parts/big.bin?uploads", "")
	require.Equal(t, http.StatusOK, code, body)
	var started InitiateMultipartUploadResult
	require.NoError(t, xml.Unmarshal([]byte(body), &started))
	for part := 1; part <= 3; part++ {
		code, body = s3Call(t, env, "PUT", fmt.Sprintf("/parts/big.bin?partNumber=%d&uploadId=%s", part, started.UploadId), "data")
		require.Equal(t, http.StatusOK, code, body)
	}
	list := func(query string) (int, ListPartsResult) {
		t.Helper()
		code, body := s3Call(t, env, "GET", "/parts/big.bin?uploadId="+started.UploadId+query, "")
		var result ListPartsResult
		if code == http.StatusOK {
			require.NoError(t, xml.Unmarshal([]byte(body), &result))
		}
		return code, result
	}

	code, page := list("&max-parts=2")
	require.Equal(t, http.StatusOK, code)
	assert.Len(t, page.Parts, 2)
	assert.True(t, page.IsTruncated)
	assert.Equal(t, 2, page.NextPartNumberMarker)
	code, page = list("&part-number-marker=2")
	require.Equal(t, http.StatusOK, code)
	require.Len(t, page.Parts, 1)
	assert.Equal(t, 3, page.Parts[0].PartNumber)
	assert.False(t, page.IsTruncated)
	_, page = list("&max-parts=5000")
	assert.Equal(t, 1000, page.MaxParts, "never more than 1000")

	for _, refused := range []string{"&max-parts=0", "&max-parts=-1", "&max-parts=many", "&part-number-marker=-1", "&part-number-marker=x"} {
		code, _ := list(refused)
		assert.Equal(t, http.StatusBadRequest, code, refused)
	}
	code, body = s3Call(t, env, "GET", "/parts/big.bin?uploadId=", "")
	assert.Equal(t, http.StatusBadRequest, code, "no upload")
	code, body = s3Call(t, env, "GET", "/parts/big.bin?uploadId=not-an-upload", "")
	assert.Equal(t, http.StatusNotFound, code, body)
	assert.Contains(t, body, "NoSuchUpload")
}

// An upload's parts are listed in the storage class the upload was created
// in, STANDARD when it named none.
func TestAnUploadsPartsAreListedInItsStorageClass(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "classes", env.userID))
	for class, want := range map[string]string{"": "STANDARD", "STANDARD_IA": "STANDARD_IA"} {
		headers := http.Header{}
		if class != "" {
			headers.Set("x-amz-storage-class", class)
		}
		upload, err := env.objectManager.CreateMultipartUpload(ctx, env.tenantID+"/classes", want+".bin", headers)
		require.NoError(t, err)
		code, body := s3Call(t, env, "GET", "/classes/"+want+".bin?uploadId="+upload.UploadID, "")
		require.Equal(t, http.StatusOK, code, body)
		var result ListPartsResult
		require.NoError(t, xml.Unmarshal([]byte(body), &result))
		assert.Equal(t, want, result.StorageClass)
	}
}
