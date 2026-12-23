package s3compat

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupPresignedPostEnv builds a test env with the HandlePresignedPost route registered.
func setupPresignedPostEnv(t *testing.T) *s3TestEnv {
	env := setupCompleteS3Environment(t)
	// The base test router doesn't include the POST presigned route — add it here.
	// It must come AFTER the ?delete route already registered.
	env.router.HandleFunc("/{bucket}", env.handler.HandlePresignedPost).Methods("POST")
	return env
}

// buildPostPresignedRequest constructs a multipart/form-data request for POST presigned upload.
// It generates and signs the policy using V4 signing.
func buildPostPresignedRequest(
	t *testing.T,
	bucketName string,
	objectKey string,
	fileContent []byte,
	contentType string,
	accessKey string,
	secretKey string,
	conditions []interface{},
	extraFields map[string]string,
) *http.Request {
	t.Helper()

	now := time.Now().UTC()
	dateStamp := now.Format("20060102")
	dateTime := now.Format("20060102T150405Z")
	region := "us-east-1"
	service := "s3"
	credential := fmt.Sprintf("%s/%s/%s/%s/aws4_request", accessKey, dateStamp, region, service)
	expiration := now.Add(15 * time.Minute).UTC().Format(time.RFC3339)

	// Build policy conditions — always include bucket and key
	allConditions := []interface{}{
		map[string]string{"bucket": bucketName},
		map[string]string{"key": objectKey},
		map[string]string{"x-amz-algorithm": "AWS4-HMAC-SHA256"},
		map[string]string{"x-amz-credential": credential},
		map[string]string{"x-amz-date": dateTime},
	}
	if contentType != "" {
		allConditions = append(allConditions, map[string]string{"content-type": contentType})
	}
	allConditions = append(allConditions, conditions...)

	policyDoc := map[string]interface{}{
		"expiration": expiration,
		"conditions": allConditions,
	}
	policyJSON, err := json.Marshal(policyDoc)
	require.NoError(t, err)
	policyB64 := base64.StdEncoding.EncodeToString(policyJSON)

	// Sign: calculateSignatureV4(policyB64, secretKey, dateStamp, region, service)
	kDate := hmacSHA256Test([]byte("AWS4"+secretKey), []byte(dateStamp))
	kRegion := hmacSHA256Test(kDate, []byte(region))
	kService := hmacSHA256Test(kRegion, []byte(service))
	kSigning := hmacSHA256Test(kService, []byte("aws4_request"))
	// The handler calls hmacSHA256(kSigning, []byte(policyB64)) and hex-encodes it
	sig := hmacSHA256Test(kSigning, []byte(policyB64))
	hexSig := fmt.Sprintf("%x", sig)

	// Build multipart body
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	fields := map[string]string{
		"key":              objectKey,
		"x-amz-algorithm":  "AWS4-HMAC-SHA256",
		"x-amz-credential": credential,
		"x-amz-date":       dateTime,
		"policy":           policyB64,
		"x-amz-signature":  hexSig,
	}
	if contentType != "" {
		fields["Content-Type"] = contentType
	}
	for k, v := range extraFields {
		fields[k] = v
	}

	for k, v := range fields {
		require.NoError(t, mw.WriteField(k, v))
	}

	// Write file field
	fw, err := mw.CreateFormFile("file", objectKey)
	require.NoError(t, err)
	_, err = io.Copy(fw, bytes.NewReader(fileContent))
	require.NoError(t, err)

	require.NoError(t, mw.Close())

	req := httptest.NewRequest("POST", "/"+bucketName, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

// TestPresignedPost_BasicUpload_204 tests a POST presigned upload that returns 204 (default).
func TestPresignedPost_BasicUpload_204(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()

	ctx := context.Background()
	bucketName := "post-presigned-bucket"
	objectKey := "uploaded.txt"
	content := []byte("hello from POST presigned upload")

	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, bucketName, env.userID))

	req := buildPostPresignedRequest(t, bucketName, objectKey, content, "text/plain", env.accessKey, env.secretKey, nil, nil)
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNoContent, w.Code, "Default status should be 204")

	// Verify object was stored
	bucketPath := env.tenantID + "/" + bucketName
	obj, _, err := env.objectManager.GetObject(ctx, bucketPath, objectKey)
	require.NoError(t, err, "Object should exist after POST presigned upload")
	assert.Equal(t, int64(len(content)), obj.Size)
}

