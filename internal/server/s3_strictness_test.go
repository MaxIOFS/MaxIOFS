package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/inventory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (m *multipartTenants) put(bucketName, key, body string) *s3.PutObjectOutput {
	out, err := m.owner.PutObject(m.ctx, &s3.PutObjectInput{Bucket: aws.String(bucketName), Key: aws.String(key), Body: strings.NewReader(body)})
	require.NoError(m.t, err)
	return out
}

func (m *multipartTenants) versioned(bucketName string, status types.BucketVersioningStatus) {
	_, err := m.owner.PutBucketVersioning(m.ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucketName),
		VersioningConfiguration: &types.VersioningConfiguration{Status: status}})
	require.NoError(m.t, err)
}

func (m *multipartTenants) exists(bucketName, key string) bool {
	_, err := m.owner.HeadObject(m.ctx, &s3.HeadObjectInput{Bucket: aws.String(bucketName), Key: aws.String(key)})
	return err == nil
}

// codeOf is the S3 error code of err, "" of none.
func codeOf(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		return ""
	}
	return errorCode(t, err)
}

// A share serves its object whatever the bucket and the key are named.
func TestASharedObjectIsServedByAnyName(t *testing.T) {
	m := newMultipartTenants(t)
	for _, bucketName := range []string{"docs-bucket", "tenant-docs"} {
		m.bucket(bucketName, "", "")
		for _, key := range []string{"plain.txt", "dir/plain.txt", "50%.txt", "a%41.txt"} {
			m.put(bucketName, key, "data")
			target := "/" + bucketName + "/" + auth.URIEncode(key)
			assert.Equal(t, http.StatusForbidden, m.anonymous(http.MethodGet, target), "%s, not shared", target)
			_, err := m.s.shareManager.CreateShare(m.ctx, bucketName, key, "tenant-acme", "AK", "SK", "acme-owner", nil)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, m.anonymous(http.MethodGet, target), target)
		}
	}
}

// An aws-chunked body cut short, or not as long as it says, stores nothing.
func TestAnIncompleteChunkedBodyIsRefused(t *testing.T) {
	m := newMultipartTenants(t)
	m.bucket("open-bucket", "", `{"Effect":"Allow","Principal":"*","Action":"s3:PutObject","Resource":"arn:aws:s3:::open-bucket/*"}`)
	for name, c := range map[string]struct {
		body, length string
		status       int
	}{
		"whole":            {"4\r\nabcd\r\n0\r\n\r\n", "4", http.StatusOK},
		"no-length":        {"4\r\nabcd\r\n0\r\n\r\n", "", http.StatusOK},
		"empty":            {"0\r\n\r\n", "0", http.StatusOK},
		"no-last-chunk":    {"4\r\nabcd\r\n", "4", http.StatusBadRequest},
		"no-chunk-end":     {"4\r\nabcd", "4", http.StatusBadRequest},
		"cut-in-a-chunk":   {"4\r\nab", "4", http.StatusBadRequest},
		"cut-in-a-header":  {"4\r\nabcd\r\n0", "4", http.StatusBadRequest},
		"shorter-than-say": {"4\r\nabcd\r\n0\r\n\r\n", "10", http.StatusBadRequest},
		"longer-than-say":  {"4\r\nabcd\r\n0\r\n\r\n", "3", http.StatusBadRequest},
	} {
		req := httptest.NewRequest(http.MethodPut, "/open-bucket/"+name, strings.NewReader(c.body))
		req.Header.Set("User-Agent", "aws-sdk-go")
		req.Header.Set("Content-Encoding", "aws-chunked")
		req.Header.Set("X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER")
		if c.length != "" {
			req.Header.Set("X-Amz-Decoded-Content-Length", c.length)
		}
		w := httptest.NewRecorder()
		m.s.httpServer.Handler.ServeHTTP(w, req)
		assert.Equal(t, c.status, w.Code, "%s: %s", name, w.Body.String())
		assert.Equal(t, c.status == http.StatusOK, m.exists("open-bucket", name), name)
		if c.status != http.StatusOK {
			assert.Contains(t, w.Body.String(), "<Code>IncompleteBody</Code>", name)
		}
	}
}

