package server

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// userSDKClient is an S3 client of s signed by a new user of tenantID.
func userSDKClient(t *testing.T, s *Server, id, tenantID, role string) *s3.Client {
	t.Helper()
	ctx := context.Background()
	now := time.Now().Unix()
	require.NoError(t, s.authManager.CreateUser(ctx, &auth.User{ID: id, Username: id, TenantID: tenantID,
		Status: auth.UserStatusActive, Roles: []string{role}, CreatedAt: now, UpdatedAt: now}))
	key, err := s.authManager.GenerateAccessKey(ctx, id)
	require.NoError(t, err)
	api := httptest.NewServer(s.httpServer.Handler)
	t.Cleanup(api.Close)
	return s3.New(s3.Options{
		BaseEndpoint:     aws.String(api.URL),
		Region:           "us-east-1",
		UsePathStyle:     true,
		Credentials:      credentials.NewStaticCredentialsProvider(key.AccessKeyID, key.SecretAccessKey, ""),
		RetryMaxAttempts: 1,
	})
}

// A bucket policy's conditions are the request's, through every middleware of
// the S3 API, as AWS documents them: an account named by its tenant's name, a
// tag of a write or of PutObjectTagging, a listing's prefix, the Referer.
func TestABucketPolicysConditionsAreTheRequests(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "tenant-acme", Name: "acme", Status: auth.TenantStatusActive}))
	owner := userSDKClient(t, s, "acme-owner", "tenant-acme", auth.RoleTenantAdmin)
	member := userSDKClient(t, s, "acme-member", "tenant-acme", "")
	refused := func(err error) bool {
		var apiErr interface{ ErrorCode() string }
		return err != nil && assert.ErrorAs(t, err, &apiErr) && apiErr.ErrorCode() == "AccessDenied"
	}
	put := func(key, tagging string) error {
		in := &s3.PutObjectInput{Bucket: aws.String("shared"), Key: aws.String(key), Body: strings.NewReader("x")}
		if tagging != "" {
			in.Tagging = aws.String(tagging)
		}
		_, err := member.PutObject(ctx, in)
		return err
	}
	tag := func(value string) error {
		_, err := member.PutObjectTagging(ctx, &s3.PutObjectTaggingInput{Bucket: aws.String("shared"), Key: aws.String("a"),
			Tagging: &types.Tagging{TagSet: []types.Tag{{Key: aws.String("security"), Value: aws.String(value)}}}})
		return err
	}
	list := func(prefix *string) error {
		_, err := member.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("shared"), Prefix: prefix})
		return err
	}
	get := func(referer string) error {
		_, err := member.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("shared"), Key: aws.String("a")}, func(o *s3.Options) {
			if referer != "" {
				o.APIOptions = append(o.APIOptions, smithyhttp.AddHeaderValue("Referer", referer))
			}
		})
		return err
	}

	_, err := owner.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("shared")})
	require.NoError(t, err)
	require.True(t, refused(put("a", "")), "the member holds nothing of its own")

	_, err = owner.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String("shared"), Policy: aws.String(`{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::acme:root"},"Action":["s3:PutObject","s3:PutObjectTagging","s3:GetObject"],"Resource":"arn:aws:s3:::shared/*"},
		{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::acme:root"},"Action":"s3:ListBucket","Resource":"arn:aws:s3:::shared","Condition":{"StringLike":{"s3:prefix":"public/*"}}},
		{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam::acme:root"},"Action":["s3:PutObject","s3:PutObjectTagging"],"Resource":"arn:aws:s3:::shared/*","Condition":{"StringEquals":{"s3:RequestObjectTag/security":"secret"}}},
		{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam::acme:root"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::shared/*","Condition":{"StringNotLikeIfExists":{"aws:Referer":"https://app.example/*"}}}
	]}`)})
	require.NoError(t, err, "a policy naming the tenant's account, tags, a prefix and the Referer")

	assert.NoError(t, put("a", ""), "the tenant's account is allowed")
	assert.True(t, refused(put("b", "security=secret")), "a write tagged secret")
	assert.NoError(t, put("c", "security=public"))
	assert.True(t, refused(tag("secret")), "PutObjectTagging of the tag, read from its body")
	assert.NoError(t, tag("public"))
	assert.NoError(t, list(aws.String("public/")))
	assert.True(t, refused(list(aws.String("private/"))), "another prefix")
	assert.True(t, refused(list(nil)), "no prefix")
	assert.True(t, refused(get("")), "no Referer: IfExists holds, as AWS documents")
	assert.NoError(t, get("https://app.example/page"))
	assert.True(t, refused(get("https://evil.example/")), "another Referer")
}

// A resource of wildcards is the policy's own bucket and its objects, never
// another bucket's, and the policy read back serves another bucket the same:
// what the ceph tests of another bucket do.
func TestAWildcardResourceIsOnlyThePolicysOwnBucket(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "tenant-acme", Name: "acme", Status: auth.TenantStatusActive}))
	owner := userSDKClient(t, s, "acme-owner", "tenant-acme", auth.RoleTenantAdmin)
	member := userSDKClient(t, s, "acme-member", "tenant-acme", "")
	reads := func(bucketName string) (listErr, getErr error) {
		_, listErr = member.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucketName)})
		_, getErr = member.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucketName), Key: aws.String("k")})
		return listErr, getErr
	}
	for _, name := range []string{"photos", "videos"} {
		_, err := owner.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(name)})
		require.NoError(t, err)
		_, err = owner.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(name), Key: aws.String("k"), Body: strings.NewReader("x")})
		require.NoError(t, err)
	}

	_, err := owner.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String("photos"), Policy: aws.String(`{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::acme:root"},"Action":["s3:ListBucket","s3:GetObject"],"Resource":["arn:aws:s3:::*","arn:aws:s3:::*/*"]}]}`)})
	require.NoError(t, err, "a resource of wildcards covering the bucket")

	listErr, getErr := reads("photos")
	assert.NoError(t, listErr)
	assert.NoError(t, getErr)
	listErr, getErr = reads("videos")
	assert.Error(t, listErr, "another bucket is not the policy's")
	assert.Error(t, getErr, "another bucket is not the policy's")

	got, err := owner.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: aws.String("photos")})
	require.NoError(t, err)
	_, err = owner.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String("videos"), Policy: got.Policy})
	require.NoError(t, err)
	listErr, getErr = reads("videos")
	assert.NoError(t, listErr)
	assert.NoError(t, getErr)
}