// TestPresignedPost_StatusCode_200 tests success_action_status=200.
func TestPresignedPost_StatusCode_200(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()

	ctx := context.Background()
	bucketName := "post-presigned-200"
	objectKey := "result200.txt"
	content := []byte("status 200 test")

	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, bucketName, env.userID))

	req := buildPostPresignedRequest(t, bucketName, objectKey, content, "", env.accessKey, env.secretKey,
		[]interface{}{map[string]string{"success_action_status": "200"}}, map[string]string{"success_action_status": "200"})
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code, "success_action_status=200 should return 200")
}

// TestPresignedPost_StatusCode_201 tests success_action_status=201 returns XML body.
func TestPresignedPost_StatusCode_201(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()

	ctx := context.Background()
	bucketName := "post-presigned-201"
	objectKey := "result201.txt"
	content := []byte("status 201 test")

	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, bucketName, env.userID))

	req := buildPostPresignedRequest(t, bucketName, objectKey, content, "", env.accessKey, env.secretKey,
		[]interface{}{map[string]string{"success_action_status": "201"}}, map[string]string{"success_action_status": "201"})
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusCreated, w.Code, "success_action_status=201 should return 201")
	// 201 should return XML body with Location, Bucket, Key, ETag
	body := w.Body.String()
	assert.Contains(t, body, "<PostResponse>", "the root AWS names")
	assert.Contains(t, body, "<Bucket>"+bucketName+"</Bucket>", "201 response should contain bucket in XML")
	assert.Contains(t, body, "<Key>"+objectKey+"</Key>", "201 response should contain key in XML")
}

// TestPresignedPost_PolicyExpired rejects an expired policy.
func TestPresignedPost_PolicyExpired(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()

	ctx := context.Background()
	bucketName := "post-presigned-expired"
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, bucketName, env.userID))

	now := time.Now().UTC()
	dateStamp := now.Format("20060102")
	dateTime := now.Format("20060102T150405Z")
	credential := fmt.Sprintf("%s/%s/us-east-1/s3/aws4_request", env.accessKey, dateStamp)

	policyDoc := map[string]interface{}{
		"expiration": now.Add(-1 * time.Hour).UTC().Format(time.RFC3339), // already expired
		"conditions": []interface{}{
			map[string]string{"bucket": bucketName},
			map[string]string{"key": "test.txt"},
			map[string]string{"x-amz-algorithm": "AWS4-HMAC-SHA256"},
			map[string]string{"x-amz-credential": credential},
			map[string]string{"x-amz-date": dateTime},
		},
	}
	policyJSON, _ := json.Marshal(policyDoc)
	policyB64 := base64.StdEncoding.EncodeToString(policyJSON)

	kDate := hmacSHA256Test([]byte("AWS4"+env.secretKey), []byte(dateStamp))
	kRegion := hmacSHA256Test(kDate, []byte("us-east-1"))
	kService := hmacSHA256Test(kRegion, []byte("s3"))
	kSigning := hmacSHA256Test(kService, []byte("aws4_request"))
	sig := hmacSHA256Test(kSigning, []byte(policyB64))

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range map[string]string{
		"key": "test.txt", "x-amz-algorithm": "AWS4-HMAC-SHA256",
		"x-amz-credential": credential, "x-amz-date": dateTime,
		"policy": policyB64, "x-amz-signature": fmt.Sprintf("%x", sig),
	} {
		mw.WriteField(k, v) //nolint:errcheck
	}
	fw, _ := mw.CreateFormFile("file", "test.txt")
	fw.Write([]byte("data")) //nolint:errcheck
	mw.Close()

	req := httptest.NewRequest("POST", "/"+bucketName, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusForbidden, w.Code, "Expired policy should return 403")
	assert.Contains(t, w.Body.String(), "expired", strings.ToLower(w.Body.String()))
}

