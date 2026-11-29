package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What a peer syncs is stored only once this node knows it was not deleted
// here: a deletion that cannot be checked is not overwritten, and the peer is
// told to send again.
func TestASyncThatCannotCheckForADeletionStoresNothing(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	consoleUserOf(t, s, "u", "", auth.RoleUser)
	_, err := s.db.ExecContext(ctx, `ALTER TABLE cluster_deletion_log RENAME TO cluster_deletion_log_unreadable`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = s.db.Exec(`ALTER TABLE cluster_deletion_log_unreadable RENAME TO cluster_deletion_log`) })
	receive := func(handler http.HandlerFunc, body string) int {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), "cluster_node_id", "peer"))
		rec := httptest.NewRecorder()
		handler(rec, req)
		return rec.Code
	}
	stored := func(query string, args ...any) bool {
		var n int
		require.NoError(t, s.db.QueryRowContext(ctx, query, args...).Scan(&n))
		return n > 0
	}
	later := time.Now().Add(time.Hour).Unix()

	assert.Equal(t, http.StatusInternalServerError, receive(s.handleReceiveAccessKeySync,
		`{"access_key_id":"AKSYNCED","secret_access_key":"s","user_id":"u","status":"active","created_at":1}`))
	assert.False(t, stored(`SELECT COUNT(*) FROM access_keys WHERE access_key_id = 'AKSYNCED'`), "an access key")
	assert.Equal(t, http.StatusInternalServerError, receive(s.handleReceiveSTSSessionSync,
		`{"sessions":[{"temp_access_key_id":"ASIASYNCED","secret_access_key":"s","session_token":"t","user_id":"u","created_at":1,"expires_at":`+
			strconv.FormatInt(later, 10)+`}]}`))
	assert.False(t, stored(`SELECT COUNT(*) FROM sts_sessions WHERE temp_access_key_id = 'ASIASYNCED'`), "an STS session")
	assert.Equal(t, http.StatusInternalServerError, receive(s.handleReceiveBucketPermissionSync,
		`{"id":"perm-synced","bucket_name":"b","user_id":"u","permission_level":"read","granted_by":"u","granted_at":1}`))
	assert.False(t, stored(`SELECT COUNT(*) FROM bucket_permissions WHERE id = 'perm-synced'`), "a bucket permission")

	assert.Equal(t, http.StatusInternalServerError, receive(s.handleReceiveTenantSync,
		`{"id":"tenant-synced","name":"synced","display_name":"Synced","status":"active","created_at":1,"updated_at":1}`))
	assert.False(t, stored(`SELECT COUNT(*) FROM tenants WHERE id = 'tenant-synced'`), "a tenant")
	assert.Equal(t, http.StatusInternalServerError, receive(s.handleReceiveIAMSync,
		`{"policies":[{"name":"SyncedPolicy","arn":"arn:aws:iam::maxiofs:policy/SyncedPolicy","path":"/","default_version_id":"v1",`+
			`"versions":[{"version_id":"v1","document":"{\"Version\":\"2012-10-17\",\"Statement\":[]}","created_at":1}],"created_at":1,"updated_at":1}]}`))
	assert.False(t, stored(`SELECT COUNT(*) FROM iam_policies WHERE name = 'SyncedPolicy'`), "an IAM policy")
	assert.Equal(t, http.StatusInternalServerError, receive(s.handleReceiveSettingsSync,
		`{"settings":[],"logging_targets":[{"id":"target-synced","name":"synced","type":"syslog","protocol":"udp","host":"127.0.0.1","port":514,"filter_level":"info","created_at":1,"updated_at":1}]}`))
	assert.False(t, stored(`SELECT COUNT(*) FROM logging_targets WHERE id = 'target-synced'`), "a logging target")
}
