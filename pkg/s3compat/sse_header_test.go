package s3compat

import (
	"context"
	"encoding/xml"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every answer about a write says the server encrypts it, as AWS's do.
func TestEveryWriteAnswersItsEncryption(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	require.NoError(t, env.bucketManager.CreateBucket(context.Background(), env.tenantID, "enc", env.userID))
	send := func(method, path, body, copySource string) (http.Header, string) {
		t.Helper()
		req, w := env.makeS3Request(method, path, []byte(body))
		if copySource != "" {
			req.Header.Set("x-amz-copy-source", copySource)
		}
		env.router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "AES256", w.Header().Get("x-amz-server-side-encryption"), "%s %s", method, path)
		return w.Header(), w.Body.String()
	}
	send("PUT", "/enc/src", "data", "")
	send("PUT", "/enc/copy", "", "enc/src")

	for _, source := range []string{"", "enc/src"} {
		_, body := send("POST", "/enc/multi?uploads", "", "")
		var started InitiateMultipartUploadResult
		require.NoError(t, xml.Unmarshal([]byte(body), &started))
		header, body := send("PUT", "/enc/multi?partNumber=1&uploadId="+started.UploadId, "data", source)
		etag := header.Get("ETag")
		if source != "" {
			var part struct{ ETag string }
			require.NoError(t, xml.Unmarshal([]byte(body), &part))
			etag = part.ETag
		}
		send("POST", "/enc/multi?uploadId="+started.UploadId,
			"<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"+etag+"</ETag></Part></CompleteMultipartUpload>", "")
	}
}
