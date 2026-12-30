package bucket

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The set operators and Null hold as AWS documents them, with and without the
// key.
func TestTheSetOperatorsAndNull(t *testing.T) {
	const tagKeys, sse = "s3:requestobjecttagkeys", "s3:x-amz-server-side-encryption"
	for _, c := range []struct {
		condition, key string
		values         []string
		holds          bool
	}{
		{`{"ForAnyValue:StringEquals":{"s3:RequestObjectTagKeys":["Owner","Date"]}}`, tagKeys, []string{"Owner", "x"}, true},
		{`{"ForAnyValue:StringEquals":{"s3:RequestObjectTagKeys":["Owner","Date"]}}`, tagKeys, []string{"x"}, false},
		{`{"ForAnyValue:StringEquals":{"s3:RequestObjectTagKeys":"Owner"}}`, tagKeys, nil, false},
		{`{"ForAnyValue:StringNotEquals":{"s3:RequestObjectTagKeys":"Owner"}}`, tagKeys, []string{"Owner", "x"}, true},
		{`{"ForAnyValue:StringNotEquals":{"s3:RequestObjectTagKeys":"Owner"}}`, tagKeys, []string{"Owner"}, false},
		{`{"ForAnyValue:StringNotEquals":{"s3:RequestObjectTagKeys":"Owner"}}`, tagKeys, nil, false},
		{`{"ForAllValues:StringEquals":{"s3:RequestObjectTagKeys":["Owner","Date"]}}`, tagKeys, []string{"Owner", "Date"}, true},
		{`{"ForAllValues:StringEquals":{"s3:RequestObjectTagKeys":["Owner","Date"]}}`, tagKeys, []string{"Owner", "x"}, false},
		{`{"ForAllValues:StringEquals":{"s3:RequestObjectTagKeys":"Owner"}}`, tagKeys, nil, true},
		{`{"Null":{"s3:x-amz-server-side-encryption":"true"}}`, sse, nil, true},
		{`{"Null":{"s3:x-amz-server-side-encryption":"true"}}`, sse, []string{"AES256"}, false},
		{`{"Null":{"s3:x-amz-server-side-encryption":"false"}}`, sse, []string{"AES256"}, true},
		{`{"StringNotEquals":{"s3:x-amz-server-side-encryption":"AES256"}}`, sse, nil, true},
	} {
		statement := `{"Effect":"Allow","Principal":"*","Action":"s3:PutObject","Resource":"arn:aws:s3:::b/*","Condition":` + c.condition + `}`
		req := PolicyEvaluationRequest{Action: "s3:PutObject", Resource: "arn:aws:s3:::b/k"}
		if c.values != nil {
			req.Keys = map[string][]string{c.key: c.values}
		}
		assert.Equal(t, c.holds, decide(t, statement, req) == DecisionAllow, "%s with %v", c.condition, c.values)
	}
}

// A copy's source is named as a policy writes it, whatever way the client
// encodes it: an encoded key does not get past a Deny.
func TestACopysSourceIsNamedDecoded(t *testing.T) {
	for header, want := range map[string]string{
		"/src/public/a":            "src/public/a",
		"src/%73ecret/a%20b":       "src/secret/a b",
		"src/public/a?versionId=1": "src/public/a?versionId=1",
	} {
		keys := RequestConditionKeys(http.Header{"X-Amz-Copy-Source": {header}}, nil)
		assert.Equal(t, []string{want}, keys["s3:x-amz-copy-source"], header)
	}
}

// The keys of a write's customer key and storage class are its headers'.
func TestAWritesCustomerKeyAndClassAreItsHeaders(t *testing.T) {
	keys := RequestConditionKeys(http.Header{"X-Amz-Server-Side-Encryption-Customer-Algorithm": {"AES256"}, "X-Amz-Storage-Class": {"GLACIER"}}, nil)
	assert.Equal(t, []string{"AES256"}, keys["s3:x-amz-server-side-encryption-customer-algorithm"])
	assert.Equal(t, []string{"GLACIER"}, keys["s3:x-amz-storage-class"])
	assert.NotContains(t, keys, "s3:x-amz-server-side-encryption")
}

