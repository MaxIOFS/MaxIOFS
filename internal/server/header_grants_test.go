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

// The x-amz-grant-* headers set the ACL of what every operation AWS documents
// them for writes, held to Object Ownership and Block Public Access; a grant to
// a user of another tenant opens nothing to it.
func TestGrantHeadersSetTheACL(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	for _, tn := range []*auth.Tenant{{ID: "tenant-acme", Name: "acme"}, {ID: "tenant-beta", Name: "beta"}} {
		tn.Status = auth.TenantStatusActive
		require.NoError(t, s.authManager.CreateTenant(ctx, tn))
	}
	owner := userSDKClient(t, s, "acme-owner", "tenant-acme", auth.RoleTenantAdmin)
	outsider := userSDKClient(t, s, "beta-admin", "tenant-beta", auth.RoleTenantAdmin)
	toBeta, toOwner := aws.String(`id="beta-admin"`), aws.String(`id="acme-owner"`)
	everyone := aws.String(`uri="http://acs.amazonaws.com/groups/global/AllUsers"`)
	name := aws.String("granted")
	_, err := owner.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: name, ObjectOwnership: types.ObjectOwnershipObjectWriter, GrantRead: toBeta})
	require.NoError(t, err)
	granted := func(grants []types.Grant) []string {
		var all []string
		for _, g := range grants {
			all = append(all, string(g.Permission)+" "+aws.ToString(g.Grantee.ID)+aws.ToString(g.Grantee.URI))
		}
		return all
	}
	bucketACL := func() []string {
		out, err := owner.GetBucketAcl(ctx, &s3.GetBucketAclInput{Bucket: name})
		require.NoError(t, err)
		return granted(out.Grants)
	}
	objectACL := func(key string) []string {
		out, err := owner.GetObjectAcl(ctx, &s3.GetObjectAclInput{Bucket: name, Key: aws.String(key)})
		require.NoError(t, err)
		return granted(out.Grants)
	}
	readByBeta := []string{"READ beta-admin"}
	assert.Equal(t, readByBeta, bucketACL(), "CreateBucket")
	_, err = owner.PutBucketAcl(ctx, &s3.PutBucketAclInput{Bucket: name, GrantReadACP: toBeta, GrantFullControl: toOwner})
	require.NoError(t, err)
	assert.Equal(t, []string{"READ_ACP beta-admin", "FULL_CONTROL acme-owner"}, bucketACL(), "PutBucketAcl")

	put := func(bucketName *string, key string, grantRead, grantFull *string, canned types.ObjectCannedACL) error {
		_, err := owner.PutObject(ctx, &s3.PutObjectInput{Bucket: bucketName, Key: aws.String(key), Body: strings.NewReader("x"), GrantRead: grantRead, GrantFullControl: grantFull, ACL: canned})
		return err
	}
	require.NoError(t, put(name, "put", toBeta, nil, ""))
	assert.Equal(t, readByBeta, objectACL("put"), "PutObject")
	_, err = outsider.GetObject(ctx, &s3.GetObjectInput{Bucket: name, Key: aws.String("put")})
	require.Error(t, err)
	assert.Equal(t, "AccessDenied", errorCode(t, err), "a user of another tenant")

	_, err = owner.CopyObject(ctx, &s3.CopyObjectInput{Bucket: name, Key: aws.String("copy"), CopySource: aws.String("granted/put"), GrantReadACP: toBeta})
	require.NoError(t, err)
	assert.Equal(t, []string{"READ_ACP beta-admin"}, objectACL("copy"), "CopyObject")
	_, err = owner.PutObjectAcl(ctx, &s3.PutObjectAclInput{Bucket: name, Key: aws.String("copy"), GrantRead: toBeta})
	require.NoError(t, err)
	assert.Equal(t, readByBeta, objectACL("copy"), "PutObjectAcl")

	up, err := owner.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: name, Key: aws.String("parts"), GrantRead: toBeta})
	require.NoError(t, err)
	part, err := owner.UploadPart(ctx, &s3.UploadPartInput{Bucket: name, Key: aws.String("parts"), UploadId: up.UploadId, PartNumber: aws.Int32(1), Body: strings.NewReader("x")})
	require.NoError(t, err)
	_, err = owner.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: name, Key: aws.String("parts"), UploadId: up.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: part.ETag}}}})
	require.NoError(t, err)
	assert.Equal(t, readByBeta, objectACL("parts"), "a multipart upload")

	refusedAs := func(code string, err error) {
		t.Helper()
		require.Error(t, err)
		assert.Equal(t, code, errorCode(t, err))
	}
	refusedAs("AccessDenied", put(name, "public", everyone, nil, ""))
	_, err = owner.DeletePublicAccessBlock(ctx, &s3.DeletePublicAccessBlockInput{Bucket: name})
	require.NoError(t, err)
	require.NoError(t, put(name, "public", everyone, nil, ""))
	code, _ := anonymousGet(t, s, "granted", "public")
	assert.Equal(t, http.StatusOK, code)
	code, _ = anonymousGet(t, s, "granted", "put")
	assert.Equal(t, http.StatusForbidden, code)

	refusedAs("InvalidRequest", put(name, "both", toBeta, nil, types.ObjectCannedACLPrivate))
	refusedAs("InvalidArgument", put(name, "bad", aws.String("beta-admin"), nil, ""))
	refusedAs("UnresolvableGrantByEmailAddress", put(name, "mail", aws.String(`emailAddress="a@example.com"`), nil, ""))

	// ACLs off: only full control to the bucket's owner.
	off := aws.String("acls-off")
	_, err = owner.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: off})
	require.NoError(t, err)
	refusedAs("AccessControlListNotSupported", put(off, "k", toBeta, nil, ""))
	refusedAs("AccessControlListNotSupported", put(off, "k", nil, toBeta, ""))
	assert.NoError(t, put(off, "k", nil, toOwner, ""))
	_, err = owner.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("acls-off-2"), GrantRead: toBeta})
	refusedAs("InvalidBucketAclWithObjectOwnership", err)
}