// TestPresignedPost_WrongSignature rejects an invalid signature.
func TestPresignedPost_WrongSignature(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()

	ctx := context.Background()
	bucketName := "post-presigned-badsig"
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, bucketName, env.userID))

	now := time.Now().UTC()
	dateStamp := now.Format("20060102")
	dateTime := now.Format("20060102T150405Z")
	credential := fmt.Sprintf("%s/%s/us-east-1/s3/aws4_request", env.accessKey, dateStamp)

	policyDoc := map[string]interface{}{
		"expiration": now.Add(15 * time.Minute).UTC().Format(time.RFC3339),
		"conditions": []interface{}{
			map[string]string{"bucket": bucketName},
			map[string]string{"key": "test.txt"},
			map[string]string{"x-amz-algorithm": "AWS4-HMAC-SHA256"},
			map[string]string{"x-amz-credential": credential},
			map[string]string{"x-amz-date": dateTime},
		},
	}
	policyJSON, _ := json.Marshal(policyDoc)
	policyB64 := base64.StdEncoding.EncodeToString(policyJSON)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range map[string]string{
		"key": "test.txt", "x-amz-algorithm": "AWS4-HMAC-SHA256",
		"x-amz-credential": credential, "x-amz-date": dateTime,
		"policy": policyB64, "x-amz-signature": "badc0ffebadc0ffebadc0ffebadc0ffebadc0ffe",
	} {
		mw.WriteField(k, v) //nolint:errcheck
	}
	fw, _ := mw.CreateFormFile("file", "test.txt")
	fw.Write([]byte("data")) //nolint:errcheck
	mw.Close()

	req := httptest.NewRequest("POST", "/"+bucketName, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)

	// AWS returns 403 for POST policy signature mismatch, our handler uses 401 (SignatureDoesNotMatch)
	assert.True(t, w.Code == http.StatusForbidden || w.Code == http.StatusUnauthorized,
		"Bad signature should return 4xx (got %d)", w.Code)
}

// TestPresignedPost_ContentLengthRange_TooSmall tests content-length-range lower bound enforcement.
func TestPresignedPost_ContentLengthRange_TooSmall(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()

	ctx := context.Background()
	bucketName := "post-presigned-minsize"
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, bucketName, env.userID))

	// Policy requires at least 100 bytes but we upload 5 bytes
	conditions := []interface{}{
		[]interface{}{"content-length-range", 100, 1000},
	}
	content := []byte("small") // only 5 bytes

	req := buildPostPresignedRequest(t, bucketName, "small.txt", content, "", env.accessKey, env.secretKey, conditions, nil)
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code, "File too small for content-length-range should return 400")
}

// TestPresignedPost_StartsWithCondition_Valid tests that starts-with condition passes.
func TestPresignedPost_StartsWithCondition_Valid(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()

	ctx := context.Background()
	bucketName := "post-presigned-startswith"
	objectKey := "images/photo.jpg"
	content := []byte("fake image data for test")

	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, bucketName, env.userID))

	// starts-with condition: key must start with "images/"
	conditions := []interface{}{
		[]interface{}{"starts-with", "$key", "images/"},
	}

	req := buildPostPresignedRequest(t, bucketName, objectKey, content, "", env.accessKey, env.secretKey, conditions, nil)
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNoContent, w.Code, "starts-with condition satisfied should return 204")
}

// ${filename} in the key is the name of the file sent, as in AWS; the policy is
// held to the key it makes.
func TestPresignedPost_KeyFromTheFileName(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "post-filename", env.userID))

	req := buildPostPresignedRequest(t, "post-filename", "uploads/photo.jpg", []byte("jpeg"), "", env.accessKey, env.secretKey,
		nil, map[string]string{"key": "uploads/${filename}"})
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())

	obj, err := env.objectManager.GetObjectMetadata(ctx, env.tenantID+"/post-filename", "uploads/photo.jpg")
	require.NoError(t, err)
	assert.Equal(t, int64(4), obj.Size)
}

// TestPresignedPost_Redirect tests success_action_redirect redirects with correct params.
func TestPresignedPost_Redirect(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()

	ctx := context.Background()
	bucketName := "post-presigned-redirect"
	objectKey := "redir.txt"
	content := []byte("redirect test data")

	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, bucketName, env.userID))

	req := buildPostPresignedRequest(t, bucketName, objectKey, content, "", env.accessKey, env.secretKey,
		[]interface{}{map[string]string{"success_action_redirect": "https://example.com/done"}}, map[string]string{"success_action_redirect": "https://example.com/done"})
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusSeeOther, w.Code, "Should redirect with 303")
	loc := w.Header().Get("Location")
	assert.Contains(t, loc, "https://example.com/done", "Redirect should contain original URL")
	assert.Contains(t, loc, "bucket="+bucketName, "Redirect should contain bucket")
	assert.Contains(t, loc, "key="+objectKey, "Redirect should contain key")
	assert.Contains(t, loc, fmt.Sprintf("etag=%%22%x%%22", md5.Sum(content)), "the ETag between quotes, as AWS")
}

