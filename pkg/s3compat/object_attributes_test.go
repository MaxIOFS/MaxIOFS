package s3compat

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An object's attributes are what is asked for: its ETag, size, storage class,
// the checksum it was written with, and the parts of one written in parts.
// An object that is not there is NoSuchKey.
func TestAnObjectsAttributesAreWhatIsAskedFor(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	require.NoError(t, env.bucketManager.CreateBucket(context.Background(), env.tenantID, "attrs", env.userID))
	attributes := func(key, asked string) (int, getObjectAttributesResponse) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/attrs/"+key+"?attributes", nil)
		req = mux.SetURLVars(req, map[string]string{"bucket": "attrs", "object": key})
		req = req.WithContext(context.WithValue(req.Context(), "user", &auth.User{ID: env.userID, TenantID: env.tenantID, Roles: []string{"admin"}}))
		req.Header.Set("x-amz-object-attributes", asked)
		w := httptest.NewRecorder()
		env.handler.GetObjectAttributes(w, req)
		var resp getObjectAttributesResponse
		if w.Code == http.StatusOK {
			require.NoError(t, xml.Unmarshal(w.Body.Bytes(), &resp))
		}
		return w.Code, resp
	}

	body := []byte("checked content")
	sum := sha256.Sum256(body)
	checksum := base64.StdEncoding.EncodeToString(sum[:])
	req, w := env.makeS3Request("PUT", "/attrs/one.txt", body)
	req.Header.Set("x-amz-checksum-sha256", checksum)
	env.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	for _, method := range []string{"GET", "HEAD"} {
		req, w := env.makeS3Request(method, "/attrs/one.txt", nil)
		req.Header.Set("x-amz-server-side-encryption", "AES256")
		env.router.ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code, "only a write takes the header: %s", method)
	}

	code, one := attributes("one.txt", "ETag,ObjectSize,StorageClass,Checksum,ObjectParts")
	require.Equal(t, http.StatusOK, code)
	assert.NotEmpty(t, one.ETag)
	require.NotNil(t, one.ObjectSize)
	assert.EqualValues(t, len(body), *one.ObjectSize)
	require.NotNil(t, one.Checksum)
	assert.Equal(t, checksum, one.Checksum.ChecksumSHA256)
	assert.Nil(t, one.ObjectParts, "written whole")
	_, sizeOnly := attributes("one.txt", "ObjectSize")
	assert.Empty(t, sizeOnly.ETag, "only what is asked for")
	assert.Nil(t, sizeOnly.Checksum)

	code, started := s3Call(t, env, "POST", "/attrs/parts.bin?uploads", "")
	require.Equal(t, http.StatusOK, code)
	var upload InitiateMultipartUploadResult
	require.NoError(t, xml.Unmarshal([]byte(started), &upload))
	var etags []string
	for part := 1; part <= 2; part++ {
		req, w := env.makeS3Request("PUT", fmt.Sprintf("/attrs/parts.bin?partNumber=%d&uploadId=%s", part, upload.UploadId),
			make([]byte, 5<<20))
		env.router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		etags = append(etags, w.Header().Get("ETag"))
	}
	complete := "<CompleteMultipartUpload>"
	for i, etag := range etags {
		complete += fmt.Sprintf("<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", i+1, etag)
	}
	code, out := s3Call(t, env, "POST", "/attrs/parts.bin?uploadId="+upload.UploadId, complete+"</CompleteMultipartUpload>")
	require.Equal(t, http.StatusOK, code, out)
	_, parts := attributes("parts.bin", "ObjectParts")
	require.NotNil(t, parts.ObjectParts, "written in parts")
	assert.Equal(t, 2, parts.ObjectParts.PartsCount)

	code, _ = attributes("nowhere.txt", "ETag")
	assert.Equal(t, http.StatusNotFound, code)
}