// If-Match holds a delete to the object as the client knows it.
func TestADeleteHoldsToItsIfMatch(t *testing.T) {
	m := newMultipartTenants(t)
	for name, status := range map[string]types.BucketVersioningStatus{
		"unversioned-b": "", "enabled-b": types.BucketVersioningStatusEnabled, "suspended-b": types.BucketVersioningStatusSuspended,
	} {
		m.bucket(name, "", "")
		if status != "" {
			m.versioned(name, status)
		}
		del := func(key, ifMatch string) string {
			_, err := m.owner.DeleteObject(m.ctx, &s3.DeleteObjectInput{Bucket: aws.String(name), Key: aws.String(key), IfMatch: aws.String(ifMatch)})
			return codeOf(t, err)
		}
		etag := aws.ToString(m.put(name, "k", "one").ETag)
		assert.Equal(t, "PreconditionFailed", del("k", `"nope"`), name)
		assert.True(t, m.exists(name, "k"), name)
		assert.Equal(t, "", del("k", etag), name)
		assert.False(t, m.exists(name, "k"), name)
		m.put(name, "k", "two")
		assert.Equal(t, "", del("k", "*"), name)
		assert.False(t, m.exists(name, "k"), name)
		assert.Equal(t, "NoSuchKey", del("never", "*"), name)
		if status != "" {
			assert.Equal(t, "PreconditionFailed", del("k", "*"), "%s: under a delete marker", name)
		}

		good, bad := m.put(name, "good", "x"), m.put(name, "bad", "y")
		out, err := m.owner.DeleteObjects(m.ctx, &s3.DeleteObjectsInput{Bucket: aws.String(name), Delete: &types.Delete{Objects: []types.ObjectIdentifier{
			{Key: aws.String("good"), ETag: good.ETag}, {Key: aws.String("bad"), ETag: good.ETag}, {Key: aws.String("never"), ETag: bad.ETag}}}})
		require.NoError(t, err)
		require.Len(t, out.Deleted, 1, name)
		assert.Equal(t, "good", aws.ToString(out.Deleted[0].Key))
		require.Len(t, out.Errors, 2, name)
		assert.Equal(t, "PreconditionFailed", aws.ToString(out.Errors[0].Code))
		assert.Equal(t, "NoSuchKey", aws.ToString(out.Errors[1].Code))
		assert.True(t, m.exists(name, "bad"), name)
	}

	// Suspended over versions kept: the null version is replaced once.
	m.bucket("both-b", "", "")
	m.versioned("both-b", types.BucketVersioningStatusEnabled)
	m.put("both-b", "k", "old")
	m.versioned("both-b", types.BucketVersioningStatusSuspended)
	null := m.put("both-b", "k", "null")
	_, err := m.owner.DeleteObject(m.ctx, &s3.DeleteObjectInput{Bucket: aws.String("both-b"), Key: aws.String("k"), IfMatch: null.ETag})
	require.NoError(t, err)
	assert.False(t, m.exists("both-b", "k"))
}

// The inventory lists the objects a listing does, each the latest.
func TestTheInventoryListsTheObjectsThatAreThere(t *testing.T) {
	m := newMultipartTenants(t)
	m.bucket("source-b", "", "")
	m.bucket("reports-b", "", "")
	m.versioned("source-b", types.BucketVersioningStatusEnabled)
	m.put("source-b", "k", "one")
	m.put("source-b", "k", "two")
	m.put("source-b", "gone", "x")
	_, err := m.owner.DeleteObject(m.ctx, &s3.DeleteObjectInput{Bucket: aws.String("source-b"), Key: aws.String("gone")})
	require.NoError(t, err)
	id, err := m.create(m.owner, "source-b", "mp")
	require.NoError(t, err)
	part, err := m.owner.UploadPart(m.ctx, &s3.UploadPartInput{Bucket: aws.String("source-b"), Key: aws.String("mp"),
		UploadId: aws.String(id), PartNumber: aws.Int32(1), Body: strings.NewReader("data")})
	require.NoError(t, err)
	_, err = m.owner.CompleteMultipartUpload(m.ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("source-b"), Key: aws.String("mp"), UploadId: aws.String(id),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: part.ETag}}}})
	require.NoError(t, err)

	report, err := inventory.NewReportGenerator(m.s.bucketManager, m.s.metadataStore, m.s.objectManager).GenerateReport(m.ctx, &inventory.InventoryConfig{
		ID: "c", BucketName: "source-b", TenantID: "tenant-acme", Format: "json", DestinationBucket: "reports-b",
		IncludedFields: []string{inventory.FieldObjectKey, inventory.FieldIsLatest, inventory.FieldIsMultipartUploaded}})
	require.NoError(t, err)
	assert.EqualValues(t, 2, report.ObjectCount)
	out, err := m.owner.GetObject(m.ctx, &s3.GetObjectInput{Bucket: aws.String("reports-b"), Key: aws.String(report.ReportPath)})
	require.NoError(t, err)
	body, err := io.ReadAll(out.Body)
	require.NoError(t, err)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(body, &rows))
	assert.Equal(t, []map[string]any{
		{"key": "k", "is_latest": true, "is_multipart_uploaded": false},
		{"key": "mp", "is_latest": true, "is_multipart_uploaded": true},
	}, rows)
}

