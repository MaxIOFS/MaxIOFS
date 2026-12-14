package auth

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The bucket policy and the principal's policies decide together, as in AWS:
// a Deny in either refuses, an Allow in either grants; the account boundary
// and a session policy bound both.
func TestPolicySetAllows_WithTheBucketPolicy(t *testing.T) {
	const read = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::data/*"}]}`
	const deny = `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"s3:GetObject","Resource":"arn:aws:s3:::data/*"}]}`
	const other = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::data/*"}]}`
	onlyPut := &Policy{Version: "2012-10-17", Statement: []Statement{{Effect: EffectAllow, Action: "s3:PutObject", Resource: "arn:aws:s3:::data/*"}}}

	request := func(owner ResourceOwner, decision BucketPolicyDecision) AccessRequest {
		return AccessRequest{Action: "s3:GetObject", Resource: "arn:aws:s3:::data/o", Owner: owner, BucketPolicy: decision}
	}
	tenant := OwnedBy("t1")

	for name, tc := range map[string]struct {
		set  *PolicySet
		req  AccessRequest
		want bool
	}{
		"own permission, no statement":     {&PolicySet{TenantID: "t1", Documents: []string{read}}, request(tenant, BucketPolicyNoMatch), true},
		"bucket policy grants":             {&PolicySet{TenantID: "t1", Documents: []string{other}}, request(tenant, BucketPolicyAllow), true},
		"neither grants":                   {&PolicySet{TenantID: "t1", Documents: []string{other}}, request(tenant, BucketPolicyNoMatch), false},
		"bucket policy denies":             {&PolicySet{TenantID: "t1", Documents: []string{read}}, request(tenant, BucketPolicyDeny), false},
		"own Deny beats the bucket policy": {&PolicySet{TenantID: "t1", Documents: []string{deny}}, request(tenant, BucketPolicyAllow), false},
		"session policy bounds the grant":  {&PolicySet{TenantID: "t1", Documents: []string{other}, SessionPolicy: onlyPut}, request(tenant, BucketPolicyAllow), false},
		"another tenant gets nothing":      {&PolicySet{TenantID: "t2", Documents: []string{read}}, request(tenant, BucketPolicyAllow), false},
		"an owner nobody resolved":         {&PolicySet{TenantID: "t1", Documents: []string{read}}, request(ResourceOwner{}, BucketPolicyAllow), false},
		"unreadable document denies":       {&PolicySet{TenantID: "t1", Documents: []string{"{"}}, request(tenant, BucketPolicyAllow), false},
	} {
		assert.Equal(t, tc.want, tc.set.Allows(tc.req), name)
	}
}

// What a bucket grants everyone is a signed caller's too. Another account
// reaches only that, and only with a permission of its own, as AWS decides a
// request between accounts.
func TestPolicySetAllows_WhatTheBucketGrantsEveryone(t *testing.T) {
	const read = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}]}`
	const deny = `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"s3:GetObject","Resource":"*"}]}`
	const other = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:PutObject","Resource":"*"}]}`
	onlyPut := &Policy{Version: "2012-10-17", Statement: []Statement{{Effect: EffectAllow, Action: "s3:PutObject", Resource: "*"}}}
	public := func() bool { return true }
	private := func() bool { return false }

	request := func(owner ResourceOwner, decision BucketPolicyDecision, everyone func() bool) AccessRequest {
		return AccessRequest{Action: "s3:GetObject", Resource: "arn:aws:s3:::data/o", Owner: owner, BucketPolicy: decision, Public: everyone}
	}
	tenant := OwnedBy("t1")

	for name, tc := range map[string]struct {
		set  *PolicySet
		req  AccessRequest
		want bool
	}{
		"another tenant with a permission of its own":    {&PolicySet{TenantID: "t2", Documents: []string{read}}, request(tenant, BucketPolicyNoMatch, public), true},
		"another tenant, nothing public":                 {&PolicySet{TenantID: "t2", Documents: []string{read}}, request(tenant, BucketPolicyNoMatch, private), false},
		"another tenant, no public check":                {&PolicySet{TenantID: "t2", Documents: []string{read}}, request(tenant, BucketPolicyNoMatch, nil), false},
		"another tenant without a permission of its own": {&PolicySet{TenantID: "t2", Documents: []string{other}}, request(tenant, BucketPolicyNoMatch, public), false},
		"another tenant named by the bucket policy":      {&PolicySet{TenantID: "t2", Documents: []string{read}}, request(tenant, BucketPolicyAllow, private), false},
		"the bucket policy does not replace its own":     {&PolicySet{TenantID: "t2", Documents: []string{other}}, request(tenant, BucketPolicyAllow, public), false},
		"the bucket policy denies another tenant":        {&PolicySet{TenantID: "t2", Documents: []string{read}}, request(tenant, BucketPolicyDeny, public), false},
		"another tenant's own Deny":                      {&PolicySet{TenantID: "t2", Documents: []string{deny}}, request(tenant, BucketPolicyNoMatch, public), false},
		"another tenant's session policy":                {&PolicySet{TenantID: "t2", Documents: []string{read}, SessionPolicy: onlyPut}, request(tenant, BucketPolicyNoMatch, public), false},
		"a user of no tenant":                            {&PolicySet{Documents: []string{read}}, request(tenant, BucketPolicyNoMatch, public), true},
		"a bucket of no tenant":                          {&PolicySet{TenantID: "t2", Documents: []string{read}}, request(OwnedBy(""), BucketPolicyNoMatch, public), true},
		"the tenant's own, without a permission":         {&PolicySet{TenantID: "t1", Documents: []string{other}}, request(tenant, BucketPolicyNoMatch, public), true},
		"the tenant's own Deny":                          {&PolicySet{TenantID: "t1", Documents: []string{deny}}, request(tenant, BucketPolicyNoMatch, public), false},
		"an owner nobody resolved":                       {&PolicySet{TenantID: "t1", Documents: []string{read}}, request(ResourceOwner{}, BucketPolicyNoMatch, public), false},
	} {
		assert.Equal(t, tc.want, tc.set.Allows(tc.req), name)
	}
}
