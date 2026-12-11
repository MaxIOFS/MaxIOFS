package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// replicaQueue keeps what realtime replication is asked for.
type replicaQueue []string

func (q *replicaQueue) QueueRealtimeObject(_ context.Context, tenantID, bucket, objectKey, action string) error {
	*q = append(*q, action+" "+tenantID+"/"+bucket+"/"+objectKey)
	return nil
}

// What the console writes and deletes is replicated in real time, as what the
// S3 API does: an upload, a rename, a delete, a version deleted or restored.
func TestWhatTheConsoleWritesIsReplicated(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	tenantAdmin, _, _, _ := userUpdateFixture(t, s)
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "acme", "files", tenantAdmin.ID))
	require.NoError(t, s.bucketManager.SetVersioning(ctx, "acme", "files", &bucket.VersioningConfig{Status: "Enabled"}))
	var queue replicaQueue
	s.apiHandler = s.newAPIHandler()
	s.apiHandler.SetReplicationManager(&queue)
	s.apiHandler.SetBackgroundRunner(context.Background, func(_ string, fn func()) bool { fn(); return true })

	// does sends a request of the console about key, and gives what it queued.
	does := func(handler http.HandlerFunc, key, query, body string) []string {
		t.Helper()
		queue = nil
		req := consoleRequestWith(tenantAdmin, body, auth.ActionGetObject, auth.ActionGetObjectVersion, auth.ActionPutObject,
			auth.ActionDeleteObject, auth.ActionDeleteObjectVersion)
		req.URL.RawQuery = query
		rec := httptest.NewRecorder()
		handler(rec, mux.SetURLVars(req, map[string]string{"bucket": "files", "object": key}))
		require.Less(t, rec.Code, 300, rec.Body.String())
		return queue
	}
	versionsOf := func(key string) (current, old string) {
		t.Helper()
		versions, err := s.objectManager.GetObjectVersions(ctx, "acme/files", key)
		require.NoError(t, err)
		for _, v := range versions {
			if v.IsLatest {
				current = v.VersionID
			} else {
				old = v.VersionID
			}
		}
		return current, old
	}

	assert.Equal(t, []string{"PUT acme/files/first"}, does(s.handleUploadObject, "first", "", "data"))
	assert.Equal(t, []string{"PUT acme/files/doc", "DELETE acme/files/first"}, does(s.handleRenameObject, "first", "", `{"newKey":"doc"}`))
	assert.Equal(t, []string{"DELETE acme/files/doc"}, does(s.handleDeleteObject, "doc", "", ""))
	marker, data := versionsOf("doc")
	assert.Equal(t, []string{"PUT acme/files/doc"},
		does(s.handleRestoreObjectVersion, "doc", "", `{"versionId":"`+marker+`","isDeleteMarker":true}`), "its delete marker removed")
	assert.Equal(t, []string{"PUT acme/files/doc"},
		does(s.handleRestoreObjectVersion, "doc", "", `{"versionId":"`+data+`"}`), "a version restored")
	_, old := versionsOf("doc")
	assert.Empty(t, does(s.handleDeleteObject, "doc", "versionId="+old, ""), "an old version")
	require.Len(t, does(s.handleUploadObject, "doc", "", "newer"), 1)
	newer, _ := versionsOf("doc")
	assert.Equal(t, []string{"PUT acme/files/doc"}, does(s.handleDeleteObject, "doc", "versionId="+newer, ""), "the current version, another behind it")
	last, _ := versionsOf("doc")
	assert.Equal(t, []string{"DELETE acme/files/doc"}, does(s.handleDeleteObject, "doc", "versionId="+last, ""), "the last version")
}