// TestPresignedPost_CustomerKey: SSE-C fields of a form are taken as the
// headers of a PUT: refused where the bucket blocks SSE-C and over HTTP; the
// object stored is read only with the key.
func TestPresignedPost_CustomerKey(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "blocked", env.userID))
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "allowed", env.userID))
	require.NoError(t, env.bucketManager.SetEncryption(ctx, env.tenantID, "allowed",
		&bucket.EncryptionConfig{Type: "AES256", CustomerKeysAllowed: true}))

	content := []byte("form upload under the customer's key")
	fields := customerKeyHeaders("", keyA)
	var conditions []interface{}
	for name, value := range fields {
		conditions = append(conditions, map[string]string{name: value})
	}
	post := func(bucketName string, secure bool) int {
		req := buildPostPresignedRequest(t, bucketName, "doc.txt", content, "text/plain", env.accessKey, env.secretKey, conditions, fields)
		if secure {
			req = req.WithContext(bucket.WithRequestFacts(req.Context(), bucket.RequestFacts{SecureTransport: true}))
		}
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, req)
		return w.Code
	}

	assert.Equal(t, http.StatusForbidden, post("blocked", true))
	assert.Equal(t, http.StatusBadRequest, post("allowed", false))
	require.Equal(t, http.StatusNoContent, post("allowed", true))

	path := env.tenantID + "/allowed"
	_, _, err := env.objectManager.GetObject(ctx, path, "doc.txt")
	assert.ErrorIs(t, err, object.ErrCustomerKeyRequired)
	_, body, err := env.objectManager.GetObject(object.WithReadKey(ctx, keyA), path, "doc.txt")
	require.NoError(t, err)
	data, err := io.ReadAll(body)
	body.Close()
	require.NoError(t, err)
	assert.Equal(t, content, data)
}

// The holder of a form uploads what its signer's policy says and no more: a
// condition S3 defines is enforced, and a field the policy does not name is refused.
func TestPresignedPost_TheFormIsHeldToItsPolicy(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	bucketName := "post-presigned-policy"
	require.NoError(t, env.bucketManager.CreateBucket(context.Background(), env.tenantID, bucketName, env.userID))

	post := func(conditions []interface{}, fields map[string]string) *httptest.ResponseRecorder {
		req := buildPostPresignedRequest(t, bucketName, "doc.txt", []byte("data"), "", env.accessKey, env.secretKey, conditions, fields)
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, req)
		return w
	}
	eq := func(field, value string) []interface{} { return []interface{}{[]interface{}{"eq", field, value}} }

	assert.Equal(t, http.StatusNoContent, post(eq("$x-amz-meta-owner", "ana"), map[string]string{"x-amz-meta-owner": "ana"}).Code, "an eq condition that is met")
	assert.Equal(t, http.StatusForbidden, post(eq("$x-amz-meta-owner", "ana"), map[string]string{"x-amz-meta-owner": "eva"}).Code, "an eq condition that is not met")
	assert.Equal(t, http.StatusForbidden, post(eq("$key", "other.txt"), nil).Code, "an eq condition on the key")
	assert.Equal(t, http.StatusForbidden, post([]interface{}{map[string]string{"x-amz-meta-owner": "ana"}}, map[string]string{"x-amz-meta-owner": "eva"}).Code, "an exact condition on a field")
	assert.Equal(t, http.StatusForbidden, post(nil, map[string]string{"x-amz-meta-owner": "eva"}).Code, "a field the policy does not name")
	assert.Equal(t, http.StatusForbidden, post(nil, map[string]string{"success_action_redirect": "https://example.com/"}).Code, "a redirect the policy does not name")
	assert.Equal(t, http.StatusNoContent, post(nil, map[string]string{"x-ignore-note": "anything"}).Code, "an x-ignore- field")
	for name, condition := range map[string]interface{}{
		"another bucket":             map[string]string{"bucket": "another"},
		"a field that was not sent":  map[string]string{"x-amz-meta-owner": "ana"},
		"eq with how the key begins": []interface{}{"eq", "$key", "doc"},
	} {
		assert.Equal(t, http.StatusForbidden, post([]interface{}{condition}, nil).Code, name)
	}
	// A condition S3 does not define is a malformed policy.
	for name, condition := range map[string]interface{}{
		"a condition S3 does not define": []interface{}{"matches", "$key", "doc"},
		"a value that is not text":       []interface{}{"starts-with", "$key", 3},
		"a field without its dollar":     []interface{}{"eq", "key", "doc.txt"},
		"an operator without its value":  []interface{}{"eq", "$key"},
		"an operand too many":            []interface{}{"eq", "$key", "doc.txt", "doc.txt"},
		"a condition that is text":       "doc.txt",
	} {
		w := post([]interface{}{condition}, nil)
		assert.Equal(t, http.StatusBadRequest, w.Code, name)
		assert.Contains(t, w.Body.String(), "InvalidPolicyDocument", name)
	}
}

