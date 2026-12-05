package s3compat

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An object is copied from the version asked for; a version that is not
// there is NoSuchVersion, as in AWS and as a part copy answers. A directive
// S3 does not know is refused, and so is copying an object onto itself
// without changing anything.
func TestCopyObject_CopiesTheVersionAskedFor(t *testing.T) {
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
	copyTo := func(destKey, source string, headers map[string]string) (int, string) {
		t.Helper()
		req, w := env.makeS3Request("PUT", "/dst/"+destKey, nil)
		req.Header.Set("x-amz-copy-source", source)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		env.router.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	content := func(key string) string {
		t.Helper()
		_, reader, err := env.objectManager.GetObject(ctx, env.tenantID+"/dst", key)
		require.NoError(t, err)
		defer reader.Close()
		got, err := io.ReadAll(reader)
		require.NoError(t, err)
		return string(got)
	}

	code, body := copyTo("old.txt", "/src/doc.txt?versionId="+url.QueryEscape(old.VersionID), nil)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "the old version", content("old.txt"))
	code, body = copyTo("missing.txt", "/src/doc.txt?versionId=nosuchversion", nil)
	assert.Equal(t, http.StatusNotFound, code, body)
	assert.Contains(t, body, "NoSuchVersion")

	for name, headers := range map[string]map[string]string{
		"an unknown metadata directive": {"x-amz-metadata-directive": "MERGE"},
		"an unknown tagging directive":  {"x-amz-tagging-directive": "MERGE"},
	} {
		code, body := copyTo("refused.txt", "/src/doc.txt", headers)
		assert.Equal(t, http.StatusBadRequest, code, "%s: %s", name, body)
		assert.Contains(t, body, "InvalidArgument", name)
	}
	code, body = copyTo("refused.txt", "/src/doc.txt", map[string]string{
		"x-amz-metadata-directive": "REPLACE", "x-amz-meta-big": strings.Repeat("x", 3000)})
	assert.Equal(t, http.StatusBadRequest, code, "metadata it replaces over 2 KB: %s", body)
	assert.Contains(t, body, "MetadataTooLarge")
	_, _, err = env.objectManager.GetObject(ctx, env.tenantID+"/dst", "refused.txt")
	assert.Error(t, err, "nothing refused was written")

	require.NoError(t, env.bucketManager.SetVersioning(ctx, env.tenantID, "dst", &bucket.VersioningConfig{Status: "Enabled"}))
	code, body = copyTo("old.txt", "/dst/old.txt", nil)
	assert.Equal(t, http.StatusBadRequest, code, "onto itself, changing nothing: %s", body)
	assert.Contains(t, body, "InvalidRequest")
	req, w := env.makeS3Request("GET", "/dst?versions&prefix=old.txt", nil)
	env.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 1, strings.Count(w.Body.String(), "<Version>"), "and nothing is copied: %s", w.Body.String())
}

// A copy names its version and the version it was copied from, and takes the
// canned ACL it is sent; a copy in a bucket without versioning names neither.
// One the caller may read but not write is refused and writes nothing.
func TestCopyObject_NamesItsVersionsAndTakesItsACL(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	ctx := context.Background()
	for _, name := range []string{"src", "dst", "plain"} {
		require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, name, env.userID))
	}
	for _, name := range []string{"src", "dst"} {
		require.NoError(t, env.bucketManager.SetVersioning(ctx, env.tenantID, name, &bucket.VersioningConfig{Status: "Enabled"}))
	}
	source, err := env.objectManager.PutObject(ctx, env.tenantID+"/src", "doc.txt", bytes.NewReader([]byte("versioned")), http.Header{})
	require.NoError(t, err)
	_, err = env.objectManager.PutObject(ctx, env.tenantID+"/plain", "doc.txt", bytes.NewReader([]byte("plain")), http.Header{})
	require.NoError(t, err)
	copyTo := func(dest, from string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req, w := env.makeS3Request("PUT", dest, nil)
		req.Header.Set("x-amz-copy-source", from)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		env.router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		return w
	}

	w := copyTo("/dst/copy.txt", "/src/doc.txt?versionId="+url.QueryEscape(source.VersionID), map[string]string{"x-amz-acl": "public-read"})
	copied, err := env.objectManager.GetObjectMetadata(ctx, env.tenantID+"/dst", "copy.txt")
	require.NoError(t, err)
	require.NotEmpty(t, copied.VersionID)
	assert.Equal(t, copied.VersionID, w.Header().Get("x-amz-version-id"))
	assert.Equal(t, source.VersionID, w.Header().Get("x-amz-copy-source-version-id"))
	assert.True(t, env.objectACLIsPublic(t, "dst", "copy.txt"), "the canned ACL sent")

	w = copyTo("/plain/copy.txt", "/plain/doc.txt", nil)
	assert.NotContains(t, w.Header(), "X-Amz-Version-Id")
	assert.NotContains(t, w.Header(), "X-Amz-Copy-Source-Version-Id")
	assert.False(t, env.objectACLIsPublic(t, "plain", "copy.txt"))

	req := httptest.NewRequest("PUT", "/dst/denied.txt", nil)
	req.Header.Set("x-amz-copy-source", "/dst/copy.txt")
	denied := httptest.NewRecorder()
	env.handler.CopyObject(denied, env.asUserWith(req, "dst", "denied.txt", "s3:GetObject"))
	assert.Equal(t, http.StatusForbidden, denied.Code, denied.Body.String())
	_, err = env.objectManager.GetObjectMetadata(ctx, env.tenantID+"/dst", "denied.txt")
	assert.Error(t, err, "a copy the caller may not write writes nothing")
}
