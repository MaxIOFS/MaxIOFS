package bucket

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The condition keys and operators AWS documents for a bucket policy are
// taken, and an account is named by its tenant's name.
func TestAPolicyTakesTheKeysAWSDocuments(t *testing.T) {
	for _, condition := range []string{
		`{"StringLike":{"s3:x-amz-acl":"public*"}}`,
		`{"StringEquals":{"s3:x-amz-grant-full-control":"id=abc","s3:x-amz-grant-read":"x","s3:x-amz-grant-write":"x","s3:x-amz-grant-read-acp":"x","s3:x-amz-grant-write-acp":"x"}}`,
		`{"StringEquals":{"s3:RequestObjectTag/security":"public"}}`,
		`{"StringLike":{"s3:prefix":["","home/*"]}}`,
		`{"StringLikeIfExists":{"aws:Referer":"http://www.example.com/*"}}`,
		`{"StringNotEqualsIfExists":{"s3:x-amz-acl":"private"}}`,
		`{"StringNotLike":{"s3:x-amz-copy-source":"src/public/*"}}`,
		`{"StringEquals":{"s3:x-amz-metadata-directive":"REPLACE"}}`,
		`{"Null":{"s3:x-amz-server-side-encryption":"true"}}`,
		`{"StringEquals":{"s3:ExistingObjectTag/security":"public"}}`,
		`{"ForAnyValue:StringEquals":{"s3:RequestObjectTagKeys":["Owner","CreationDate"]}}`,
		`{"ForAllValues:StringLike":{"s3:RequestObjectTagKeys":["Owner"]}}`,
		`{"ArnLike":{"aws:SourceArn":"arn:aws:s3:::source"},"StringEquals":{"aws:SourceAccount":"123456789012"}}`,
		`{"IpAddressIfExists":{"aws:SourceIp":"10.0.0.0/8"}}`,
	} {
		_, err := ValidatePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:*","Resource":"arn:aws:s3:::b/*","Condition":`+condition+`}]}`), "b")
		assert.NoError(t, err, condition)
	}
	_, err := ValidatePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":["arn:aws:iam::acme:root","arn:aws:iam:::user/alice"]},"Action":"s3:GetObject","Resource":"arn:aws:s3:::b/*"}]}`), "b")
	assert.NoError(t, err, "an account named by its tenant")

	statement := func(principal, condition string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":` + principal +
			`,"Action":"s3:*","Resource":"arn:aws:s3:::b/*","Condition":` + condition + `}]}`
	}
	for _, c := range []struct{ policy, says string }{
		{statement(`"*"`, `{"StringEquals":{"s3:ExistingObjectTag/":"y"}}`), "condition key s3:ExistingObjectTag/ is not supported"},
		{statement(`"*"`, `{"Null":{"s3:x-amz-server-side-encryption":"yes"}}`), "is not true or false"},
		{statement(`"*"`, `{"NullIfExists":{"s3:x-amz-server-side-encryption":"true"}}`), "condition operator NullIfExists"},
		{statement(`"*"`, `{"ForSomeValue:StringEquals":{"s3:RequestObjectTagKeys":"x"}}`), "condition operator ForSomeValue"},
		{statement(`"*"`, `{"StringEquals":{"s3:RequestObjectTag/":"y"}}`), "condition key s3:RequestObjectTag/ is not supported"},
		{statement(`"*"`, `{"IfExists":{"aws:Referer":"y"}}`), "condition operator IfExists"},
		{statement(`"*"`, `{"NumericLessThanIfExists":{"aws:Referer":"1"}}`), "condition operator NumericLessThanIfExists"},
		{statement(`{"AWS":"arn:aws:iam::a*:root"}`, `{}`), "not supported"},
		{statement(`{"AWS":"arn:aws:iam:::root"}`, `{}`), "not supported"},
		{statement(`{"AWS":"arn:aws:iam::acme:user/alice"}`, `{}`), "not supported"},
	} {
		_, err := ValidatePolicy([]byte(c.policy), "b")
		require.ErrorIs(t, err, ErrMalformedPolicy, c.policy)
		assert.Contains(t, err.Error(), c.says, c.policy)
	}
}

// Each key holds the request's value only for the actions AWS gives it to; a
// key the request lacks matches no value, so a negated operator holds, and an
// operator ending in IfExists holds too, as AWS documents.
func TestAConditionKeyIsTheRequestsForTheActionsAWSGivesItTo(t *testing.T) {
	deny := func(action, condition string) string {
		return `{"Effect":"Deny","Principal":"*","Action":"` + action + `","Resource":["arn:aws:s3:::b","arn:aws:s3:::b/*"],"Condition":` + condition + `}`
	}
	cases := []struct {
		name, statement, action string
		keys                    map[string][]string
		denied                  bool
	}{
		{"a public ACL", deny("s3:PutObject", `{"StringLike":{"s3:x-amz-acl":"public*"}}`), "s3:PutObject", map[string][]string{"s3:x-amz-acl": {"public-read"}}, true},
		{"a private ACL", deny("s3:PutObject", `{"StringLike":{"s3:x-amz-acl":"public*"}}`), "s3:PutObject", map[string][]string{"s3:x-amz-acl": {"private"}}, false},
		{"no ACL", deny("s3:PutObject", `{"StringLike":{"s3:x-amz-acl":"public*"}}`), "s3:PutObject", nil, false},
		{"no ACL, negated", deny("s3:PutObject", `{"StringNotEquals":{"s3:x-amz-acl":"private"}}`), "s3:PutObject", nil, true},
		{"no ACL, negated IfExists", deny("s3:PutObject", `{"StringNotEqualsIfExists":{"s3:x-amz-acl":"private"}}`), "s3:PutObject", nil, true},
		{"no ACL, IfExists", deny("s3:PutObject", `{"StringLikeIfExists":{"s3:x-amz-acl":"public*"}}`), "s3:PutObject", nil, true},
		{"an ACL on PutBucketAcl", deny("s3:*", `{"StringLike":{"s3:x-amz-acl":"public*"}}`), "s3:PutBucketAcl", map[string][]string{"s3:x-amz-acl": {"public-read"}}, true},
		{"an ACL on GetObject, which AWS gives none", deny("s3:*", `{"StringLike":{"s3:x-amz-acl":"public*"}}`), "s3:GetObject", map[string][]string{"s3:x-amz-acl": {"public-read"}}, false},
		{"a grant", deny("s3:PutObject", `{"StringNotEquals":{"s3:x-amz-grant-full-control":"id=owner"}}`), "s3:PutObject", map[string][]string{"s3:x-amz-grant-full-control": {"id=owner"}}, false},
		{"another grant", deny("s3:PutObject", `{"StringNotEquals":{"s3:x-amz-grant-full-control":"id=owner"}}`), "s3:PutObject", map[string][]string{"s3:x-amz-grant-full-control": {"id=other"}}, true},
		{"a tag, whatever the case of its key", deny("s3:PutObject", `{"StringEquals":{"s3:RequestObjectTag/Security":"secret"}}`), "s3:PutObject", map[string][]string{"s3:requestobjecttag/security": {"secret"}}, true},
		{"a tag on PutObjectTagging", deny("s3:PutObjectTagging", `{"StringEquals":{"s3:RequestObjectTag/security":"secret"}}`), "s3:PutObjectTagging", map[string][]string{"s3:requestobjecttag/security": {"secret"}}, true},
		{"another tag", deny("s3:PutObject", `{"StringEquals":{"s3:RequestObjectTag/security":"secret"}}`), "s3:PutObject", map[string][]string{"s3:requestobjecttag/team": {"secret"}}, false},
		{"a prefix", deny("s3:ListBucket", `{"StringNotLike":{"s3:prefix":"public/*"}}`), "s3:ListBucket", map[string][]string{"s3:prefix": {"public/x"}}, false},
		{"another prefix", deny("s3:ListBucket", `{"StringNotLike":{"s3:prefix":"public/*"}}`), "s3:ListBucket", map[string][]string{"s3:prefix": {"private/"}}, true},
		{"an empty prefix", deny("s3:ListBucket", `{"StringEquals":{"s3:prefix":""}}`), "s3:ListBucket", map[string][]string{"s3:prefix": {""}}, true},
		{"no prefix", deny("s3:ListBucket", `{"StringEquals":{"s3:prefix":""}}`), "s3:ListBucket", nil, false},
		{"a prefix on ListBucketVersions", deny("s3:*", `{"StringLike":{"s3:prefix":"x*"}}`), "s3:ListBucketVersions", map[string][]string{"s3:prefix": {"x"}}, true},
		{"a prefix on ListBucketMultipartUploads, which AWS gives none", deny("s3:*", `{"StringLike":{"s3:prefix":"x*"}}`), "s3:ListBucketMultipartUploads", map[string][]string{"s3:prefix": {"x"}}, false},
		{"a referer on any action", deny("s3:GetObject", `{"StringNotLike":{"aws:Referer":"https://ok.example/*"}}`), "s3:GetObject", map[string][]string{"aws:referer": {"https://evil.example/"}}, true},
		{"a referer allowed", deny("s3:GetObject", `{"StringNotLike":{"aws:Referer":"https://ok.example/*"}}`), "s3:GetObject", map[string][]string{"aws:referer": {"https://ok.example/a"}}, false},
		{"no referer, IfExists", deny("s3:GetObject", `{"StringNotLikeIfExists":{"aws:Referer":"https://ok.example/*"}}`), "s3:GetObject", nil, true},
		{"an address operator on a key the request lacks", deny("s3:GetObject", `{"NotIpAddress":{"aws:Referer":"10.0.0.0/8"}}`), "s3:GetObject", nil, true},
	}
	for _, c := range cases {
		got := decide(t, c.statement, PolicyEvaluationRequest{Action: c.action, Resource: "arn:aws:s3:::b/k", Keys: c.keys})
		assert.Equal(t, c.denied, got == DecisionExplicitDeny, c.name)
	}
}

// The keys of a request are read from its headers and query: a header sent
// empty is there, a prefix is there when the query names it.
func TestARequestsConditionKeysAreItsHeadersAndQuery(t *testing.T) {
	header := http.Header{}
	header.Set("Referer", "https://app.example/page")
	header.Set("X-Amz-Acl", "public-read")
	header.Set("X-Amz-Grant-Full-Control", `id="abc"`)
	header.Set("X-Amz-Grant-Read", "")
	header.Set("X-Amz-Tagging", "Security=public&team%20name=a%26b")
	assert.Equal(t, map[string][]string{
		"aws:referer":                   {"https://app.example/page"},
		"s3:x-amz-acl":                  {"public-read"},
		"s3:x-amz-grant-full-control":   {`id="abc"`},
		"s3:x-amz-grant-read":           {""},
		"s3:requestobjecttag/security":  {"public"},
		"s3:requestobjecttag/team name": {"a&b"},
		"s3:requestobjecttagkeys":       {"Security", "team name"},
		"s3:prefix":                     {""},
	}, RequestConditionKeys(header, url.Values{"prefix": {""}}))
	assert.Empty(t, RequestConditionKeys(http.Header{}, url.Values{"delimiter": {"/"}}), "a listing without a prefix has none")

	ctx := WithRequestFacts(context.Background(), RequestFacts{SourceIP: "10.1.1.1", Keys: map[string][]string{"s3:x-amz-acl": {"private"}}})
	ctx = WithConditionKeys(ctx, RequestTagKeys(map[string]string{"Team": "x"}))
	assert.Equal(t, RequestFacts{SourceIP: "10.1.1.1", Keys: map[string][]string{"s3:x-amz-acl": {"private"}, "s3:requestobjecttag/team": {"x"}, "s3:requestobjecttagkeys": {"Team"}}},
		RequestFactsFrom(ctx), "a handler adds the keys of its body")
}

// A user of a tenant is named by its account, the tenant's name, as well as
// by its own ARN and ID; a user of no tenant by neither account.
func TestAUserIsNamedByItsTenantsAccount(t *testing.T) {
	user := &auth.User{ID: "u1", Username: "alice", TenantID: "tenant-1"}
	assert.Equal(t, []string{"u1", "arn:aws:iam:::user/alice", "arn:aws:iam::acme:root"}, PolicyPrincipals(user, "acme"))
	assert.Equal(t, []string{"u1", "arn:aws:iam:::user/alice"}, PolicyPrincipals(user, ""))

	statement := `{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::acme:root"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::b/*"}`
	assert.Equal(t, DecisionAllow, decide(t, statement, PolicyEvaluationRequest{Principal: "arn:aws:iam::acme:root", Action: "s3:GetObject", Resource: "arn:aws:s3:::b/k"}))
	assert.Equal(t, DecisionDeny, decide(t, statement, PolicyEvaluationRequest{Principal: "arn:aws:iam::other:root", Action: "s3:GetObject", Resource: "arn:aws:s3:::b/k"}))
	policy, err := ValidatePolicy([]byte(`{"Version":"2012-10-17","Statement":[`+statement+`]}`), "b")
	require.NoError(t, err)
	assert.False(t, IsPublicPolicy(policy), "an account is not everyone")
}
