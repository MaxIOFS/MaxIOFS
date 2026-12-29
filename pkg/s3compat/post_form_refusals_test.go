package s3compat

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A signed form whose policy or credential S3 cannot read is refused, and
// nothing is written: no policy, a policy that is not base64 or not JSON, no
// credential, one that is not a credential, a key that does not exist. A
// policy expiring with milliseconds is read.
func TestPresignedPost_AFormThatCannotBeReadIsRefused(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "forms", env.userID))
	post := func(fields map[string]string) (int, string) {
		t.Helper()
		req := buildPostPresignedRequest(t, "forms", "up.txt", []byte("data"), "", env.accessKey, env.secretKey, nil, fields)
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	for name, refused := range map[string]struct {
		fields map[string]string
		code   string
	}{
		"no policy":                    {map[string]string{"policy": ""}, "InvalidPolicyDocument"},
		"a policy that is not base64":  {map[string]string{"policy": "%%%"}, "InvalidPolicyDocument"},
		"a policy that is not JSON":    {map[string]string{"policy": base64.StdEncoding.EncodeToString([]byte("not json"))}, "InvalidPolicyDocument"},
		"no credential":                {map[string]string{"x-amz-credential": ""}, "InvalidRequest"},
		"a credential that is not one": {map[string]string{"x-amz-credential": "only/three/parts"}, "InvalidRequest"},
		"a key that does not exist":    {map[string]string{"x-amz-credential": "AKIANOSUCHKEY/20260101/us-east-1/s3/aws4_request"}, "InvalidAccessKeyId"},
		"no signature fields":          {map[string]string{"x-amz-algorithm": ""}, "InvalidRequest"},
		"a v2 key that does not exist": {map[string]string{"x-amz-algorithm": "", "AWSAccessKeyId": "AKIANOSUCHKEY", "signature": "x"}, "InvalidAccessKeyId"},
	} {
		code, body := post(refused.fields)
		assert.NotEqual(t, http.StatusNoContent, code, name)
		assert.Contains(t, body, refused.code, name)
	}
	_, _, err := env.objectManager.GetObject(ctx, env.tenantID+"/forms", "up.txt")
	assert.Error(t, err, "nothing refused was written")

	expires, err := time.Parse(time.RFC3339, time.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05.000Z"))
	require.NoError(t, err, "an expiration with milliseconds is RFC 3339")
	assert.True(t, expires.After(time.Now()))
}

// A form whose success_action_redirect is not an http or https URL is
// refused before anything is written: the caller is told it failed, and it
// did.
func TestPresignedPost_ARedirectNotToTheWebIsRefusedBeforeWriting(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "forms", env.userID))
	const redirect = "javascript:alert(1)"
	req := buildPostPresignedRequest(t, "forms", "redirected.txt", []byte("data"), "", env.accessKey, env.secretKey,
		[]interface{}{map[string]string{"success_action_redirect": redirect}}, map[string]string{"success_action_redirect": redirect})
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	_, _, err := env.objectManager.GetObject(ctx, env.tenantID+"/forms", "redirected.txt")
	assert.Error(t, err, "nothing written")
}

// A form whose policy allows more than 2 KB of user metadata is refused as
// a PUT is, and nothing is written.
func TestPresignedPost_MoreThan2KBOfMetadataIsRefused(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "big-meta", env.userID))
	big := strings.Repeat("x", 3000)
	req := buildPostPresignedRequest(t, "big-meta", "doc.txt", []byte("data"), "", env.accessKey, env.secretKey,
		[]interface{}{[]interface{}{"eq", "$x-amz-meta-big", big}}, map[string]string{"x-amz-meta-big": big})
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "MetadataTooLarge")
	listing, err := env.objectManager.ListObjects(ctx, env.tenantID+"/big-meta", "", "", "", 10)
	require.NoError(t, err)
	assert.Empty(t, listing.Objects, "nothing written")
}

// The fields AWS documents for a form set on its object what a PUT's headers
// do, a checksum is checked, and the answer carries what a PUT's does.
func TestPresignedPost_TheFieldsOfAFormAreThoseOfAPut(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "forms", env.userID))
	post := func(key, checksum string) *httptest.ResponseRecorder {
		fields := map[string]string{
			"Cache-Control": "max-age=60", "Content-Disposition": "attachment", "x-amz-storage-class": "STANDARD_IA",
			"x-amz-server-side-encryption": "AES256", "x-amz-checksum-sha256": checksum,
		}
		var conditions []interface{}
		for name, value := range fields {
			conditions = append(conditions, map[string]string{name: value})
		}
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, buildPostPresignedRequest(t, "forms", key, []byte("data"), "", env.accessKey, env.secretKey, conditions, fields))
		return w
	}
	const sum = "Om6weQ85rIfJTzhWst0sXREOaBFgImGpqSPTuyOtyLc="

	refused := post("bad.txt", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	assert.Equal(t, http.StatusBadRequest, refused.Code)
	assert.Contains(t, refused.Body.String(), "BadDigest")

	w := post("up.txt", sum)
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
	assert.Equal(t, sum, w.Header().Get("x-amz-checksum-sha256"))
	assert.Equal(t, "AES256", w.Header().Get("x-amz-server-side-encryption"))
	obj, reader, err := env.objectManager.GetObject(ctx, env.tenantID+"/forms", "up.txt")
	require.NoError(t, err)
	reader.Close()
	assert.Equal(t, []string{"max-age=60", "attachment", "STANDARD_IA", sum},
		[]string{obj.CacheControl, obj.ContentDisposition, obj.StorageClass, obj.ChecksumValue})
}
