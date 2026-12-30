package server

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The WRITE of a bucket's ACL to everyone creates objects, as in AWS: replacing
// or deleting one is for its owner's tenant, or takes a bucket policy.
func TestAPublicWriteACLOnlyCreatesObjects(t *testing.T) {
	m := newMultipartTenants(t)
	m.bucket("inbox", types.ObjectOwnershipObjectWriter, "")
	name := aws.String("inbox")
	_, err := m.owner.PutBucketAcl(m.ctx, &s3.PutBucketAclInput{Bucket: name, ACL: types.BucketCannedACLPublicReadWrite})
	require.NoError(t, err)
	put := func(c *s3.Client, key, body string) error {
		_, err := c.PutObject(m.ctx, &s3.PutObjectInput{Bucket: name, Key: aws.String(key), Body: strings.NewReader(body)})
		return err
	}
	remove := func(c *s3.Client, key string) error {
		_, err := c.DeleteObject(m.ctx, &s3.DeleteObjectInput{Bucket: name, Key: aws.String(key)})
		return err
	}
	size := func(key string) int64 {
		out, err := m.owner.HeadObject(m.ctx, &s3.HeadObjectInput{Bucket: name, Key: aws.String(key)})
		require.NoError(t, err, key)
		return aws.ToInt64(out.ContentLength)
	}
	anonymous := func(method, key string) int {
		req := httptest.NewRequest(method, "/inbox/"+key, strings.NewReader("anon"))
		req.Header.Set("User-Agent", "aws-sdk-go")
		w := httptest.NewRecorder()
		m.s.httpServer.Handler.ServeHTTP(w, req)
		return w.Code
	}
	require.NoError(t, put(m.owner, "mine", "x"))

	assert.NoError(t, put(m.outsider, "new", "xx"))
	assert.Equal(t, http.StatusOK, anonymous(http.MethodPut, "anon"))
	assert.True(t, m.refused(put(m.outsider, "mine", "xx")), "replaces an object")
	assert.Equal(t, http.StatusForbidden, anonymous(http.MethodPut, "mine"))
	assert.True(t, m.refused(remove(m.outsider, "mine")), "deletes an object")
	assert.Equal(t, http.StatusForbidden, anonymous(http.MethodDelete, "mine"))
	_, err = m.outsider.CopyObject(m.ctx, &s3.CopyObjectInput{Bucket: name, Key: aws.String("mine"), CopySource: aws.String("inbox/new")})
	assert.True(t, m.refused(err), "copies over an object")
	assert.EqualValues(t, 1, size("mine"))
	assert.True(t, m.refused(put(m.stranger, "other", "x")), "a user with no permission of its own")

	// The bucket's own tenant is the owner of its objects.
	assert.NoError(t, put(m.member, "new", "xxx"))
	assert.NoError(t, remove(m.member, "new"))

	// An upload in parts whose key somebody creates meanwhile.
	id, err := m.create(m.outsider, "inbox", "parts")
	require.NoError(t, err)
	part, err := m.outsider.UploadPart(m.ctx, &s3.UploadPartInput{Bucket: name, Key: aws.String("parts"), UploadId: aws.String(id), PartNumber: aws.Int32(1), Body: strings.NewReader("data")})
	require.NoError(t, err)
	complete := func() error {
		_, err := m.outsider.CompleteMultipartUpload(m.ctx, &s3.CompleteMultipartUploadInput{Bucket: name, Key: aws.String("parts"), UploadId: aws.String(id),
			MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: part.ETag}}}})
		return err
	}
	require.NoError(t, put(m.owner, "parts", "x"))
	assert.True(t, m.refused(complete()), "completes over an object")
	assert.EqualValues(t, 1, size("parts"))
	require.NoError(t, remove(m.owner, "parts"))
	require.NoError(t, complete())
	assert.NoError(t, complete(), "a completion sent again is answered as the first")
	assert.EqualValues(t, 4, size("parts"))

	// A policy to everyone opens it whole.
	_, err = m.owner.PutBucketPolicy(m.ctx, &s3.PutBucketPolicyInput{Bucket: name, Policy: aws.String(
		`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":["s3:PutObject","s3:DeleteObject"],"Resource":"arn:aws:s3:::inbox/*"}]}`)})
	require.NoError(t, err)
	assert.NoError(t, put(m.outsider, "mine", "xx"))
	assert.Equal(t, http.StatusOK, anonymous(http.MethodPut, "mine"))
	assert.NoError(t, remove(m.outsider, "mine"))
}