// The tags of the object are read only when the policy tests them on the
// action, of the version asked for, and refuse when they cannot be.
func TestAnObjectsTagsDecide(t *testing.T) {
	policy, err := ValidatePolicy([]byte(`{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Principal":"*","Action":["s3:GetObject","s3:PutObject"],"Resource":"arn:aws:s3:::b/*","Condition":{"StringEquals":{"s3:ExistingObjectTag/Security":"public"}}}]}`), "b")
	require.NoError(t, err)
	var read []string
	tags, readErr := map[string]string{"security": "public"}, error(nil)
	ctx := WithRequestFacts(context.Background(), RequestFacts{VersionID: "v1",
		ObjectTags: func(_ context.Context, tenantID, bucketName, key, versionID string) (map[string]string, error) {
			read = append(read, tenantID+"|"+bucketName+"|"+key+"|"+versionID)
			return tags, readErr
		}})
	ask := func(ctx context.Context, action string) auth.BucketPolicyDecision {
		return DecideBucketPolicy(ctx, policyReader{policy: policy}, "t", action, "arn:aws:s3:::b/dir/k", []string{"u"})
	}

	assert.Equal(t, auth.BucketPolicyAllow, ask(ctx, "s3:GetObject"))
	assert.Equal(t, auth.BucketPolicyAllow, ask(WithVersion(ctx, ""), "s3:GetObject"))
	assert.Equal(t, []string{"t|b|dir/k|v1", "t|b|dir/k|"}, read)
	assert.Equal(t, auth.BucketPolicyNoMatch, ask(ctx, "s3:PutObject"), "AWS does not give the key to PutObject")
	assert.Len(t, read, 2, "nor are the tags read")

	tags = map[string]string{"security": "secret"}
	assert.Equal(t, auth.BucketPolicyNoMatch, ask(ctx, "s3:GetObject"))
	readErr = errors.New("disk error")
	assert.Equal(t, auth.BucketPolicyDeny, ask(ctx, "s3:GetObject"), "tags that cannot be read refuse")
}

// A statement for an AWS service, as access logs need in AWS, is taken and
// names no caller here.
func TestAStatementForAServiceNamesNoOne(t *testing.T) {
	statement := `{"Effect":"Allow","Principal":{"Service":"logging.s3.amazonaws.com"},"Action":"s3:PutObject","Resource":"arn:aws:s3:::b/logs/*",
		"Condition":{"ArnLike":{"aws:SourceArn":"arn:aws:s3:::source"},"StringEquals":{"aws:SourceAccount":"123456789012"}}}`
	for _, principal := range []string{"*", "logging.s3.amazonaws.com", "u"} {
		assert.Equal(t, DecisionDeny, decide(t, statement, PolicyEvaluationRequest{Principal: principal, Action: "s3:PutObject", Resource: "arn:aws:s3:::b/logs/x"}), principal)
	}
}

// Tags whose keys differ only in case do not hide each other.
func TestTagsThatDifferInCaseAreBothSeen(t *testing.T) {
	tags := map[string]string{"env": "secret", "Env": "public"}
	for range 50 { // a map's order changes
		assert.Equal(t, []string{"public", "secret"}, RequestTagKeys(tags)["s3:requestobjecttag/env"])
		assert.Equal(t, []string{"public", "secret"}, tagKeys(existingObjectTagKey, tags)["s3:existingobjecttag/env"])
	}
}

// A grant header sent more than once is one list, as the ACL takes it.
func TestAPolicySeesEveryGrantHeader(t *testing.T) {
	keys := RequestConditionKeys(http.Header{"X-Amz-Grant-Read": {`id="me"`, `uri="AllUsers"`}, "X-Amz-Acl": {"private", "public-read"}}, nil)
	assert.Equal(t, []string{`id="me",uri="AllUsers"`}, keys["s3:x-amz-grant-read"])
	assert.Equal(t, []string{"private"}, keys["s3:x-amz-acl"], "only the first canned ACL is applied")
	for condition, want := range map[string]PolicyDecision{
		`{"StringLike":{"s3:x-amz-grant-read":"*AllUsers*"}}`:  DecisionAllow,
		`{"StringEquals":{"s3:x-amz-grant-read":"id=\"me\""}}`: DecisionDeny,
	} {
		statement := `{"Effect":"Allow","Principal":"*","Action":"s3:PutObject","Resource":"arn:aws:s3:::b/*","Condition":` + condition + `}`
		assert.Equal(t, want, decide(t, statement, PolicyEvaluationRequest{Action: "s3:PutObject", Resource: "arn:aws:s3:::b/k", Keys: keys}), condition)
	}
}

// A boolean or a number may go unquoted in a condition, and nowhere else.
func TestAConditionTakesUnquotedValues(t *testing.T) {
	for condition, denied := range map[string]bool{
		`{"Bool":{"aws:SecureTransport":false}}`:                        true,
		`{"Bool":{"aws:SecureTransport":[true]}}`:                       false,
		`{"Null":{"s3:x-amz-acl":true}}`:                                true,
		`{"StringEquals":{"s3:RequestObjectTag/account":123456789012}}`: true,
	} {
		statement := `{"Effect":"Deny","Principal":"*","Action":"s3:PutObject","Resource":"arn:aws:s3:::b/*","Condition":` + condition + `}`
		got := decide(t, statement, PolicyEvaluationRequest{Action: "s3:PutObject", Resource: "arn:aws:s3:::b/k", Keys: RequestTagKeys(map[string]string{"account": "123456789012"})})
		assert.Equal(t, denied, got == DecisionExplicitDeny, condition)
	}
	_, err := ValidatePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":true},"Action":"s3:*","Resource":"arn:aws:s3:::b/*"}]}`), "b")
	assert.ErrorIs(t, err, ErrMalformedPolicy)
}
