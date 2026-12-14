package server

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A user of another tenant gets what a bucket grants everyone, with a
// permission of its own, as AWS decides a request between accounts: only what
// a request without credentials may do, and nothing a policy or a grant
// naming its tenant gives.
func TestAnotherTenantGetsWhatTheBucketGrantsEveryone(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	for _, tn := range []*auth.Tenant{{ID: "tenant-acme", Name: "acme"}, {ID: "tenant-beta", Name: "beta"}} {
		tn.Status = auth.TenantStatusActive
		require.NoError(t, s.authManager.CreateTenant(ctx, tn))
	}
	owner := userSDKClient(t, s, "acme-owner", "tenant-acme", auth.RoleTenantAdmin)
	member := userSDKClient(t, s, "acme-member", "tenant-acme", "")
	outsider := userSDKClient(t, s, "beta-admin", "tenant-beta", auth.RoleTenantAdmin)
	stranger := userSDKClient(t, s, "beta-member", "tenant-beta", "")
	refused := func(err error) bool {
		var apiErr interface{ ErrorCode() string }
		return err != nil && assert.ErrorAs(t, err, &apiErr) && apiErr.ErrorCode() == "AccessDenied"
	}
	get := func(c *s3.Client, bucketName, key string) error {
		_, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucketName), Key: aws.String(key)})
		return err
	}
	put := func(c *s3.Client, bucketName, key string, cannedACL types.ObjectCannedACL) error {
		_, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucketName), Key: aws.String(key), Body: strings.NewReader("x"), ACL: cannedACL})
		return err
	}
	setPolicy := func(bucketName, statements string) {
		_, err := owner.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String(bucketName),
			Policy: aws.String(`{"Version":"2012-10-17","Statement":[` + statements + `]}`)})
		require.NoError(t, err)
	}
	block := func(bucketName string, config *types.PublicAccessBlockConfiguration) {
		var err error
		if config == nil {
			_, err = owner.DeletePublicAccessBlock(ctx, &s3.DeletePublicAccessBlockInput{Bucket: aws.String(bucketName)})
		} else {
			_, err = owner.PutPublicAccessBlock(ctx, &s3.PutPublicAccessBlockInput{Bucket: aws.String(bucketName), PublicAccessBlockConfiguration: config})
		}
		require.NoError(t, err)
	}
	anonymous := func(bucketName, key string) int {
		code, _ := anonymousGet(t, s, bucketName, key)
		return code
	}

	for _, name := range []string{"open", "closed"} {
		_, err := owner.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(name)})
		require.NoError(t, err)
		require.NoError(t, put(owner, name, "k", ""))
	}
	require.True(t, refused(get(outsider, "open", "k")), "nothing is public yet")
	require.True(t, refused(get(member, "open", "k")), "nothing is public yet")

	// A policy giving everyone everything.
	const everyone = `{"Effect":"Allow","Principal":"*","Action":"s3:*","Resource":["arn:aws:s3:::open","arn:aws:s3:::open/*"]}`
	block("open", nil)
	setPolicy("open", everyone)
	require.Equal(t, http.StatusOK, anonymous("open", "k"))

	assert.NoError(t, get(outsider, "open", "k"))
	_, err := outsider.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("open"), Key: aws.String("k")})
	assert.NoError(t, err)
	_, err = outsider.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("open")})
	assert.NoError(t, err)
	_, err = outsider.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("open")})
	assert.NoError(t, err)
	assert.NoError(t, put(outsider, "open", "new", ""))
	_, err = outsider.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("open"), Key: aws.String("new")})
	assert.NoError(t, err)
	assert.NoError(t, get(member, "open", "k"), "a member of the tenant gets what everyone gets")
	assert.True(t, refused(get(stranger, "open", "k")), "another tenant's user without a permission of its own")

	// Nothing a request without credentials may not do.
	_, err = outsider.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("open"), Key: aws.String("k")})
	assert.True(t, refused(err), "GetObjectTagging")
	_, err = outsider.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String("open")})
	assert.True(t, refused(err), "GetBucketVersioning")
	_, err = outsider.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("open")})
	assert.True(t, refused(err), "DeleteBucket")
	listed, err := outsider.ListBuckets(ctx, &s3.ListBucketsInput{})
	require.NoError(t, err)
	for _, b := range listed.Buckets {
		assert.NotEqual(t, "open", aws.ToString(b.Name), "ListBuckets lists the caller's own")
	}

	// A policy naming the other tenant opens nothing.
	setPolicy("closed", `{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::beta:root"},"Action":["s3:GetObject","s3:ListBucket"],"Resource":["arn:aws:s3:::closed","arn:aws:s3:::closed/*"]}`)
	assert.True(t, refused(get(outsider, "closed", "k")), "a policy naming another tenant")

	// A Deny naming it wins.
	setPolicy("open", everyone+`,{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam::beta:root"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::open/*"}`)
	assert.True(t, refused(get(outsider, "open", "k")), "a Deny naming the tenant")
	assert.Equal(t, http.StatusOK, anonymous("open", "k"))
	setPolicy("open", everyone)

	block("open", &types.PublicAccessBlockConfiguration{RestrictPublicBuckets: aws.Bool(true)})
	assert.True(t, refused(get(outsider, "open", "k")), "RestrictPublicBuckets")
	assert.Equal(t, http.StatusForbidden, anonymous("open", "k"))
	block("open", nil)

	// A public ACL, of the object read.
	_, err = owner.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("acls"), ObjectOwnership: types.ObjectOwnershipObjectWriter})
	require.NoError(t, err)
	block("acls", nil)
	require.NoError(t, put(owner, "acls", "pub", types.ObjectCannedACLPublicRead))
	require.NoError(t, put(owner, "acls", "priv", ""))
	assert.NoError(t, get(outsider, "acls", "pub"))
	assert.NoError(t, get(member, "acls", "pub"), "a member of the tenant gets what everyone gets")
	assert.True(t, refused(get(outsider, "acls", "priv")), "a private object")
	assert.True(t, refused(get(member, "acls", "priv")), "a private object")
	assert.True(t, refused(put(outsider, "acls", "new", "")), "the bucket's ACL grants no write")
	block("acls", &types.PublicAccessBlockConfiguration{IgnorePublicAcls: aws.Bool(true)})
	assert.True(t, refused(get(outsider, "acls", "pub")), "IgnorePublicAcls")

	// Nothing of an inactive tenant is served.
	require.NoError(t, s.authManager.UpdateTenant(ctx, &auth.Tenant{ID: "tenant-acme", Name: "acme", Status: auth.TenantStatusInactive}))
	assert.True(t, refused(get(outsider, "open", "k")), "an inactive tenant")
}
