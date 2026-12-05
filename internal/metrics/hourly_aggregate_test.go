package metrics

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Snapshots older than a week are averaged a whole hour at a time: the hour a
// week ago is left until all of it is older, so its average is not of a part.
func TestAnHourIsAveragedWhole(t *testing.T) {
	if time.Since(time.Now().Truncate(time.Hour)) < 2*time.Second {
		time.Sleep(2 * time.Second)
	}
	store, err := NewBadgerHistoryStore(createTestPebbleStore(t), 30)
	require.NoError(t, err)
	weekAgo := time.Now().Add(-7 * 24 * time.Hour)
	split := weekAgo.Truncate(time.Hour)
	whole := split.Add(-time.Hour)
	put := func(at time.Time, v float64) {
		data, err := json.Marshal(MetricSnapshot{Timestamp: at, Type: "s3", Data: map[string]interface{}{"v": v}})
		require.NoError(t, err)
		require.NoError(t, store.kvStore.RawBatch(context.Background(), map[string][]byte{store.snapshotKey("s3", at): data}, nil))
	}
	put(whole, 1)
	put(whole.Add(30*time.Minute), 3)
	put(split, 10)
	put(weekAgo.Add(time.Minute), 20)

	hooks := logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks))
	defer logrus.StandardLogger().ReplaceHooks(hooks)
	logged := logtest.NewGlobal()
	require.NoError(t, store.AggregateHourlyMetrics())
	for _, e := range logged.AllEntries() {
		assert.Greater(t, e.Level, logrus.ErrorLevel, "nothing failed: %s", e.Message)
	}
	aggregates, err := store.GetAggregatedSnapshots("s3", whole.Add(-time.Hour), split.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, aggregates, 1)
	assert.True(t, whole.Equal(aggregates[0].Timestamp), "at the hour: %v", aggregates[0].Timestamp)
	assert.Equal(t, 2.0, aggregates[0].Data["v"])
	raw, err := store.GetSnapshots("s3", split, weekAgo.Add(time.Hour))
	require.NoError(t, err)
	assert.Len(t, raw, 2, "the hour a week ago stays as it is")
}
