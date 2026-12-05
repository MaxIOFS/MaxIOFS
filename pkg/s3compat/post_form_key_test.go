package s3compat

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A signed form without a key field is refused, as in AWS, and nothing is
// written: there is no key to write the file at.
func TestPresignedPost_AFormWithoutAKeyIsRefused(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "forms", env.userID))

	now := time.Now().UTC()
	credential := fmt.Sprintf("%s/%s/us-east-1/s3/aws4_request", env.accessKey, now.Format("20060102"))
	fields := map[string]string{
		"x-amz-algorithm":  "AWS4-HMAC-SHA256",
		"x-amz-credential": credential,
		"x-amz-date":       now.Format("20060102T150405Z"),
	}
	conditions := []interface{}{map[string]string{"bucket": "forms"}}
	for k, v := range fields {
		conditions = append(conditions, map[string]string{k: v})
	}
	policy, err := json.Marshal(map[string]interface{}{"expiration": now.Add(15 * time.Minute).Format(time.RFC3339), "conditions": conditions})
	require.NoError(t, err)
	fields["policy"] = base64.StdEncoding.EncodeToString(policy)
	key := hmacSHA256Test([]byte("AWS4"+env.secretKey), []byte(now.Format("20060102")))
	for _, part := range []string{"us-east-1", "s3", "aws4_request"} {
		key = hmacSHA256Test(key, []byte(part))
	}
	fields["x-amz-signature"] = fmt.Sprintf("%x", hmacSHA256Test(key, []byte(fields["policy"])))

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range fields {
		require.NoError(t, mw.WriteField(k, v))
	}
	fw, err := mw.CreateFormFile("file", "named.txt")
	require.NoError(t, err)
	_, err = fw.Write([]byte("data"))
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	req := httptest.NewRequest(http.MethodPost, "/forms", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "InvalidArgument")
	listing, err := env.objectManager.ListObjects(ctx, env.tenantID+"/forms", "", "", "", 10)
	require.NoError(t, err)
	assert.Empty(t, listing.Objects, "nothing written")
}
