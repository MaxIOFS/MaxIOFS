package inventory

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A bucket lists the configuration of its own tenant, by the ID the S3 API
// gave it, and none of another bucket or tenant; a second one is refused.
func TestABucketListsItsInventoryConfiguration(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	m := NewManager(db)
	ctx := context.Background()
	for _, c := range []*InventoryConfig{
		newTestConfig("daily", "b1", "t1"),
		newTestConfig("other-tenant", "b1", "t2"),
		newTestConfig("other-bucket", "b2", "t1"),
		newTestConfig("global", "b1", ""),
	} {
		require.NoError(t, m.UpsertConfigByID(ctx, c), c.ID)
	}
	assert.ErrorIs(t, m.UpsertConfigByID(ctx, newTestConfig("weekly", "b1", "t1")), ErrTooManyConfigs)
	for tenant, want := range map[string]string{"t1": "daily", "t2": "other-tenant", "": "global"} {
		configs, err := m.ListConfigsByBucket(ctx, "b1", tenant)
		require.NoError(t, err)
		require.Len(t, configs, 1, tenant)
		assert.Equal(t, s3RowID("b1", tenant, want), configs[0].ID)
	}
	configs, err := m.ListConfigsByBucket(ctx, "none", "t1")
	require.NoError(t, err)
	assert.Empty(t, configs)
}