// An object created while an upload allowed only to create it is under way
// stays: the write decides it again as it stores.
func TestAPublicWriteACLReplacesNothingCreatedMeanwhile(t *testing.T) {
	m := newMultipartTenants(t)
	m.bucket("inbox", types.ObjectOwnershipObjectWriter, "")
	_, err := m.owner.PutBucketAcl(m.ctx, &s3.PutBucketAclInput{Bucket: aws.String("inbox"), ACL: types.BucketCannedACLPublicReadWrite})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPut, "/inbox/late", &createsOnRead{Reader: strings.NewReader("anonymous"), create: func() {
		_, err := m.owner.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String("inbox"), Key: aws.String("late"), Body: strings.NewReader("x")})
		require.NoError(t, err)
	}})
	req.Header.Set("User-Agent", "aws-sdk-go")
	w := httptest.NewRecorder()
	m.s.httpServer.Handler.ServeHTTP(w, req)
	assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	out, err := m.owner.HeadObject(m.ctx, &s3.HeadObjectInput{Bucket: aws.String("inbox"), Key: aws.String("late")})
	require.NoError(t, err)
	assert.EqualValues(t, 1, aws.ToInt64(out.ContentLength))
}

// With the ID of an upload finished already, no write replaces the object.
func TestAFinishedUploadsIDReplacesNothing(t *testing.T) {
	m := newMultipartTenants(t)
	m.bucket("inbox", types.ObjectOwnershipObjectWriter, "")
	name, key := aws.String("inbox"), aws.String("k")
	_, err := m.owner.PutBucketAcl(m.ctx, &s3.PutBucketAclInput{Bucket: name, ACL: types.BucketCannedACLPublicReadWrite})
	require.NoError(t, err)
	id, err := m.create(m.outsider, "inbox", "k")
	require.NoError(t, err)
	_, err = m.outsider.AbortMultipartUpload(m.ctx, &s3.AbortMultipartUploadInput{Bucket: name, Key: key, UploadId: aws.String(id)})
	require.NoError(t, err)
	for _, k := range []string{"k", "source"} {
		_, err = m.owner.PutObject(m.ctx, &s3.PutObjectInput{Bucket: name, Key: aws.String(k), Body: strings.NewReader("x" + k), ACL: types.ObjectCannedACLPublicRead})
		require.NoError(t, err)
	}

	var form bytes.Buffer
	fields := multipart.NewWriter(&form)
	require.NoError(t, fields.WriteField("key", "k"))
	file, err := fields.CreateFormFile("file", "f")
	require.NoError(t, err)
	_, err = file.Write([]byte("anonymous"))
	require.NoError(t, err)
	require.NoError(t, fields.Close())

	for _, c := range []struct {
		name, method, path, body string
		header                   map[string]string
	}{
		{"an upload", http.MethodPut, "/inbox/k", "anonymous", nil},
		{"a copy", http.MethodPut, "/inbox/k", "", map[string]string{"x-amz-copy-source": "/inbox/source"}},
		{"a form", http.MethodPost, "/inbox", form.String(), map[string]string{"Content-Type": fields.FormDataContentType()}},
	} {
		req := httptest.NewRequest(c.method, c.path+"?uploadId="+id, strings.NewReader(c.body))
		req.Header.Set("User-Agent", "aws-sdk-go")
		for k, v := range c.header {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		m.s.httpServer.Handler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code, "%s: %s", c.name, w.Body.String())
		out, err := m.owner.HeadObject(m.ctx, &s3.HeadObjectInput{Bucket: name, Key: key})
		require.NoError(t, err)
		assert.EqualValues(t, 2, aws.ToInt64(out.ContentLength), c.name)
	}
}

type createsOnRead struct {
	*strings.Reader
	create func()
}

