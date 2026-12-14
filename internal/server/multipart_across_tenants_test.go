package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// multipartTenants: acme owns the buckets; beta is the other account.
type multipartTenants struct {
	t                                          *testing.T
	s                                          *Server
	owner, member, outsider, partner, stranger *s3.Client
	ctx                                        context.Context
}

func newMultipartTenants(t *testing.T) *multipartTenants {
	s := newClusterTestNode(t)
	ctx := context.Background()
	for _, tn := range []*auth.Tenant{{ID: "tenant-acme", Name: "acme"}, {ID: "tenant-beta", Name: "beta"}} {
		tn.Status = auth.TenantStatusActive
		require.NoError(t, s.authManager.CreateTenant(ctx, tn))
	}
	return &multipartTenants{t: t, s: s, ctx: ctx,
		owner:    userSDKClient(t, s, "acme-owner", "tenant-acme", auth.RoleTenantAdmin),
		member:   userSDKClient(t, s, "acme-member", "tenant-acme", ""),
		outsider: userSDKClient(t, s, "beta-admin", "tenant-beta", auth.RoleTenantAdmin),
		partner:  userSDKClient(t, s, "beta-partner", "tenant-beta", auth.RoleTenantAdmin),
		stranger: userSDKClient(t, s, "beta-member", "tenant-beta", ""),
	}
}

func (m *multipartTenants) refused(err error) bool {
	var apiErr interface{ ErrorCode() string }
	return err != nil && assert.ErrorAs(m.t, err, &apiErr) && apiErr.ErrorCode() == "AccessDenied"
}

func (m *multipartTenants) bucket(name string, ownership types.ObjectOwnership, statements string) {
	_, err := m.owner.CreateBucket(m.ctx, &s3.CreateBucketInput{Bucket: aws.String(name), ObjectOwnership: ownership})
	require.NoError(m.t, err)
	_, err = m.owner.DeletePublicAccessBlock(m.ctx, &s3.DeletePublicAccessBlockInput{Bucket: aws.String(name)})
	require.NoError(m.t, err)
	if statements != "" {
		_, err = m.owner.PutBucketPolicy(m.ctx, &s3.PutBucketPolicyInput{Bucket: aws.String(name),
			Policy: aws.String(`{"Version":"2012-10-17","Statement":[` + statements + `]}`)})
		require.NoError(m.t, err)
	}
}

func (m *multipartTenants) create(c *s3.Client, bucketName, key string) (string, error) {
	out, err := c.CreateMultipartUpload(m.ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(bucketName), Key: aws.String(key)})
	if err != nil {
		return "", err
	}
	return aws.ToString(out.UploadId), nil
}

func (m *multipartTenants) abort(c *s3.Client, bucketName, key, id string) error {
	_, err := c.AbortMultipartUpload(m.ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(bucketName), Key: aws.String(key), UploadId: aws.String(id)})
	return err
}

func (m *multipartTenants) listParts(c *s3.Client, bucketName, key, id string) (*s3.ListPartsOutput, error) {
	return c.ListParts(m.ctx, &s3.ListPartsInput{Bucket: aws.String(bucketName), Key: aws.String(key), UploadId: aws.String(id)})
}

func (m *multipartTenants) anonymous(method, target string) int {
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set("User-Agent", "aws-cli/2 (unsigned)")
	w := httptest.NewRecorder()
	m.s.httpServer.Handler.ServeHTTP(w, req)
	return w.Code
}

// Multipart writes are PutObject's, never anonymous.
func TestAnotherTenantWritesInPartsWhereItMayPutObject(t *testing.T) {
	m := newMultipartTenants(t)
	m.bucket("drop", "", `{"Effect":"Allow","Principal":"*","Action":"s3:PutObject","Resource":"arn:aws:s3:::drop/*"}`)

	assert.Equal(t, http.StatusForbidden, m.anonymous(http.MethodPost, "/drop/anon?uploads"), "an anonymous user starts no upload")

	id, err := m.create(m.outsider, "drop", "big")
	require.NoError(t, err)
	part, err := m.outsider.UploadPart(m.ctx, &s3.UploadPartInput{Bucket: aws.String("drop"), Key: aws.String("big"),
		UploadId: aws.String(id), PartNumber: aws.Int32(1), Body: strings.NewReader("data")})
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, m.anonymous(http.MethodPut, "/drop/big?partNumber=2&uploadId="+id), "an anonymous user adds no part")
	_, err = m.outsider.CompleteMultipartUpload(m.ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("drop"), Key: aws.String("big"), UploadId: aws.String(id),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: part.ETag}}}})
	require.NoError(t, err)
	_, err = m.owner.HeadObject(m.ctx, &s3.HeadObjectInput{Bucket: aws.String("drop"), Key: aws.String("big")})
	assert.NoError(t, err)

	_, err = m.create(m.stranger, "drop", "x")
	assert.True(t, m.refused(err), "another tenant's user without a permission of its own")
	_, err = m.create(m.outsider, "drop", "")
	assert.Error(t, err)
}