// The tags an object has, a copy's source and the encryption asked for decide
// through every middleware; a multipart upload is decided whole with the
// headers of its creation, which clients send only then.
func TestAPolicyTestsTheObjectTheCopyAndTheEncryption(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "tenant-acme", Name: "acme", Status: auth.TenantStatusActive}))
	owner := userSDKClient(t, s, "acme-owner", "tenant-acme", auth.RoleTenantAdmin)
	member := userSDKClient(t, s, "acme-member", "tenant-acme", "")
	name := aws.String("shared")
	refused := func(err error) bool {
		var apiErr interface{ ErrorCode() string }
		return err != nil && assert.ErrorAs(t, err, &apiErr) && apiErr.ErrorCode() == "AccessDenied"
	}
	_, err := owner.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: name})
	require.NoError(t, err)
	for key, tagging := range map[string]string{"open": "security=public", "closed": "security=secret", "public/a": ""} {
		in := &s3.PutObjectInput{Bucket: name, Key: aws.String(key), Body: strings.NewReader("x")}
		if tagging != "" {
			in.Tagging = aws.String(tagging)
		}
		_, err := owner.PutObject(ctx, in)
		require.NoError(t, err)
	}
	_, err = owner.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: name, Policy: aws.String(`{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::acme:root"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::shared/*","Condition":{"StringEquals":{"s3:ExistingObjectTag/security":"public"}}},
		{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::acme:root"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::shared/public/*"},
		{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::acme:root"},"Action":"s3:PutObject","Resource":"arn:aws:s3:::shared/*"},
		{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam::acme:root"},"Action":"s3:PutObject","Resource":"arn:aws:s3:::shared/copies/*","Condition":{"StringNotLike":{"s3:x-amz-copy-source":"shared/public/*"}}},
		{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam::acme:root"},"Action":"s3:PutObject","Resource":"arn:aws:s3:::shared/sealed/*","Condition":{"Null":{"s3:x-amz-server-side-encryption":"true"}}},
		{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam::acme:root"},"Action":"s3:PutObject","Resource":"arn:aws:s3:::shared/cold/*","Condition":{"StringNotEquals":{"s3:x-amz-storage-class":"GLACIER"}}},
		{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam::acme:root"},"Action":"s3:PutObject","Resource":"arn:aws:s3:::shared/*","Condition":{"Null":{"s3:x-amz-server-side-encryption-customer-algorithm":"false"}}}
	]}`)})
	require.NoError(t, err)

	get := func(key string) error {
		_, err := member.GetObject(ctx, &s3.GetObjectInput{Bucket: name, Key: aws.String(key)})
		return err
	}
	assert.NoError(t, get("open"))
	assert.True(t, refused(get("closed")))
	assert.True(t, refused(get("missing")), "an object that is not there has no tag")

	copyFrom := func(source string) error {
		_, err := member.CopyObject(ctx, &s3.CopyObjectInput{Bucket: name, Key: aws.String("copies/x"), CopySource: aws.String("shared/" + source)})
		return err
	}
	assert.NoError(t, copyFrom("public/a"))
	assert.True(t, refused(copyFrom("open")), "a source it may read, not one it may copy from")

	put := func(sse types.ServerSideEncryption) error {
		_, err := member.PutObject(ctx, &s3.PutObjectInput{Bucket: name, Key: aws.String("sealed/x"), Body: strings.NewReader("x"), ServerSideEncryption: sse})
		return err
	}
	assert.True(t, refused(put("")))
	assert.NoError(t, put(types.ServerSideEncryptionAes256))

	_, err = member.PutObject(ctx, &s3.PutObjectInput{Bucket: name, Key: aws.String("cold/x"), Body: strings.NewReader("x")})
	assert.True(t, refused(err))
	_, err = member.PutObject(ctx, &s3.PutObjectInput{Bucket: name, Key: aws.String("cold/x"), Body: strings.NewReader("x"), StorageClass: types.StorageClassGlacier})
	assert.NoError(t, err)

	_, err = member.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: name, Key: aws.String("sealed/m")})
	assert.True(t, refused(err))
	up, err := member.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: name, Key: aws.String("sealed/m"), ServerSideEncryption: types.ServerSideEncryptionAes256})
	require.NoError(t, err)
	part, err := member.UploadPart(ctx, &s3.UploadPartInput{Bucket: name, Key: aws.String("sealed/m"), UploadId: up.UploadId, PartNumber: aws.Int32(1), Body: strings.NewReader("x")})
	require.NoError(t, err)
	_, err = member.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: name, Key: aws.String("sealed/m"), UploadId: up.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: part.ETag}}}})
	require.NoError(t, err)
}
