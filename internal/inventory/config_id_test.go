package inventory

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The id the S3 API gives a configuration is its bucket's: another bucket,
// of the same tenant or another, has its own by that id, and reaches no
// other's. One the console made is found by its own.
func TestAConfigurationsIDIsItsBuckets(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	manager := NewManager(db)
	ctx := context.Background()
	buckets := [][2]string{{"b1", "t1"}, {"b2", "t1"}, {"b1", "t2"}, {"b3", ""}}
	for _, b := range buckets {
		c := newTestConfig("daily", b[0], b[1])
		c.DestinationPrefix = b[1] + b[0]
		require.NoError(t, manager.UpsertConfigByID(ctx, c), b)
	}
	for _, b := range buckets {
		c, err := manager.GetConfigByID(ctx, b[0], b[1], "daily")
		require.NoError(t, err, b)
		assert.Equal(t, "daily", c.S3ID())
		assert.Equal(t, b[1]+b[0], c.DestinationPrefix)
	}
	require.NoError(t, manager.DeleteConfigByID(ctx, "b1", "t1", "daily"))
	require.ErrorIs(t, manager.DeleteConfigByID(ctx, "b1", "t1", "daily"), ErrConfigNotFound)
	for _, b := range buckets[1:] {
		_, err := manager.GetConfigByID(ctx, b[0], b[1], "daily")
		require.NoError(t, err, b)
	}

	made := newTestConfig("made-by-the-console", "b1", "t1")
	require.NoError(t, manager.CreateConfig(ctx, made))
	ran := int64(1_700_000_000)
	made.LastRunAt = &ran
	require.NoError(t, manager.UpdateConfig(ctx, made))
	edited := newTestConfig("made-by-the-console", "b1", "t1")
	edited.Frequency = "weekly"
	require.NoError(t, manager.UpsertConfigByID(ctx, edited))
	got, err := manager.GetConfigByID(ctx, "b1", "t1", "made-by-the-console")
	require.NoError(t, err)
	assert.Equal(t, "made-by-the-console", got.S3ID())
	assert.Equal(t, "weekly", got.Frequency)
	require.NotNil(t, got.LastRunAt)
	assert.Equal(t, ran, *got.LastRunAt)
	_, err = manager.GetConfigByID(ctx, "b2", "t1", "made-by-the-console")
	assert.ErrorIs(t, err, ErrConfigNotFound)
	assert.ErrorIs(t, manager.DeleteConfigByID(ctx, "b2", "t1", "made-by-the-console"), ErrConfigNotFound)

	assert.ErrorIs(t, manager.UpsertConfigByID(ctx, newTestConfig("another", "b1", "t1")), ErrTooManyConfigs)
}
