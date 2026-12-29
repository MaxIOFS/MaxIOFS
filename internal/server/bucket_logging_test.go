package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deliveredLogs is everything written under prefix of the bucket at path.
func deliveredLogs(t *testing.T, s *Server, path, prefix string) string {
	t.Helper()
	ctx := context.Background()
	listed, err := s.objectManager.ListObjects(ctx, path, prefix, "", "", 1000)
	require.NoError(t, err)
	all := ""
	for _, o := range listed.Objects {
		_, reader, err := s.objectManager.GetObject(ctx, path, o.Key)
		require.NoError(t, err)
		body, err := io.ReadAll(reader)
		reader.Close() //nolint:errcheck
		require.NoError(t, err)
		all += string(body)
	}
	return all
}

// A tenant bucket's access logs reach its target, a bucket of its tenant,
// whoever made the requests: a user of the tenant, an anonymous client, a
// global administrator. A target elsewhere, configured before that was
// checked, gets nothing.
func TestATenantBucketsAccessLogsReachItsTarget(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "acme", Name: "acme", Status: "active"}))
	for _, name := range []string{"acme-src", "acme-logs", "acme-astray"} {
		require.NoError(t, s.bucketManager.CreateBucket(ctx, "acme", name, ""))
	}
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "global-bucket", ""))
	require.NoError(t, s.bucketManager.SetLogging(ctx, "acme", "acme-src", &bucket.LoggingConfig{TargetBucket: "acme-logs", TargetPrefix: "logs/"}))
	require.NoError(t, s.bucketManager.SetLogging(ctx, "acme", "acme-astray", &bucket.LoggingConfig{TargetBucket: "global-bucket", TargetPrefix: "planted/"}))

	require.NoError(t, s.bucketManager.SetLogging(ctx, "", "global-bucket", &bucket.LoggingConfig{TargetBucket: "acme/acme-logs", TargetPrefix: "planted/"}))

	l := NewBucketAccessLogger(s.bucketManager, s.objectManager, s.bucketTenant)
	l.Log(AccessLogEntry{Timestamp: time.Now(), BucketName: "global-bucket", ObjectKey: "o", Operation: "REST.GET.OBJECT", RemoteIP: "127.0.0.1", Requester: "admin", HTTPStatus: 200})
	for _, requester := range []string{"acme-user", "-", "admin"} {
		l.Log(AccessLogEntry{Timestamp: time.Now(), BucketName: "acme-src", ObjectKey: "o", Operation: "REST.GET.OBJECT", RemoteIP: "127.0.0.1", Requester: requester, HTTPStatus: 200})
	}
	l.Log(AccessLogEntry{Timestamp: time.Now(), BucketName: "acme-astray", ObjectKey: "o", Operation: "REST.GET.OBJECT", RemoteIP: "127.0.0.1", Requester: "acme-user", HTTPStatus: 200})
	l.Stop()

	logs := deliveredLogs(t, s, "acme/acme-logs", "logs/")
	for _, requester := range []string{"acme-user", "-", "admin"} {
		assert.Contains(t, logs, "] 127.0.0.1 "+requester+" ", "a request of "+requester)
	}
	assert.Empty(t, deliveredLogs(t, s, "global-bucket", ""), "nothing in a bucket of another tenant")
	assert.Empty(t, deliveredLogs(t, s, "acme/acme-logs", "planted/"), "nor of a bucket of no tenant in a tenant's")
}

// A key is logged encoded: one with a line break does not write lines of its
// own in the log.
func TestTheAccessLogEncodesKeys(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	for _, name := range []string{"src", "logs"} {
		require.NoError(t, s.bucketManager.CreateBucket(ctx, "", name+"-keys", ""))
	}
	require.NoError(t, s.bucketManager.SetLogging(ctx, "", "src-keys", &bucket.LoggingConfig{TargetBucket: "logs-keys"}))
	l := NewBucketAccessLogger(s.bucketManager, s.objectManager, s.bucketTenant)
	for _, key := range []string{"a b/c\nforged", ""} {
		l.Log(AccessLogEntry{Timestamp: time.Now(), BucketName: "src-keys", ObjectKey: key, Operation: "REST.GET.OBJECT", HTTPStatus: 200})
	}
	l.Stop()

	logs := deliveredLogs(t, s, "logs-keys", "")
	assert.Contains(t, logs, " REST.GET.OBJECT a%20b/c%0Aforged - 200 ")
	assert.Contains(t, logs, " REST.GET.OBJECT - - 200 ", "a request on the bucket")
	assert.Equal(t, 2, strings.Count(logs, "\n"))
}

