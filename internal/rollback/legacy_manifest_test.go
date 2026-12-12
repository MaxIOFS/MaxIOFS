package rollback_test

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/maxiofs/maxiofs/internal/rollback"
	"github.com/maxiofs/maxiofs/internal/storage"
	"github.com/stretchr/testify/require"
)

// A copy retained by an earlier release records no committed identity: the
// size and ETag stored with the copy decide whether the write committed.
func TestALegacyManifestIsDecidedByTheStoredIdentity(t *testing.T) {
	const before = "identical length content AAA"
	const after = "identical length content BBB"
	for _, committed := range []bool{false, true} {
		f := setupUndo(t)
		_, err := f.manager.PutObject(t.Context(), "undo", "key", strings.NewReader(before), http.Header{})
		require.NoError(t, err)
		ref := storage.ObjectRef{Bucket: "undo", Key: "key"}
		reader, meta, err := f.backend.Get(t.Context(), ref)
		require.NoError(t, err)
		reader.Close()
		_, manifestPath := f.retainObjectCopy(t, "key")
		require.NoError(t, os.Remove(manifestPath))
		require.NoError(t, rollback.WriteObjectManifest(manifestPath, ref, meta, nil))
		writer := f.crashed
		if committed {
			writer = f.manager
		}
		_, err = writer.PutObject(t.Context(), "undo", "key", strings.NewReader(after), http.Header{})
		require.NoError(t, err)

		report := f.undo(t)
		_, data := f.readObject(t, "key")
		if committed {
			require.Equal(t, 0, report.ObjectsRestored)
			require.Equal(t, after, data)
		} else {
			require.Equal(t, 1, report.ObjectsRestored)
			require.Equal(t, before, data)
		}
		f.requireNoRetainedFiles(t)
	}
}

// A manifest whose copy is gone has nothing to put back and is discarded.
func TestAManifestWithoutItsCopyIsDiscarded(t *testing.T) {
	f := setupUndo(t)
	_, err := f.manager.PutObject(t.Context(), "undo", "key", strings.NewReader("before"), http.Header{})
	require.NoError(t, err)
	dataPath, _ := f.retainObjectCopy(t, "key")
	require.NoError(t, os.Remove(dataPath))
	report := f.undo(t)
	require.Equal(t, 0, report.ObjectsRestored)
	f.requireNoRetainedFiles(t)
}
