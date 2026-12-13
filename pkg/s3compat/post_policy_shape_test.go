package s3compat

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A form's policy as AWS reads it: its keys as written, a policy or condition
// that is malformed a bad request (400), a condition not met a refusal (403);
// the names of the form's fields and of its conditions in any case.
func TestPresignedPost_ThePolicyIsReadAsAWSReadsIt(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	const b = "post-policy-shape"
	require.NoError(t, env.bucketManager.CreateBucket(context.Background(), env.tenantID, b, env.userID))
	expires := time.Now().UTC().Add(15 * time.Minute).Format(time.RFC3339)
	conditions := []interface{}{map[string]string{"bucket": b}, []interface{}{"starts-with", "$key", "foo"}}

	// post sends a form signed with V2 over policy; fields replace its own, an
	// empty value removes one.
	post := func(policy map[string]interface{}, fields map[string]string) *httptest.ResponseRecorder {
		doc, err := json.Marshal(policy)
		require.NoError(t, err)
		policyB64 := base64.StdEncoding.EncodeToString(doc)
		mac := hmac.New(sha1.New, []byte(env.secretKey))
		mac.Write([]byte(policyB64))
		form := map[string]string{"key": "foo.txt", "AWSAccessKeyId": env.accessKey, "policy": policyB64,
			"signature": base64.StdEncoding.EncodeToString(mac.Sum(nil))}
		for name, value := range fields {
			form[name] = value
			if value == "" {
				delete(form, name)
			}
		}
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, anonymousForm(t, b, form, "data"))
		return w
	}
	answer := func(w *httptest.ResponseRecorder) (int, string) {
		var e Error
		_ = xml.Unmarshal(w.Body.Bytes(), &e)
		return w.Code, e.Code
	}
	policy := func(pairs ...interface{}) map[string]interface{} {
		doc := map[string]interface{}{}
		for i := 0; i < len(pairs); i += 2 {
			doc[pairs[i].(string)] = pairs[i+1]
		}
		return doc
	}

	code, _ := answer(post(policy("expiration", expires, "conditions", conditions), nil))
	assert.Equal(t, http.StatusNoContent, code, "a policy as AWS writes it")
	code, _ = answer(post(policy("expiration", expires, "conditions", []interface{}{
		map[string]string{"bUcKeT": b}, []interface{}{"StArTs-WiTh", "$KeY", "foo"}}),
		map[string]string{"key": "", "kEy": "foo.txt", "AWSAccessKeyId": "", "awsaccesskeyid": env.accessKey}))
	assert.Equal(t, http.StatusNoContent, code, "fields and conditions named in any case")

	for name, tc := range map[string]struct {
		policy map[string]interface{}
		fields map[string]string
		status int
		code   string
	}{
		"EXPIRATION":                {policy("EXPIRATION", expires, "conditions", conditions), nil, 400, "InvalidPolicyDocument"},
		"CONDITIONS":                {policy("expiration", expires, "CONDITIONS", conditions), nil, 400, "InvalidPolicyDocument"},
		"no expiration":             {policy("conditions", conditions), nil, 400, "InvalidPolicyDocument"},
		"no conditions":             {policy("expiration", expires), nil, 400, "InvalidPolicyDocument"},
		"an expiration not ISO":     {policy("expiration", "2030-01-01 00:00:00", "conditions", conditions), nil, 400, "InvalidPolicyDocument"},
		"an empty condition":        {policy("expiration", expires, "conditions", append(conditions, map[string]string{})), nil, 400, "InvalidPolicyDocument"},
		"a range without its upper": {policy("expiration", expires, "conditions", append(conditions, []interface{}{"content-length-range", 0})), nil, 400, "InvalidPolicyDocument"},
		"an expired policy":         {policy("expiration", "2020-01-01T00:00:00Z", "conditions", conditions), nil, 403, "AccessDenied"},
		"a condition not met":       {policy("expiration", expires, "conditions", append(conditions, map[string]string{"bucket": "another"})), nil, 403, "AccessDenied"},
		"no signature":              {policy("expiration", expires, "conditions", conditions), map[string]string{"signature": ""}, 400, "InvalidArgument"},
	} {
		status, code := answer(post(tc.policy, tc.fields))
		assert.Equal(t, tc.status, status, name)
		assert.Equal(t, tc.code, code, name)
	}
}