// withFieldsAfterTheFile writes again the form of req with fields after its
// file, as an HTML form with a submit button sends it.
func withFieldsAfterTheFile(t *testing.T, req *http.Request, after map[string]string) *http.Request {
	t.Helper()
	parts, err := req.MultipartReader()
	require.NoError(t, err)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for {
		part, err := parts.NextPart()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		w, err := mw.CreatePart(part.Header)
		require.NoError(t, err)
		_, err = io.Copy(w, part)
		require.NoError(t, err)
	}
	for k, v := range after {
		require.NoError(t, mw.WriteField(k, v))
	}
	require.NoError(t, mw.Close())
	again := httptest.NewRequest(http.MethodPost, req.URL.Path, &buf)
	again.Header.Set("Content-Type", mw.FormDataContentType())
	return again
}

// S3 reads a form up to its file: what follows, as the submit button of the
// HTML form AWS documents, is neither held to the policy nor taken.
func TestPresignedPost_FieldsAfterTheFileAreNotRead(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	ctx := context.Background()
	bucketName := "post-presigned-after"
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, bucketName, env.userID))

	req := buildPostPresignedRequest(t, bucketName, "form.txt", []byte("from a form"), "", env.accessKey, env.secretKey, nil, nil)
	req = withFieldsAfterTheFile(t, req, map[string]string{"submit": "Upload to Amazon S3", "x-amz-meta-owner": "eva"})
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())

	obj, _, err := env.objectManager.GetObject(ctx, env.tenantID+"/"+bucketName, "form.txt")
	require.NoError(t, err)
	assert.Equal(t, int64(len("from a form")), obj.Size)
	assert.NotContains(t, obj.Metadata, "x-amz-meta-owner", "a field after the file is not taken")
	assert.NotContains(t, obj.Metadata, "owner", "a field after the file is not taken")
}

// anonymousForm is a form upload of file without a policy or credentials.
func anonymousForm(t *testing.T, bucketName string, fields map[string]string, file string) *http.Request {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for name, value := range fields {
		require.NoError(t, mw.WriteField(name, value))
	}
	fw, err := mw.CreateFormFile("file", "upload.txt")
	require.NoError(t, err)
	_, err = fw.Write([]byte(file))
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	req := httptest.NewRequest("POST", "/"+bucketName, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

// TestAnAnonymousFormUploadIsDecidedAsAnAnonymousPut: a form without a policy
// or credentials is taken where a PUT without credentials is, as in AWS: by
// the bucket policy or an ACL granting WRITE to everyone, Block Public Access
// holding.
func TestAnAnonymousFormUploadIsDecidedAsAnAnonymousPut(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	ctx := context.Background()
	post := func(bucketName string, fields map[string]string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, anonymousForm(t, bucketName, fields, "anonymous data"))
		return w
	}
	stored := func(bucketName, key string) bool {
		_, err := env.objectManager.GetObjectMetadata(ctx, env.tenantID+"/"+bucketName, key)
		return err == nil
	}

	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/closed", nil, nil).Code)
	w := post("closed", map[string]string{"key": "a.txt"})
	assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	assert.False(t, stored("closed", "a.txt"), "a private bucket")

	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/open-acl", nil, map[string]string{
		"x-amz-object-ownership": "ObjectWriter"}).Code)
	require.Equal(t, http.StatusNoContent, env.sendSigned("DELETE", "/open-acl?publicAccessBlock", nil, nil).Code)
	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/open-acl?acl", nil, map[string]string{"x-amz-acl": "public-read-write"}).Code)
	w = post("open-acl", map[string]string{"key": "a.txt", "acl": "public-read", "Content-Type": "text/plain"})
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
	assert.True(t, stored("open-acl", "a.txt"), "WRITE to everyone in the bucket ACL")
	assert.True(t, env.objectACLIsPublic(t, "open-acl", "a.txt"), "the form's acl")

	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/open-policy", nil, nil).Code)
	require.Equal(t, http.StatusNoContent, env.sendSigned("DELETE", "/open-policy?publicAccessBlock", nil, nil).Code)
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*",` +
		`"Action":"s3:PutObject","Resource":"arn:aws:s3:::open-policy/uploads/*"}]}`
	require.Equal(t, http.StatusNoContent, env.sendSigned("PUT", "/open-policy?policy", []byte(policy), nil).Code)
	w = post("open-policy", map[string]string{"key": "uploads/a.txt"})
	assert.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
	assert.Equal(t, http.StatusForbidden, post("open-policy", map[string]string{"key": "elsewhere.txt"}).Code,
		"a key the policy does not allow")
	w = post("open-policy", map[string]string{"key": "uploads/b.txt", "acl": "public-read"})
	assert.Equal(t, http.StatusBadRequest, w.Code, "ACLs off")
	assert.Contains(t, w.Body.String(), "AccessControlListNotSupported")

	require.NoError(t, env.bucketManager.SetPublicAccessBlock(ctx, env.tenantID, "open-acl", &bucket.PublicAccessBlock{IgnorePublicAcls: true}))
	assert.Equal(t, http.StatusForbidden, post("open-acl", map[string]string{"key": "b.txt"}).Code, "IgnorePublicAcls")
	require.NoError(t, env.bucketManager.SetPublicAccessBlock(ctx, env.tenantID, "open-policy", &bucket.PublicAccessBlock{RestrictPublicBuckets: true}))
	assert.Equal(t, http.StatusForbidden, post("open-policy", map[string]string{"key": "uploads/c.txt"}).Code, "RestrictPublicBuckets")

	w = post("closed", map[string]string{"key": "c.txt", "policy": "e30="})
	assert.Equal(t, http.StatusBadRequest, w.Code, "a policy without a signature is not anonymous")
	assert.False(t, stored("closed", "c.txt"))
}

