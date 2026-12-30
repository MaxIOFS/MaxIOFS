package object

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func managerWithBucket(t *testing.T, versioning string) (*objectManager, storage.Backend, metadata.Store) {
	t.Helper()
	om, backend, meta := setupManagerWithConfigKey(t)
	b := &metadata.BucketMetadata{Name: "v", OwnerID: "o"}
	if versioning != "" {
		b.Versioning = &metadata.VersioningMetadata{Status: versioning}
	}
	require.NoError(t, meta.CreateBucket(t.Context(), b))
	return om, backend, meta
}

// A version whose data is gone is not found.
func TestAVersionWithoutItsDataIsNotFound(t *testing.T) {
	om, backend, _ := managerWithBucket(t, "Enabled")
	obj, err := om.PutObject(t.Context(), "v", "k", strings.NewReader("data"), http.Header{})
	require.NoError(t, err)
	require.NoError(t, backend.Delete(t.Context(), om.versionRef("v", "k", obj.VersionID)))
	_, err = om.GetObjectMetadata(t.Context(), "v", "k", obj.VersionID)
	require.ErrorIs(t, err, ErrObjectNotFound)
}

// The delete marker of a cluster object is not an object, though its entry
// names holders.
func TestADeleteMarkerWithHoldersIsNotAnObject(t *testing.T) {
	om, _, meta := managerWithBucket(t, "Enabled")
	require.NoError(t, meta.PutObject(t.Context(), &metadata.ObjectMetadata{
		Bucket: "v", Key: "k", VersionID: "m1", IsLatest: true, LastModified: time.Now(), Locations: []string{"node-1"},
	}))
	_, err := om.GetObjectMetadata(t.Context(), "v", "k")
	require.ErrorIs(t, err, ErrObjectNotFound)
}

// A copy of a delete marker stays a delete marker in a bucket without
// versioning.
func TestACopiedDeleteMarkerStaysAMarkerWithoutVersioning(t *testing.T) {
	om, _, meta := managerWithBucket(t, "")
	_, err := om.PutObject(t.Context(), "v", "k", strings.NewReader("data"), http.Header{})
	require.NoError(t, err)
	markerID := generateVersionID()
	got, err := om.DeleteObject(WithReplicatedVersionID(t.Context(), markerID), "v", "k", false)
	require.NoError(t, err)
	assert.Equal(t, markerID, got)
	marker, err := meta.GetObject(t.Context(), "v", "k", markerID)
	require.NoError(t, err)
	assert.True(t, isMetadataDeleteMarker(marker))
}

// A copy of a null delete marker made in the same second as the null version
// does not replace it.
func TestACopiedNullMarkerOfTheSameSecondKeepsTheNullVersion(t *testing.T) {
	om, _, meta := managerWithBucket(t, "Suspended")
	_, err := om.PutObject(t.Context(), "v", "k", strings.NewReader("data"), http.Header{})
	require.NoError(t, err)
	null, err := meta.GetObject(t.Context(), "v", "k", metadata.NullVersionID)
	require.NoError(t, err)
	copyCtx := WithReplicatedLastModified(WithReplicatedVersionID(t.Context(), metadata.NullVersionID), null.LastModified)
	got, err := om.DeleteObject(copyCtx, "v", "k", false)
	require.NoError(t, err)
	assert.Equal(t, metadata.NullVersionID, got)
	kept, err := meta.GetObject(t.Context(), "v", "k", metadata.NullVersionID)
	require.NoError(t, err)
	assert.False(t, isMetadataDeleteMarker(kept))
}

// Within one second, when each was written says whether a copied null marker
// comes after the null version, current or behind a newer one.
func TestACopiedNullMarkerWrittenAfterTheNullVersionReplacesIt(t *testing.T) {
	for name, behind := range map[string]bool{"current": false, "behind a newer version": true} {
		for step, replaces := range map[time.Duration]bool{time.Nanosecond: true, -time.Nanosecond: false} {
			om, _, meta := managerWithBucket(t, "Suspended")
			_, err := om.PutObject(t.Context(), "v", "k", strings.NewReader("data"), http.Header{})
			require.NoError(t, err)
			if behind {
				_, err = om.PutObject(WithReplicatedVersionID(t.Context(), generateVersionID()), "v", "k", strings.NewReader("newer"), http.Header{})
				require.NoError(t, err)
			}
			null, err := meta.GetObject(t.Context(), "v", "k", metadata.NullVersionID)
			require.NoError(t, err)
			copyCtx := WithReplicatedWrittenAt(WithReplicatedLastModified(WithReplicatedVersionID(t.Context(), metadata.NullVersionID), null.LastModified),
				null.WrittenAt+int64(step))
			_, err = om.DeleteObject(copyCtx, "v", "k", false)
			require.NoError(t, err)
			now, err := meta.GetObject(t.Context(), "v", "k", metadata.NullVersionID)
			require.NoError(t, err)
			assert.Equal(t, replaces, isMetadataDeleteMarker(now), "%s, %s", name, step)
		}
	}
}