// An ACL that names no permission, grantee or canned ACL S3 has is refused.
func TestAnACLThatIsNotValidIsRefused(t *testing.T) {
	m := newMultipartTenants(t)
	m.bucket("acls-b", types.ObjectOwnershipObjectWriter, "")
	name := aws.String("acls-b")
	m.put("acls-b", "k", "x")

	putCanned := func(canned string) string {
		_, err := m.owner.PutObject(m.ctx, &s3.PutObjectInput{Bucket: name, Key: aws.String("canned"), Body: strings.NewReader("x"), ACL: types.ObjectCannedACL(canned)})
		return codeOf(t, err)
	}
	assert.Equal(t, "InvalidArgument", putCanned("everyone"))
	assert.False(t, m.exists("acls-b", "canned"))
	assert.Equal(t, "", putCanned("aws-exec-read"), "one AWS has")
	_, err := m.owner.CreateMultipartUpload(m.ctx, &s3.CreateMultipartUploadInput{Bucket: name, Key: aws.String("mp"), ACL: "everyone"})
	assert.Equal(t, "InvalidArgument", codeOf(t, err))

	current, err := m.owner.GetObjectAcl(m.ctx, &s3.GetObjectAclInput{Bucket: name, Key: aws.String("k")})
	require.NoError(t, err)
	ofBucket, err := m.owner.GetBucketAcl(m.ctx, &s3.GetBucketAclInput{Bucket: name})
	require.NoError(t, err)
	set := func(grants []types.Grant) (string, string) {
		_, onObject := m.owner.PutObjectAcl(m.ctx, &s3.PutObjectAclInput{Bucket: name, Key: aws.String("k"),
			AccessControlPolicy: &types.AccessControlPolicy{Owner: current.Owner, Grants: grants}})
		_, onBucket := m.owner.PutBucketAcl(m.ctx, &s3.PutBucketAclInput{Bucket: name,
			AccessControlPolicy: &types.AccessControlPolicy{Owner: ofBucket.Owner, Grants: grants}})
		return codeOf(t, onObject), codeOf(t, onBucket)
	}
	group := func(uri string) *types.Grantee { return &types.Grantee{Type: types.TypeGroup, URI: aws.String(uri)} }
	const everyone = "http://acs.amazonaws.com/groups/global/AllUsers"
	for _, c := range []struct {
		grant types.Grant
		code  string
	}{
		{types.Grant{Permission: "FOO", Grantee: group(everyone)}, "MalformedACLError"},
		{types.Grant{Permission: types.PermissionRead, Grantee: &types.Grantee{Type: "Robot", ID: aws.String("r")}}, "MalformedACLError"},
		{types.Grant{Permission: types.PermissionRead, Grantee: group("http://x/none")}, "InvalidArgument"},
		{types.Grant{Permission: types.PermissionRead, Grantee: &types.Grantee{Type: types.TypeCanonicalUser}}, "InvalidArgument"},
		{types.Grant{Permission: types.PermissionRead, Grantee: &types.Grantee{Type: types.TypeAmazonCustomerByEmail, EmailAddress: aws.String("a@example.com")}}, "UnresolvableGrantByEmailAddress"},
		{types.Grant{Permission: types.PermissionRead, Grantee: group(everyone)}, ""},
	} {
		onObject, onBucket := set([]types.Grant{c.grant})
		assert.Equal(t, c.code, onObject, "object: %v", c.grant)
		assert.Equal(t, c.code, onBucket, "bucket: %v", c.grant)
	}
	onObject, onBucket := set(nil)
	assert.Equal(t, [2]string{}, [2]string{onObject, onBucket}, "no grants")
	_, err = m.owner.PutObjectAcl(m.ctx, &s3.PutObjectAclInput{Bucket: name, Key: aws.String("k"),
		AccessControlPolicy: &types.AccessControlPolicy{Owner: current.Owner, Grants: current.Grants}})
	assert.NoError(t, err, "the ACL as it was read")
	_, err = m.owner.PutBucketAcl(m.ctx, &s3.PutBucketAclInput{Bucket: name,
		AccessControlPolicy: &types.AccessControlPolicy{Owner: ofBucket.Owner, Grants: ofBucket.Grants}})
	assert.NoError(t, err, "the bucket's ACL as it was read")
}

// Of the conditions of a copy, If-Match that holds overrides If-Unmodified-Since.
func TestACopysIfMatchOverridesIfUnmodifiedSince(t *testing.T) {
	m := newMultipartTenants(t)
	m.bucket("copies-b", "", "")
	etag := m.put("copies-b", "k", "x").ETag
	past := aws.Time(time.Now().Add(-time.Hour))
	copyWith := func(ifMatch *string) string {
		_, err := m.owner.CopyObject(m.ctx, &s3.CopyObjectInput{Bucket: aws.String("copies-b"), Key: aws.String("c"), CopySource: aws.String("copies-b/k"),
			CopySourceIfMatch: ifMatch, CopySourceIfUnmodifiedSince: past})
		return codeOf(t, err)
	}
	assert.Equal(t, "", copyWith(etag))
	assert.Equal(t, "PreconditionFailed", copyWith(aws.String(`"nope"`)))
	assert.Equal(t, "PreconditionFailed", copyWith(nil))
}
