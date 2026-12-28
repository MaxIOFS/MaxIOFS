package s3compat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tags sent with a write need s3:PutObjectTagging besides s3:PutObject, as in
// AWS S3; a write that sends none does not.
func TestTagsSentWithAWriteNeedTheirOwnPermission(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	ctx := context.Background()
	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/tags", nil, nil).Code)
	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/tags/source", []byte("data"), nil).Code)
	send := func(handler http.HandlerFunc, method, key string, headers map[string]string, actions ...string) int {
		req := httptest.NewRequest(method, "/tags/"+key, strings.NewReader("data"))
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		handler(w, env.asUserWith(req, "tags", key, append(actions, "s3:PutObject", "s3:GetObject")...))
		return w.Code
	}
	tagged := map[string]string{"x-amz-tagging": "team=red"}
	replacing := map[string]string{"x-amz-copy-source": "/tags/source", "x-amz-tagging-directive": "REPLACE", "x-amz-tagging": "team=red"}
	for name, c := range map[string]struct {
		handler http.HandlerFunc
		method  string
		tagged  map[string]string
		plain   map[string]string
	}{
		"put":       {env.handler.PutObject, "PUT", tagged, nil},
		"multipart": {env.handler.CreateMultipartUpload, "POST", tagged, nil},
		"copy":      {env.handler.CopyObject, "PUT", replacing, map[string]string{"x-amz-copy-source": "/tags/source"}},
	} {
		assert.Equal(t, http.StatusForbidden, send(c.handler, c.method, name+"-refused", c.tagged), name)
		_, err := env.objectManager.GetObjectMetadata(ctx, env.tenantID+"/tags", name+"-refused")
		assert.Error(t, err, "%s: a refused write stores nothing", name)
		assert.Equal(t, http.StatusOK, send(c.handler, c.method, name, c.tagged, "s3:PutObjectTagging"), name)
		assert.Equal(t, http.StatusOK, send(c.handler, c.method, name+"-plain", c.plain), "%s without tags", name)
	}

	// Without credentials, the bucket policy must allow it too.
	require.Equal(t, http.StatusNoContent, env.sendSigned("DELETE", "/tags?publicAccessBlock", nil, nil).Code)
	anonymous := func(actions string) int {
		policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":[` + actions + `],"Resource":"arn:aws:s3:::tags/*"}]}`
		require.Equal(t, http.StatusNoContent, env.sendSigned("PUT", "/tags?policy", []byte(policy), nil).Code)
		req := httptest.NewRequest("PUT", "/tags/anonymous", strings.NewReader("data"))
		req.Header.Set("x-amz-tagging", "team=red")
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, req)
		return w.Code
	}
	assert.Equal(t, http.StatusForbidden, anonymous(`"s3:PutObject"`))
	assert.Equal(t, http.StatusOK, anonymous(`"s3:PutObject","s3:PutObjectTagging"`))
}
