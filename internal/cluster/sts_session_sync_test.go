package cluster

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The peers are sent the sessions in force here, whole, and the deletions of
// sessions recorded here; nothing when there is neither.
func TestTheSessionsInForceAndTheirDeletionsReachThePeers(t *testing.T) {
	var mu sync.Mutex
	var got []STSSessionSyncPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p STSSessionSyncPayload
		assert.Equal(t, "/api/internal/cluster/sts-session-sync", r.URL.Path)
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&p))
		mu.Lock()
		got = append(got, p)
		mu.Unlock()
	}))
	defer srv.Close()
	_, db, _ := newClusterWithPeers(t, 1, srv)
	mgr := NewManager(db)
	ctx := context.Background()
	_, err := db.ExecContext(ctx, `CREATE TABLE sts_sessions (
		temp_access_key_id TEXT PRIMARY KEY, secret_access_key TEXT NOT NULL, session_token TEXT NOT NULL,
		user_id TEXT NOT NULL, session_policy TEXT, role_arn TEXT, role_session_name TEXT,
		policy_mode TEXT NOT NULL DEFAULT 'restrict', created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL)`)
	require.NoError(t, err)
	now := time.Now().Unix()
	_, err = db.ExecContext(ctx, `INSERT INTO sts_sessions VALUES
		('ASIAROLE', 'enc', 'tok1', 'u1', '{"Statement":[]}', 'arn:aws:iam::1:role/r', 'app', 'replace', ?, ?),
		('ASIAPLAIN', 'enc', 'tok2', 'u2', NULL, NULL, NULL, 'restrict', ?, ?),
		('ASIAOLD', 'enc', 'tok3', 'u3', NULL, NULL, NULL, 'restrict', ?, ?)`,
		now, now+3600, now, now+3600, now-7200, now-3600)
	require.NoError(t, err)
	require.NoError(t, RecordDeletion(ctx, db, EntityTypeSTSSession, "ASIAGONE", "local", now-60))
	require.NoError(t, RecordDeletion(ctx, db, EntityTypeSTSSession, "ASIAFORGOTTEN", "local", now-stsTombstoneRetentionSeconds-60))

	sts := NewSTSSessionSyncManager(db, mgr)
	sts.syncAllSessions(ctx)
	require.Len(t, got, 1)
	assert.ElementsMatch(t, []*STSSessionData{
		{TempAccessKeyID: "ASIAROLE", SecretAccessKey: "enc", SessionToken: "tok1", UserID: "u1", SessionPolicy: `{"Statement":[]}`,
			RoleARN: "arn:aws:iam::1:role/r", RoleSessionName: "app", PolicyMode: "replace", CreatedAt: now, ExpiresAt: now + 3600},
		{TempAccessKeyID: "ASIAPLAIN", SecretAccessKey: "enc", SessionToken: "tok2", UserID: "u2", PolicyMode: "restrict", CreatedAt: now, ExpiresAt: now + 3600},
	}, got[0].Sessions)
	assert.Equal(t, []string{"ASIAGONE"}, got[0].Deletions)
	assert.Equal(t, map[string]int64{"ASIAGONE": now - 60}, got[0].DeletedAt)

	_, err = db.ExecContext(ctx, `DELETE FROM sts_sessions`)
	require.NoError(t, err)
	sts.syncAllSessions(ctx)
	require.Len(t, got, 2, "the deletions alone are sent")
	assert.Empty(t, got[1].Sessions)
	assert.Equal(t, []string{"ASIAGONE"}, got[1].Deletions)

	_, err = db.ExecContext(ctx, `DELETE FROM cluster_deletion_log`)
	require.NoError(t, err)
	sts.syncAllSessions(ctx)
	assert.Len(t, got, 2, "nothing to send")
}
