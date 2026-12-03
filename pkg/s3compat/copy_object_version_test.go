package s3compat

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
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
	code, body = copyTo("old.txt", "/dst/old.txt", nil)
	assert.Equal(t, http.StatusBadRequest, code, "onto itself, changing nothing: %s", body)
	assert.Contains(t, body, "InvalidRequest")
}
