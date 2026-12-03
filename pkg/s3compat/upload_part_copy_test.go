package s3compat

import (
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"testing"

	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A part is copied from the version of an object asked for, or from its
// latest: the object completed holds what was copied. A source that is not
// there is NoSuchKey, a version that is not there NoSuchVersion; a copy
// source that is not bucket/key is refused, and so is an upload that is not
// there.
func TestUploadPartCopy_CopiesTheVersionAskedFor(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	ctx := context.Background()
	for _, name := range []string{"src", "dst"} {
		require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, name, env.userID))
	}
	require.NoError(t, env.bucketManager.SetVersioning(ctx, env.tenantID, "src", &bucket.VersioningConfig{Status: "Enabled"}))
	srcPath := env.tenantID + "/src"
	old, err := env.objectManager.PutObject(ctx, srcPath, "doc.txt", bytes.NewReader([]byte("the old version")), http.Header{})
	require.NoError(t, err)
	_, err = env.objectManager.PutObject(ctx, srcPath, "doc.txt", bytes.NewReader([]byte("the latest version")), http.Header{})
	require.NoError(t, err)

	start := func() string {
		t.Helper()
		code, body := s3Call(t, env, "POST", "/dst/copy.txt?uploads", "")
		require.Equal(t, http.StatusOK, code, body)
		var started InitiateMultipartUploadResult
		require.NoError(t, xml.Unmarshal([]byte(body), &started))
		return started.UploadId
	}
	copyPart := func(uploadID, source string) (int, string) {
		t.Helper()
		req, w := env.makeS3Request("PUT", "/dst/copy.txt?partNumber=1&uploadId="+uploadID, nil)
		req.Header.Set("x-amz-copy-source", source)
		env.router.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	completed := func(uploadID, etag string) string {
		t.Helper()
		code, body := s3Call(t, env, "POST", "/dst/copy.txt?uploadId="+uploadID,
			"<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"+etag+"</ETag></Part></CompleteMultipartUpload>")
		require.Equal(t, http.StatusOK, code, body)
		_, reader, err := env.objectManager.GetObject(ctx, env.tenantID+"/dst", "copy.txt")
		require.NoError(t, err)
		defer reader.Close()
		got, err := io.ReadAll(reader)
		require.NoError(t, err)
		return string(got)
	}
	etagOf := func(body string) string {
		var result struct {
			ETag string `xml:"ETag"`
		}
		require.NoError(t, xml.Unmarshal([]byte(body), &result))
		return result.ETag
	}

	upload := start()
	code, body := copyPart(upload, "/src/doc.txt?versionId="+url.QueryEscape(old.VersionID))
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "the old version", completed(upload, etagOf(body)), "the version asked for")

	upload = start()
	code, body = copyPart(upload, "/src/doc.txt")
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "the latest version", completed(upload, etagOf(body)), "the latest")

	upload = start()
	for name, refused := range map[string]struct {
		source string
		status int
		code   string
	}{
		"a source that is not there":  {"/src/nothing.txt", http.StatusNotFound, "NoSuchKey"},
		"a version that is not there": {"/src/doc.txt?versionId=nosuchversion", http.StatusNotFound, "NoSuchVersion"},
		"a source without a key":      {"/src", http.StatusBadRequest, "InvalidArgument"},
	} {
		code, body := copyPart(upload, refused.source)
		assert.Equal(t, refused.status, code, "%s: %s", name, body)
		assert.Contains(t, body, refused.code, name)
	}
	code, body = copyPart("not-an-upload", "/src/doc.txt")
	assert.Equal(t, http.StatusNotFound, code, body)
	assert.Contains(t, body, "NoSuchUpload")
}
