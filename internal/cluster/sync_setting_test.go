package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A sync runs on the cluster's setting, or on its default where this node
// holds none, as a node that just joined: an automatic sync is on unless the
// cluster turned it off.
func TestASyncRunsOnItsSettingOrItsDefault(t *testing.T) {
	db, cleanup := setupTestDB(t)
	defer cleanup()
	ctx := context.Background()
	require.NoError(t, createClusterGlobalConfigTable(ctx, db))
	log := logrus.WithField("component", "test")

	assert.True(t, SyncEnabled(ctx, db, "auto_group_sync_enabled"))
	assert.Equal(t, 30*time.Second, SyncInterval(ctx, db, "group_sync_interval_seconds", log))
	_, err := db.ExecContext(ctx, `DELETE FROM cluster_global_config`)
	require.NoError(t, err)
	assert.True(t, SyncEnabled(ctx, db, "auto_group_sync_enabled"), "a node that just joined holds no settings")
	assert.Equal(t, 30*time.Second, SyncInterval(ctx, db, "group_sync_interval_seconds", log))

	require.NoError(t, SetGlobalConfig(ctx, db, "auto_group_sync_enabled", "false"))
	assert.False(t, SyncEnabled(ctx, db, "auto_group_sync_enabled"), "turned off by the cluster")
	require.NoError(t, SetGlobalConfig(ctx, db, "group_sync_interval_seconds", "5"))
	assert.Equal(t, 5*time.Second, SyncInterval(ctx, db, "group_sync_interval_seconds", log))
	require.NoError(t, SetGlobalConfig(ctx, db, "group_sync_interval_seconds", "soon"))
	assert.Equal(t, 30*time.Second, SyncInterval(ctx, db, "group_sync_interval_seconds", log))

	ran := 0
	syncIfEnabled(ctx, db, "auto_group_sync_enabled", func(context.Context) { ran++ })
	syncIfEnabled(ctx, db, "auto_tenant_sync_enabled", func(context.Context) { ran++ })
	assert.Equal(t, 1, ran, "the one on runs")
}
