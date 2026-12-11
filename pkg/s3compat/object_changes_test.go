package s3compat

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/acl"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// queuedReplications keeps what realtime replication is asked for.
type queuedReplications struct{ items []string }

func (q *queuedReplications) QueueRealtimeObject(ctx context.Context, tenantID, bucket, objectKey, action string) error {
	q.items = append(q.items, action+" "+tenantID+"/"+bucket+"/"+objectKey)
	return nil
}

// taken is what was queued since the last call.
func (q *queuedReplications) taken() []string {
	items := q.items
	q.items = nil
	return items
}

// replicatesTo queues in q, as each request is answered.
func (env *s3TestEnv) replicatesTo(q *queuedReplications) {
	env.handler.SetReplicationManager(q)
	env.handler.SetBackgroundRunner(context.Background, func(name string, fn func()) bool { fn(); return true })
}

// Every way to write or delete an object tells the bucket's notifications and
// its realtime replication: one request, in parts, a copy, a form, and one
// delete or many.
func TestEveryWriteAndDeleteIsNotifiedAndReplicated(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	ctx := context.Background()
	env.handler.notifHTTPClient = plainHTTPClient()
	queued := &queuedReplications{}
	env.replicatesTo(queued)
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "src", env.userID))
	require.NoError(t, env.bucketManager.SetBucketACL(ctx, env.tenantID, "src", &acl.ACL{Owner: acl.Owner{ID: env.userID},
		Grants: []acl.Grant{{Grantee: acl.Grantee{Type: acl.GranteeTypeGroup, URI: acl.GroupAllUsers}, Permission: acl.PermissionWrite}}}))
	hooks := newWebhookCapture()
	defer hooks.close()
	require.NoError(t, env.bucketManager.SetNotification(ctx, env.tenantID, "src", &bucket.NotificationConfig{
		TopicConfigurations: []bucket.NotificationTarget{{ID: "all", Endpoint: hooks.server.URL, Events: []string{"s3:*"}}}}))
	in := env.tenantID + "/src/"

	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/src/put", []byte("data"), nil).Code)
	assert.Equal(t, []string{"PUT " + in + "put"}, queued.taken())
	require.Equal(t, http.StatusOK, env.uploadInParts(t, "/src/parts", nil, []byte("one part")).Code)
	assert.Equal(t, []string{"PUT " + in + "parts"}, queued.taken())
	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/src/copy", nil, map[string]string{"x-amz-copy-source": "/src/put"}).Code)
	assert.Equal(t, []string{"PUT " + in + "copy"}, queued.taken())
	form := httptest.NewRecorder()
	env.router.ServeHTTP(form, anonymousForm(t, "src", map[string]string{"key": "form"}, "data"))
	require.Equal(t, http.StatusNoContent, form.Code, form.Body.String())
	assert.Equal(t, []string{"PUT " + in + "form"}, queued.taken())

	require.Equal(t, http.StatusNoContent, env.sendSigned("DELETE", "/src/put", nil, nil).Code)
	assert.Equal(t, []string{"DELETE " + in + "put"}, queued.taken())
	batch := env.sendSigned("POST", "/src?delete", []byte(
		"<Delete><Quiet>true</Quiet><Object><Key>parts</Key></Object><Object><Key>copy</Key></Object></Delete>"), nil)
	require.Equal(t, http.StatusOK, batch.Code, batch.Body.String())
	assert.Equal(t, []string{"DELETE " + in + "parts", "DELETE " + in + "copy"}, queued.taken())

	require.NoError(t, env.bucketManager.SetVersioning(ctx, env.tenantID, "src", &bucket.VersioningConfig{Status: "Enabled"}))
	require.Equal(t, http.StatusNoContent, env.sendSigned("DELETE", "/src/form", nil, nil).Code)
	assert.Equal(t, []string{"DELETE " + in + "form"}, queued.taken())

	seen := map[string]int{}
	for _, e := range hooks.waitForEvents(8, 3*time.Second) {
		seen[e.Records[0].EventName+" "+e.Records[0].S3.Object.Key]++
	}
	assert.Equal(t, map[string]int{
		"s3:ObjectCreated:Put put": 1, "s3:ObjectCreated:CompleteMultipartUpload parts": 1,
		"s3:ObjectCreated:Copy copy": 1, "s3:ObjectCreated:Post form": 1,
		"s3:ObjectRemoved:Delete put": 1, "s3:ObjectRemoved:Delete parts": 1, "s3:ObjectRemoved:Delete copy": 1,
		"s3:ObjectRemoved:DeleteMarkerCreated form": 1,
	}, seen)
}

// Deleting a version deletes the replica's object only when none is left to
// read: deleting an old one leaves it, and deleting the current one replicates
// the one behind it. A batch delete does as a single one.
func TestDeletingAVersionKeepsTheReplicasObject(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	ctx := context.Background()
	queued := &queuedReplications{}
	env.replicatesTo(queued)
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "versions", env.userID))
	require.NoError(t, env.bucketManager.SetVersioning(ctx, env.tenantID, "versions", &bucket.VersioningConfig{Status: "Enabled"}))
	put := func(key string) string {
		w := env.sendSigned("PUT", "/versions/"+key, []byte(key), nil)
		require.Equal(t, http.StatusOK, w.Code)
		return w.Header().Get("x-amz-version-id")
	}
	deletes := map[string]func(key, versionID string){
		"one": func(key, versionID string) {
			require.Equal(t, http.StatusNoContent, env.sendSigned("DELETE", "/versions/"+key+"?versionId="+versionID, nil, nil).Code)
		},
		"batch": func(key, versionID string) {
			w := env.sendSigned("POST", "/versions?delete",
				[]byte("<Delete><Object><Key>"+key+"</Key><VersionId>"+versionID+"</VersionId></Object></Delete>"), nil)
			var result DeleteObjectsResult
			require.NoError(t, xml.Unmarshal(w.Body.Bytes(), &result))
			require.Len(t, result.Deleted, 1, w.Body.String())
		},
	}
	for name, del := range deletes {
		old, latest := put(name), put(name)
		queued.taken()
		in := env.tenantID + "/versions/" + name
		del(name, old)
		assert.Empty(t, queued.taken(), name+": an old version")
		del(name, latest)
		assert.Equal(t, []string{"DELETE " + in}, queued.taken(), name+": the last version")

		put(name)
		w := env.sendSigned("DELETE", "/versions/"+name, nil, nil)
		assert.Equal(t, []string{"PUT " + in, "DELETE " + in}, queued.taken(), name+": a delete marker")
		del(name, w.Header().Get("x-amz-version-id"))
		assert.Equal(t, []string{"PUT " + in}, queued.taken(), name+": the delete marker deleted")

		newer := put(name)
		queued.taken()
		del(name, newer)
		assert.Equal(t, []string{"PUT " + in}, queued.taken(), name+": the current version, another behind it")
	}
}
