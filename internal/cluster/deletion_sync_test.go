package cluster

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"strings"
	"testing"

	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deletionReceiver is a node that takes deletions: it answers refuse times
// with an error, then takes them, and keeps what it was sent.
type deletionReceiver struct {
	node   *Node
	mu     sync.Mutex
	got    []string
	refuse int
}

func newDeletionReceiver(t *testing.T, id string, refuse int) *deletionReceiver {
	t.Helper()
	d := &deletionReceiver{refuse: refuse}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID        string `json:"id"`
			DeletedAt int64  `json:"deleted_at"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		d.mu.Lock()
		defer d.mu.Unlock()
		d.got = append(d.got, r.URL.Path+" "+body.ID+" "+jsonInt(body.DeletedAt))
		if d.refuse > 0 {
			d.refuse--
			http.Error(w, "busy", http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(srv.Close)
	d.node = &Node{ID: id, Endpoint: srv.URL, HealthStatus: "healthy"}
	return d
}

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

// take returns what the node was sent since the last take.
func (d *deletionReceiver) take() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	got := d.got
	d.got = nil
	return got
}

// deletionSyncCluster is a local node with a token and the given deletions.
func deletionSyncCluster(t *testing.T, deletions ...[2]string) (*sql.DB, *Manager) {
	t.Helper()
	db, cleanup := setupTestDB(t)
	t.Cleanup(cleanup)
	require.NoError(t, InitReplicationSchema(db))
	_, err := db.Exec(`INSERT INTO cluster_config (node_id, node_name, cluster_token, is_cluster_enabled) VALUES ('local-node', 'Local', 'ct', 1)`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO cluster_nodes (id, name, endpoint, node_token, health_status) VALUES ('local-node', 'Local', 'https://127.0.0.1:8082', 'nt', 'healthy')`)
	require.NoError(t, err)
	for i, d := range deletions {
		require.NoError(t, RecordDeletion(context.Background(), db, d[0], d[1], "local-node", int64(1000+i)))
	}
	return db, NewManager(db, "http://localhost:8080", "http://localhost:8082")
}

// A sync sends each deletion of its kind, and only of its kind, to every
// node, where that kind's deletions are taken; a kind that keeps no record of
// what a node took sends them again every round.
func TestADeletionReachesEveryNode(t *testing.T) {
	type syncer interface {
		syncDeletions(ctx context.Context, targetNodes []*Node, localNodeID string)
	}
	for _, kind := range []struct {
		entityType, path string
		tracked          bool
		new              func(*sql.DB, *Manager) syncer
	}{
		{EntityTypeUser, "user-delete-sync", false, func(db *sql.DB, cm *Manager) syncer { return NewUserSyncManager(db, cm) }},
		{EntityTypeTenant, "tenant-delete-sync", false, func(db *sql.DB, cm *Manager) syncer { return NewTenantSyncManager(db, cm) }},
		{EntityTypeBucketPermission, "bucket-permission-delete-sync", false, func(db *sql.DB, cm *Manager) syncer { return NewBucketPermissionSyncManager(db, cm) }},
		{EntityTypeGroupMapping, "group-mapping-delete-sync", false, func(db *sql.DB, cm *Manager) syncer { return NewGroupMappingSyncManager(db, cm) }},
		{EntityTypeIDPProvider, "idp-provider-delete-sync", false, func(db *sql.DB, cm *Manager) syncer { return NewIDPProviderSyncManager(db, cm) }},
		{EntityTypeGroup, "group-delete-sync", true, func(db *sql.DB, cm *Manager) syncer { return NewGroupSyncManager(db, cm) }},
		{EntityTypeAccessKey, "access-key-delete-sync", true, func(db *sql.DB, cm *Manager) syncer { return NewAccessKeySyncManager(db, cm) }},
	} {
		other := EntityTypeUser
		if kind.entityType == other {
			other = EntityTypeTenant
		}
		db, cm := deletionSyncCluster(t, [2]string{kind.entityType, "e1"}, [2]string{kind.entityType, "e2"}, [2]string{other, "x"})
		b, c := newDeletionReceiver(t, "b", 0), newDeletionReceiver(t, "c", 0)
		m := kind.new(db, cm)
		want := []string{
			"/api/internal/cluster/" + kind.path + " e1 1000",
			"/api/internal/cluster/" + kind.path + " e2 1001",
		}
		for round := range 2 {
			m.syncDeletions(context.Background(), []*Node{b.node, c.node}, "local-node")
			for _, n := range []*deletionReceiver{b, c} {
				if round == 1 && kind.tracked {
					require.Empty(t, n.take(), kind.path)
					continue
				}
				require.ElementsMatch(t, want, n.take(), kind.path)
			}
		}
	}
}

// A kind that records what a node took sends a deletion to a node until it
// takes it, and then no more.
func TestADeletionANodeTookIsNotSentAgain(t *testing.T) {
	db, cm := deletionSyncCluster(t, [2]string{EntityTypeGroup, "g1"})
	b, c := newDeletionReceiver(t, "b", 0), newDeletionReceiver(t, "c", 1)
	m := NewGroupSyncManager(db, cm)
	sent := "/api/internal/cluster/group-delete-sync g1 1000"

	m.syncDeletions(context.Background(), []*Node{b.node, c.node}, "local-node")
	require.Equal(t, []string{sent}, b.take())
	require.Equal(t, []string{sent}, c.take(), "refused")

	m.syncDeletions(context.Background(), []*Node{b.node, c.node}, "local-node")
	require.Empty(t, b.take())
	require.Equal(t, []string{sent}, c.take(), "sent again: it refused it")

	m.syncDeletions(context.Background(), []*Node{b.node, c.node}, "local-node")
	require.Empty(t, b.take())
	require.Empty(t, c.take())
}

// unrecorded counts the warnings that a delivery was not recorded.
func unrecorded(hook *logtest.Hook) int {
	n := 0
	for _, e := range hook.AllEntries() {
		if strings.HasPrefix(e.Message, "Failed to record") {
			n++
		}
	}
	return n
}

// A deletion a node took whose delivery cannot be recorded is said so, and
// sent again the next round; one recorded is not said anything of.
func TestADeletionWhoseDeliveryIsNotRecordedIsSentAgain(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	for _, recorded := range []bool{true, false} {
		hook.Reset()
		db, cm := deletionSyncCluster(t, [2]string{EntityTypeGroup, "g1"})
		if !recorded {
			_, err := db.Exec(`DROP TABLE cluster_group_sync`)
			require.NoError(t, err)
		}
		b := newDeletionReceiver(t, "b", 0)
		m := NewGroupSyncManager(db, cm)
		for round := range 2 {
			m.syncDeletions(context.Background(), []*Node{b.node}, "local-node")
			sent := len(b.take())
			assert.Equal(t, round == 0 || !recorded, sent == 1, "recorded %v, round %d", recorded, round)
		}
		if recorded {
			assert.Zero(t, unrecorded(hook))
		} else {
			assert.Equal(t, 2, unrecorded(hook))
		}
	}
}