// Abort and ListParts: the initiator, its account with the permission, the bucket owner.
func TestAnUploadIsItsInitiators(t *testing.T) {
	m := newMultipartTenants(t)
	m.bucket("drop", "", `{"Effect":"Allow","Principal":"*","Action":"s3:PutObject","Resource":"arn:aws:s3:::drop/*"}`)

	ownersUpload, err := m.create(m.owner, "drop", "o")
	require.NoError(t, err)
	outsidersUpload, err := m.create(m.outsider, "drop", "p")
	require.NoError(t, err)
	membersUpload, err := m.create(m.member, "drop", "m")
	require.NoError(t, err, "the member writes by the policy to everyone")

	_, err = m.listParts(m.outsider, "drop", "o", ownersUpload)
	assert.True(t, m.refused(err), "another tenant's upload")
	assert.True(t, m.refused(m.abort(m.outsider, "drop", "o", ownersUpload)), "another tenant's upload")
	assert.True(t, m.refused(m.abort(m.member, "drop", "o", ownersUpload)), "another user's upload, without a permission")
	assert.True(t, m.refused(m.abort(m.partner, "drop", "m", membersUpload)), "an upload of another tenant")
	assert.True(t, m.refused(m.abort(m.stranger, "drop", "p", outsidersUpload)), "its tenant's upload, without a permission")

	parts, err := m.listParts(m.member, "drop", "m", membersUpload)
	require.NoError(t, err, "its own upload, without a permission")
	assert.Equal(t, "arn:aws:iam:::user/acme-member", aws.ToString(parts.Initiator.ID))
	parts, err = m.listParts(m.partner, "drop", "p", outsidersUpload)
	require.NoError(t, err, "an upload of its tenant, with the permission")
	assert.Equal(t, "arn:aws:iam:::user/beta-admin", aws.ToString(parts.Initiator.ID))

	listed, err := m.owner.ListMultipartUploads(m.ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String("drop")})
	require.NoError(t, err)
	initiators := map[string]string{}
	for _, u := range listed.Uploads {
		initiators[aws.ToString(u.UploadId)] = aws.ToString(u.Initiator.ID)
	}
	assert.Equal(t, map[string]string{ownersUpload: "arn:aws:iam:::user/acme-owner",
		outsidersUpload: "arn:aws:iam:::user/beta-admin", membersUpload: "arn:aws:iam:::user/acme-member"}, initiators)
	_, err = m.outsider.ListMultipartUploads(m.ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String("drop")})
	assert.True(t, m.refused(err), "nothing public lists the uploads")

	assert.NoError(t, m.abort(m.member, "drop", "m", membersUpload), "its own upload, without a permission")
	assert.NoError(t, m.abort(m.outsider, "drop", "p", outsidersUpload), "its own upload")
	assert.NoError(t, m.abort(m.owner, "drop", "o", ownersUpload), "the bucket's owner")
	otherUpload, err := m.create(m.outsider, "drop", "q")
	require.NoError(t, err)
	assert.NoError(t, m.abort(m.owner, "drop", "q", otherUpload), "the bucket's owner, of another tenant's upload")
}

// Public READ lists uploads; a copy reads its source as a GET.
func TestWhatIsPublicListsUploadsAndIsCopied(t *testing.T) {
	m := newMultipartTenants(t)
	m.bucket("shelf", types.ObjectOwnershipObjectWriter, "")
	_, err := m.create(m.owner, "shelf", "k")
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, m.anonymous(http.MethodGet, "/shelf?uploads"))
	_, err = m.owner.PutBucketAcl(m.ctx, &s3.PutBucketAclInput{Bucket: aws.String("shelf"), ACL: types.BucketCannedACLPublicRead})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, m.anonymous(http.MethodGet, "/shelf?uploads"), "a public READ")
	_, err = m.outsider.ListMultipartUploads(m.ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String("shelf")})
	assert.NoError(t, err, "a public READ")

	m.bucket("open", "", `{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::open/pub"}`)
	for _, key := range []string{"pub", "priv"} {
		_, err = m.owner.PutObject(m.ctx, &s3.PutObjectInput{Bucket: aws.String("open"), Key: aws.String(key), Body: strings.NewReader("x")})
		require.NoError(t, err)
	}
	_, err = m.outsider.CreateBucket(m.ctx, &s3.CreateBucketInput{Bucket: aws.String("beta-box")})
	require.NoError(t, err)
	copyFrom := func(c *s3.Client, source string) error {
		_, err := c.CopyObject(m.ctx, &s3.CopyObjectInput{Bucket: aws.String("beta-box"), Key: aws.String("copy"), CopySource: aws.String(source)})
		return err
	}
	assert.NoError(t, copyFrom(m.outsider, "open/pub"), "a public object")
	assert.True(t, m.refused(copyFrom(m.outsider, "open/priv")), "a private object")
	_, err = m.owner.PutObject(m.ctx, &s3.PutObjectInput{Bucket: aws.String("shelf"), Key: aws.String("acl-pub"),
		ACL: types.ObjectCannedACLPublicRead, Body: strings.NewReader("x")})
	require.NoError(t, err)
	assert.NoError(t, copyFrom(m.outsider, "shelf/acl-pub"), "an object of public-read ACL")
	id, err := m.create(m.outsider, "beta-box", "parts")
	require.NoError(t, err)
	_, err = m.outsider.UploadPartCopy(m.ctx, &s3.UploadPartCopyInput{Bucket: aws.String("beta-box"), Key: aws.String("parts"),
		UploadId: aws.String(id), PartNumber: aws.Int32(1), CopySource: aws.String("open/pub")})
	assert.NoError(t, err, "a part of a public object")
	_, err = m.outsider.UploadPartCopy(m.ctx, &s3.UploadPartCopyInput{Bucket: aws.String("beta-box"), Key: aws.String("parts"),
		UploadId: aws.String(id), PartNumber: aws.Int32(2), CopySource: aws.String("open/priv")})
	assert.True(t, m.refused(err), "a part of a private object")
}
