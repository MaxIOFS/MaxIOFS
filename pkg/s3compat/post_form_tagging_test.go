package s3compat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func formTagging(tags ...string) string {
	xml := "<Tagging><TagSet>"
	for i := 0; i < len(tags); i += 2 {
		xml += "<Tag><Key>" + tags[i] + "</Key><Value>" + tags[i+1] + "</Value></Tag>"
	}
	return xml + "</TagSet></Tagging>"
}

// A form's tagging field tags the object, and only as its POST policy allows.
func TestPresignedPost_Tagging(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "forms", env.userID))
	post := func(key, tagging string, conditions ...interface{}) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, buildPostPresignedRequest(t, "forms", key, []byte("data"), "", env.accessKey, env.secretKey,
			conditions, map[string]string{"tagging": tagging}))
		return w
	}
	allowed := []interface{}{"starts-with", "$tagging", ""}

	w := post("a.txt", formTagging("team", "red", "Stage", "a b"), allowed)
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
	tags, err := env.objectManager.GetObjectTagging(ctx, env.tenantID+"/forms", "a.txt")
	require.NoError(t, err)
	got := map[string]string{}
	for _, tag := range tags.Tags {
		got[tag.Key] = tag.Value
	}
	assert.Equal(t, map[string]string{"team": "red", "Stage": "a b"}, got)

	for name, refused := range map[string]struct {
		tagging, code string
		conditions    []interface{}
	}{
		"not XML":              {"team=red", "MalformedXML", allowed},
		"the same key twice":   {formTagging("k", "1", "k", "2"), "InvalidTag", allowed},
		"not in the policy":    {formTagging("k", "1"), "AccessDenied", nil},
		"not what it was held": {formTagging("k", "1"), "AccessDenied", []interface{}{"eq", "$tagging", formTagging("k", "2")}},
	} {
		var conditions []interface{}
		if refused.conditions != nil {
			conditions = append(conditions, refused.conditions)
		}
		w := post("refused.txt", refused.tagging, conditions...)
		assert.Contains(t, w.Body.String(), "<Code>"+refused.code+"</Code>", name)
		_, err := env.objectManager.GetObjectMetadata(ctx, env.tenantID+"/forms", "refused.txt")
		assert.Error(t, err, "%s: nothing is written", name)
	}
}

// A form's tags are a bucket policy's s3:RequestObjectTag, as a PUT's are.
func TestAFormsTagsAreTheBucketPolicysTagKeys(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/forms", nil, nil).Code)
	require.Equal(t, http.StatusNoContent, env.sendSigned("DELETE", "/forms?publicAccessBlock", nil, nil).Code)
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:PutObject",` +
		`"Resource":"arn:aws:s3:::forms/*","Condition":{"StringEquals":{"s3:RequestObjectTag/team":"red"}}}]}`
	require.Equal(t, http.StatusNoContent, env.sendSigned("PUT", "/forms?policy", []byte(policy), nil).Code)
	post := func(fields map[string]string) int {
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, anonymousForm(t, "forms", fields, "data"))
		return w.Code
	}
	assert.Equal(t, http.StatusNoContent, post(map[string]string{"key": "a.txt", "tagging": formTagging("team", "red")}))
	assert.Equal(t, http.StatusForbidden, post(map[string]string{"key": "b.txt", "tagging": formTagging("team", "blue")}))
	assert.Equal(t, http.StatusForbidden, post(map[string]string{"key": "c.txt"}), "no tags")
}