func (c *createsOnRead) Read(p []byte) (int, error) {
	if c.create != nil {
		c.create()
		c.create = nil
	}
	return c.Reader.Read(p)
}

// What the owner grants everyone on tags and ACLs, by a policy, or by READ_ACP
// and WRITE_ACP, is everyone's: a request without credentials and a user of
// another tenant alike. Being public for reading or writing grants neither, and
// naming a tenant opens nothing.
func TestTagsAndACLsAreOnlyWhatTheOwnerGrantsEveryone(t *testing.T) {
	m := newMultipartTenants(t)
	m.bucket("shown", types.ObjectOwnershipObjectWriter, "")
	name, key := aws.String("shown"), aws.String("k")
	_, err := m.owner.PutObject(m.ctx, &s3.PutObjectInput{Bucket: name, Key: key, Body: strings.NewReader("x"), Tagging: aws.String("a=1")})
	require.NoError(t, err)
	allow := func(principal, action string) {
		_, err := m.owner.PutBucketPolicy(m.ctx, &s3.PutBucketPolicyInput{Bucket: name, Policy: aws.String(
			`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":` + principal + `,"Action":"` + action + `","Resource":["arn:aws:s3:::shown","arn:aws:s3:::shown/*"]}]}`)})
		require.NoError(t, err)
	}
	tags := &types.Tagging{TagSet: []types.Tag{{Key: aws.String("b"), Value: aws.String("2")}}}
	actions := []string{"s3:GetObjectTagging", "s3:PutObjectTagging", "s3:DeleteObjectTagging", "s3:GetObjectAcl", "s3:PutObjectAcl", "s3:GetBucketAcl", "s3:PutBucketAcl"}
	may := func(c *s3.Client) (granted []string) {
		for i, call := range []func() error{
			func() error {
				_, err := c.GetObjectTagging(m.ctx, &s3.GetObjectTaggingInput{Bucket: name, Key: key})
				return err
			},
			func() error {
				_, err := c.PutObjectTagging(m.ctx, &s3.PutObjectTaggingInput{Bucket: name, Key: key, Tagging: tags})
				return err
			},
			func() error {
				_, err := c.DeleteObjectTagging(m.ctx, &s3.DeleteObjectTaggingInput{Bucket: name, Key: key})
				return err
			},
			func() error {
				_, err := c.GetObjectAcl(m.ctx, &s3.GetObjectAclInput{Bucket: name, Key: key})
				return err
			},
			func() error {
				_, err := c.PutObjectAcl(m.ctx, &s3.PutObjectAclInput{Bucket: name, Key: key, ACL: types.ObjectCannedACLPrivate})
				return err
			},
			func() error { _, err := c.GetBucketAcl(m.ctx, &s3.GetBucketAclInput{Bucket: name}); return err },
			func() error {
				_, err := c.PutBucketAcl(m.ctx, &s3.PutBucketAclInput{Bucket: name, ACL: types.BucketCannedACLPrivate})
				return err
			},
		} {
			if err := call(); err == nil {
				granted = append(granted, actions[i])
			} else {
				assert.True(t, m.refused(err), actions[i])
			}
		}
		return granted
	}
	mayAnonymous := func() (granted []string) {
		for i, call := range [][3]string{{"GET", "/shown/k?tagging"}, {"PUT", "/shown/k?tagging", `<Tagging><TagSet><Tag><Key>b</Key><Value>2</Value></Tag></TagSet></Tagging>`},
			{"DELETE", "/shown/k?tagging"}, {"GET", "/shown/k?acl"}, {"PUT", "/shown/k?acl"}, {"GET", "/shown?acl"}, {"PUT", "/shown?acl"}} {
			req := httptest.NewRequest(call[0], call[1], strings.NewReader(call[2]))
			req.Header.Set("User-Agent", "aws-sdk-go") // else it is a browser's, sent to the console
			if call[0] == "PUT" && strings.HasSuffix(call[1], "acl") {
				req.Header.Set("x-amz-acl", "private")
			}
			w := httptest.NewRecorder()
			m.s.httpServer.Handler.ServeHTTP(w, req)
			if w.Code < 300 {
				granted = append(granted, actions[i])
			} else {
				assert.Equal(t, http.StatusForbidden, w.Code, actions[i])
			}
		}
		return granted
	}
	block := func(on bool) {
		_, err := m.owner.PutPublicAccessBlock(m.ctx, &s3.PutPublicAccessBlockInput{Bucket: name, PublicAccessBlockConfiguration: &types.PublicAccessBlockConfiguration{
			RestrictPublicBuckets: aws.Bool(on), IgnorePublicAcls: aws.Bool(on)}})
		require.NoError(t, err)
	}

	// Public for reading and writing, by ACL: neither its tags nor its ACL.
	_, err = m.owner.PutBucketAcl(m.ctx, &s3.PutBucketAclInput{Bucket: name, ACL: types.BucketCannedACLPublicReadWrite})
	require.NoError(t, err)
	_, err = m.owner.PutObjectAcl(m.ctx, &s3.PutObjectAclInput{Bucket: name, Key: key, ACL: types.ObjectCannedACLPublicRead})
	require.NoError(t, err)
	assert.Empty(t, mayAnonymous(), "public-read-write")
	assert.Empty(t, may(m.outsider), "public-read-write")

	for _, action := range actions {
		allow(`"*"`, action)
		assert.Equal(t, []string{action}, mayAnonymous(), action)
		assert.Equal(t, []string{action}, may(m.outsider), action)
		assert.Empty(t, may(m.stranger), "a user with no permission of its own")
	}
	allow(`"*"`, "s3:*")
	block(true)
	assert.Empty(t, mayAnonymous(), "Block Public Access")
	assert.Empty(t, may(m.outsider), "Block Public Access")
	block(false)
	allow(`{"AWS":"arn:aws:iam::beta:root"}`, "s3:*")
	assert.Empty(t, may(m.outsider), "a policy naming its tenant")
	assert.Empty(t, mayAnonymous())
	_, err = m.owner.DeleteBucketPolicy(m.ctx, &s3.DeleteBucketPolicyInput{Bucket: name})
	require.NoError(t, err)

	// By ACL: READ_ACP reads the ACL it is in, WRITE_ACP writes it, no tags.
	everyone := &types.Grantee{Type: types.TypeGroup, URI: aws.String("http://acs.amazonaws.com/groups/global/AllUsers")}
	for permission, want := range map[types.Permission][]string{types.PermissionReadAcp: {"s3:GetObjectAcl", "s3:GetBucketAcl"}, types.PermissionWriteAcp: {"s3:PutObjectAcl", "s3:PutBucketAcl"}} {
		give := func() {
			policy := &types.AccessControlPolicy{Owner: &types.Owner{ID: aws.String("acme-owner")}, Grants: []types.Grant{{Grantee: everyone, Permission: permission}}}
			_, err := m.owner.PutObjectAcl(m.ctx, &s3.PutObjectAclInput{Bucket: name, Key: key, AccessControlPolicy: policy})
			require.NoError(t, err)
			_, err = m.owner.PutBucketAcl(m.ctx, &s3.PutBucketAclInput{Bucket: name, AccessControlPolicy: policy})
			require.NoError(t, err)
		}
		give()
		assert.Equal(t, want, mayAnonymous(), permission)
		give()
		assert.Equal(t, want, may(m.outsider), permission)
	}
	named := &types.AccessControlPolicy{Owner: &types.Owner{ID: aws.String("acme-owner")}, Grants: []types.Grant{{Permission: types.PermissionFullControl,
		Grantee: &types.Grantee{Type: types.TypeCanonicalUser, ID: aws.String("beta-admin")}}}}
	_, err = m.owner.PutObjectAcl(m.ctx, &s3.PutObjectAclInput{Bucket: name, Key: key, AccessControlPolicy: named})
	require.NoError(t, err)
	_, err = m.owner.PutBucketAcl(m.ctx, &s3.PutBucketAclInput{Bucket: name, AccessControlPolicy: named})
	require.NoError(t, err)
	assert.Empty(t, may(m.outsider), "an ACL naming a user of another tenant")
}