// In the console too, a bucket's inventory reports go only to a bucket the
// caller may write to.
func TestInventoryReportsGoOnlyWhereTheCallerMayWrite(t *testing.T) {
	s := administrators(t)
	ctx := context.Background()
	for _, name := range []string{"inv-src", "inv-open", "inv-closed"} {
		require.NoError(t, s.bucketManager.CreateBucket(ctx, "acme", name, ""))
	}
	store := s.authManager.(interface {
		SetUserPermissions(string, *auth.UserPermissions) error
	})
	require.NoError(t, store.SetUserPermissions("acme-member", &auth.UserPermissions{Global: []string{auth.ActionConsoleAccess}, Buckets: []auth.BucketGrant{
		{Bucket: "inv-src", Actions: []string{auth.ActionPutBucketInventory, auth.ActionGetBucketInventory}},
		{Bucket: "inv-open", Actions: []string{auth.ActionPutObject}},
	}}))
	into := func(target string) string {
		return `{"enabled":true,"frequency":"daily","format":"csv","destination_bucket":"` + target + `","destination_prefix":"reports/"}`
	}
	src := map[string]string{"bucket": "inv-src"}

	assert.Equal(t, http.StatusForbidden, callAs(t, s, "acme-member", s.handlePutBucketInventory, src, into("inv-closed")), "a bucket it may not write to")
	assert.Equal(t, http.StatusOK, callAs(t, s, "acme-member", s.handlePutBucketInventory, src, into("inv-open")), "a bucket it may write to")
}

// A copy is logged twice, as in AWS: its PUT in the destination's log and its
// GET in the source's, refused when the source was.
func TestACopyIsLoggedInItsSourceToo(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "tenant-acme", Name: "acme", Status: auth.TenantStatusActive}))
	client := userSDKClient(t, s, "acme-owner", "tenant-acme", auth.RoleTenantAdmin)
	for _, name := range []string{"copy-src", "copy-dst", "copy-logs"} {
		require.NoError(t, s.bucketManager.CreateBucket(ctx, "tenant-acme", name, ""))
	}
	for _, name := range []string{"copy-src", "copy-dst"} {
		require.NoError(t, s.bucketManager.SetLogging(ctx, "tenant-acme", name, &bucket.LoggingConfig{TargetBucket: "copy-logs", TargetPrefix: name + "/"}))
	}
	src, dst := aws.String("copy-src"), aws.String("copy-dst")
	_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: src, Key: aws.String("a"), Body: strings.NewReader("x")})
	require.NoError(t, err)
	_, err = client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: dst, Key: aws.String("b"), CopySource: aws.String("copy-src/a")})
	require.NoError(t, err)
	_, err = client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: dst, Key: aws.String("b"), CopySource: aws.String("copy-src/gone")})
	require.Error(t, err)
	up, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: dst, Key: aws.String("m")})
	require.NoError(t, err)
	_, err = client.UploadPartCopy(ctx, &s3.UploadPartCopyInput{Bucket: dst, Key: aws.String("m"), UploadId: up.UploadId, PartNumber: aws.Int32(1), CopySource: aws.String("copy-src/a")})
	require.NoError(t, err)
	s.accessLogger.Stop()

	source := deliveredLogs(t, s, "tenant-acme/copy-logs", "copy-src/")
	assert.Equal(t, 2, strings.Count(source, " REST.COPY.OBJECT_GET a - 200 "), source)
	assert.Equal(t, 1, strings.Count(source, " REST.COPY.OBJECT_GET gone - 404 "), source)
	destination := deliveredLogs(t, s, "tenant-acme/copy-logs", "copy-dst/")
	assert.Equal(t, 1, strings.Count(destination, " REST.COPY.OBJECT b - 200 "), destination)
	assert.NotContains(t, destination, "_GET")
}