// A form's acl is a bucket policy's s3:x-amz-acl, as a PUT's x-amz-acl header:
// a Deny of public ACLs refuses a form asking for one.
func TestAFormsACLIsTheBucketPolicysACLKey(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/forms", nil, map[string]string{"x-amz-object-ownership": "ObjectWriter"}).Code)
	require.Equal(t, http.StatusNoContent, env.sendSigned("DELETE", "/forms?publicAccessBlock", nil, nil).Code)
	policy := `{"Version":"2012-10-17","Statement":[` +
		`{"Effect":"Allow","Principal":"*","Action":"s3:PutObject","Resource":"arn:aws:s3:::forms/*"},` +
		`{"Effect":"Deny","Principal":"*","Action":"s3:PutObject","Resource":"arn:aws:s3:::forms/*","Condition":{"StringLike":{"s3:x-amz-acl":"public*"}}}]}`
	require.Equal(t, http.StatusNoContent, env.sendSigned("PUT", "/forms?policy", []byte(policy), nil).Code)
	post := func(fields map[string]string) int {
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, anonymousForm(t, "forms", fields, "data"))
		return w.Code
	}
	assert.Equal(t, http.StatusForbidden, post(map[string]string{"key": "a.txt", "acl": "public-read"}), "a public acl")
	assert.Equal(t, http.StatusNoContent, post(map[string]string{"key": "b.txt", "acl": "private"}))
	assert.Equal(t, http.StatusNoContent, post(map[string]string{"key": "c.txt"}), "no acl")
}

// What a form upload sends as headers sets nothing on the object, so a policy
// that asks for an acl or a grant is not met by them.
func TestAHeaderDoesNotMeetThePolicyOfAForm(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/forms", nil, map[string]string{"x-amz-object-ownership": "ObjectWriter"}).Code)
	require.Equal(t, http.StatusNoContent, env.sendSigned("DELETE", "/forms?publicAccessBlock", nil, nil).Code)
	for _, header := range []string{"x-amz-acl", "x-amz-grant-read"} {
		policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:PutObject",` +
			`"Resource":"arn:aws:s3:::forms/*","Condition":{"StringEquals":{"s3:` + header + `":"private"}}}]}`
		require.Equal(t, http.StatusNoContent, env.sendSigned("PUT", "/forms?policy", []byte(policy), nil).Code)
		req := anonymousForm(t, "forms", map[string]string{"key": "a.txt"}, "data")
		req.Header.Set(header, "private")
		req = req.WithContext(bucket.WithRequestFacts(req.Context(), bucket.RequestFacts{Keys: bucket.RequestConditionKeys(req.Header, nil)}))
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code, header)
	}
}
