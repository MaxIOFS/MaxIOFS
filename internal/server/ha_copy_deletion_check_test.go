package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A copy of an object a peer sends is stored only once this node can tell it
// did not delete it: one it cannot tell is answered 500, so the peer counts it
// as not stored and sends it again.
func TestACopyWhoseDeletionCannotBeToldIsNotStored(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "copies", ""))
	_, err := s.db.ExecContext(ctx, `ALTER TABLE cluster_deletion_log RENAME TO cluster_deletion_log_unreadable`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = s.db.Exec(`ALTER TABLE cluster_deletion_log_unreadable RENAME TO cluster_deletion_log`) })
	at := time.Now().Unix()

	req := httptest.NewRequest(http.MethodPut, "/api/internal/ha/objects/whole", strings.NewReader("copy"))
	req = mux.SetURLVars(req, map[string]string{"key": "whole"})
	req.Header.Set(cluster.HABucketHeader, "copies")
	req.Header.Set(cluster.HALastModifiedHeader, fmt.Sprintf("%d", at))
	w := httptest.NewRecorder()
	s.handleHAReceivePut(w, req)
	assert.Equal(t, http.StatusInternalServerError, w.Code, "a write's copy")
	assert.False(t, holdsObject(s, "copies", "whole"))

	body := fmt.Sprintf(`{"bucket":"copies","key":"entry","size":4,"etag":"e4","last_modified":%q,"locations":["peer"]}`,
		time.Unix(at, 0).UTC().Format(time.RFC3339))
	w = httptest.NewRecorder()
	s.handleHAReceiveObjectEntry(w, httptest.NewRequest(http.MethodPut, "/api/internal/cluster/ha/object-entry", strings.NewReader(body)))
	assert.Equal(t, http.StatusInternalServerError, w.Code, "an entry's copy")
	assert.False(t, holdsObject(s, "copies", "entry"))
}
