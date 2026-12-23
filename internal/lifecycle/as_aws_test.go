package lifecycle

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A rule on a date goes on after it, as in AWS: it takes what is written later.
func TestARuleOnADateGoesOnAfterIt(t *testing.T) {
	past := time.Now().UTC().AddDate(0, 0, -5)
	ctx := context.Background()

	worker, objects := storedRulesWorker(t, bucket.LifecycleRule{ID: "e", Status: "Enabled", Expiration: &bucket.LifecycleExpiration{Date: &past}})
	putObject(t, objects, "k", 4, nil)
	require.NoError(t, worker.processLifecyclePolicies(ctx))
	assert.False(t, kept(t, objects, "k"))

	worker, objects = storedRulesWorker(t, bucket.LifecycleRule{ID: "t", Status: "Enabled",
		Transitions: []bucket.LifecycleTransition{{Date: &past, StorageClass: "GLACIER"}}})
	putObject(t, objects, "k", 4, nil)
	require.NoError(t, worker.processLifecyclePolicies(ctx))
	assert.Equal(t, "GLACIER", classOf(t, objects, "k"))
}

// An expiration by days removes the delete markers left alone once they are
// that old, as in AWS; one with a version behind it stays.
func TestAnExpirationByDaysRemovesTheDeleteMarkersLeftAlone(t *testing.T) {
	days := 5
	worker, objects := storedRulesWorker(t, bucket.LifecycleRule{ID: "e", Status: "Enabled",
		Filter: bucket.LifecycleFilter{Prefix: "logs/"}, Expiration: &bucket.LifecycleExpiration{Days: &days}})
	ctx := context.Background()
	require.NoError(t, worker.bucketManager.SetVersioning(ctx, "", "lifecycle", &bucket.VersioningConfig{Status: "Enabled"}))
	for _, key := range []string{"logs/alone", "logs/behind", "other"} {
		put, err := objects.PutObject(ctx, "lifecycle", key, bytes.NewReader([]byte("data")), http.Header{})
		require.NoError(t, err)
		_, err = objects.DeleteObject(ctx, "lifecycle", key, false)
		require.NoError(t, err)
		if key != "logs/behind" {
			_, err = objects.DeleteObject(ctx, "lifecycle", key, false, put.VersionID)
			require.NoError(t, err)
		}
	}
	left := func() map[string]int {
		versions, err := worker.metadataStore.ListAllObjectVersions(ctx, "lifecycle", "", 0)
		require.NoError(t, err)
		count := map[string]int{}
		for _, v := range versions {
			count[v.Key]++
		}
		return count
	}

	worker.now = later(4)
	require.NoError(t, worker.processLifecyclePolicies(ctx))
	assert.Equal(t, map[string]int{"logs/alone": 1, "logs/behind": 2, "other": 1}, left())
	worker.now = later(6)
	require.NoError(t, worker.processLifecyclePolicies(ctx))
	assert.Equal(t, map[string]int{"logs/behind": 2, "other": 1}, left())
}

// staleVersions answers the versions listed before the null one was written again.
type staleVersions struct {
	metadata.Store
	listed []*metadata.ObjectVersion
}

func (s staleVersions) ListAllObjectVersions(context.Context, string, string, int) ([]*metadata.ObjectVersion, error) {
	return s.listed, nil
}

// The null version written again while the pass runs is another write: it stays.
func TestTheNullVersionWrittenAgainDuringThePassStays(t *testing.T) {
	worker, objects := storedRulesWorker(t, bucket.LifecycleRule{ID: "n", Status: "Enabled",
		NoncurrentVersionExpiration: &bucket.NoncurrentVersionExpiration{NoncurrentDays: 1}})
	ctx := context.Background()
	version := func(status string) {
		require.NoError(t, worker.bucketManager.SetVersioning(ctx, "", "lifecycle", &bucket.VersioningConfig{Status: status}))
		putObject(t, objects, "k", 4, nil)
	}
	version("Suspended")
	version("Enabled")
	listed, err := worker.metadataStore.ListAllObjectVersions(ctx, "lifecycle", "", 0)
	require.NoError(t, err)
	require.Len(t, listed, 2)
	version("Suspended")

	worker.metadataStore = staleVersions{worker.metadataStore, listed}
	worker.now = later(3)
	require.NoError(t, worker.processLifecyclePolicies(ctx))
	current, err := objects.GetObjectMetadata(ctx, "lifecycle", "k")
	require.NoError(t, err)
	assert.Empty(t, current.VersionID, "the null version is the current one")
}

// rewriter writes a key again once the pass has listed it.
type rewriter struct{ object.Manager }

func (m rewriter) ListObjects(ctx context.Context, bucketPath, prefix, delimiter, marker string, maxKeys int) (*object.ListObjectsResult, error) {
	listed, err := m.Manager.ListObjects(ctx, bucketPath, prefix, delimiter, marker, maxKeys)
	if err == nil {
		_, err = m.PutObject(ctx, bucketPath, "k", bytes.NewReader([]byte("new")), http.Header{})
	}
	return listed, err
}

// An object written again while the pass runs is another write: it stays.
func TestAnObjectWrittenAgainDuringThePassStays(t *testing.T) {
	for _, versioning := range []string{"", "Enabled", "Suspended"} {
		t.Run("versioning "+versioning, func(t *testing.T) {
			days := 1
			worker, objects := storedRulesWorker(t, bucket.LifecycleRule{ID: "e", Status: "Enabled", Expiration: &bucket.LifecycleExpiration{Days: &days}})
			ctx := context.Background()
			if versioning != "" {
				require.NoError(t, worker.bucketManager.SetVersioning(ctx, "", "lifecycle", &bucket.VersioningConfig{Status: versioning}))
			}
			putObject(t, objects, "k", 4, nil)
			putObject(t, objects, "old", 4, nil)
			worker.objectManager = rewriter{objects}
			worker.now = later(3)
			require.NoError(t, worker.processLifecyclePolicies(ctx))
			assert.True(t, kept(t, objects, "k"), "the new write")
			assert.False(t, kept(t, objects, "old"))
		})
	}
}
