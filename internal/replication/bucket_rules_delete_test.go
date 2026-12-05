package replication

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Deleting a bucket deletes the rules whose source it is, in its tenant, and
// no other rule.
func TestABucketsRulesGoWithIt(t *testing.T) {
	manager, _ := setupTestManager(t)
	ctx := context.Background()
	for _, r := range []struct{ tenant, bucket string }{{"t1", "b"}, {"t1", "b"}, {"t1", "other"}, {"t2", "b"}} {
		require.NoError(t, manager.CreateRule(ctx, &ReplicationRule{
			TenantID: r.tenant, SourceBucket: r.bucket, DestinationBucket: "d", Enabled: true, Mode: ModeRealTime}))
	}
	left := func(tenant string) []string {
		rules, err := manager.ListRules(ctx, tenant)
		require.NoError(t, err)
		var sources []string
		for _, r := range rules {
			sources = append(sources, r.SourceBucket)
		}
		return sources
	}

	require.NoError(t, manager.DeleteBucketRules(ctx, "t1", "b"))
	assert.Equal(t, []string{"other"}, left("t1"))
	assert.Equal(t, []string{"b"}, left("t2"))
	require.NoError(t, manager.DeleteBucketRules(ctx, "t1", "none"), "a bucket without rules")
}
