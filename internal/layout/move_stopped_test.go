package layout

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/maxiofs/maxiofs/internal/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const wholeObject = "the whole object"

// stoppedMove is an object in the old layout, with its sidecar, and what a
// move stopped halfway left in the new one.
func stoppedMove(t *testing.T, leftover func(oldFull, newFull string)) (oldFull, newFull string) {
	t.Helper()
	dir := t.TempDir()
	oldFull, newFull = filepath.Join(dir, "old", "k"), filepath.Join(dir, "new", "k")
	require.NoError(t, os.MkdirAll(filepath.Dir(oldFull), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Dir(newFull), 0o750))
	require.NoError(t, os.WriteFile(oldFull, []byte(wholeObject), 0o640))
	require.NoError(t, os.WriteFile(oldFull+sidecarSuffix, []byte(`{"x-amz-meta-a":"1"}`), 0o640))
	leftover(oldFull, newFull)
	return oldFull, newFull
}

func movedPair(t *testing.T, newFull string) (string, map[string]string) {
	t.Helper()
	data, err := os.ReadFile(newFull)
	require.NoError(t, err)
	raw, err := os.ReadFile(newFull + sidecarSuffix)
	require.NoError(t, err)
	var sidecar map[string]string
	require.NoError(t, json.Unmarshal(raw, &sidecar))
	return string(data), sidecar
}

// A move stopped before the sidecar was written is done again from the
// original: what it left, part of a copy or a link, is not an object moved.
func TestAMoveStoppedBeforeItsSidecarIsDoneAgain(t *testing.T) {
	for name, leftover := range map[string]func(oldFull, newFull string){
		"part of a copy": func(_, newFull string) { require.NoError(t, os.WriteFile(newFull, []byte("the wh"), 0o640)) },
		"a link":         func(oldFull, newFull string) { require.NoError(t, os.Link(oldFull, newFull)) },
	} {
		oldFull, newFull := stoppedMove(t, leftover)
		ref := storage.ObjectRef{Bucket: "b", Key: "k"}

		moved, size, err := movePair(oldFull, newFull, ref, true)
		require.NoError(t, err, name)
		assert.True(t, moved, "a dry run counts it, %s", name)
		assert.EqualValues(t, len(wholeObject), size, name)

		moved, _, err = movePair(oldFull, newFull, ref, false)
		require.NoError(t, err, name)
		assert.True(t, moved, name)
		data, sidecar := movedPair(t, newFull)
		assert.Equal(t, wholeObject, data, name)
		assert.Equal(t, "1", sidecar["x-amz-meta-a"], name)
		assert.Equal(t, "k", sidecar[storage.MetadataKeyField], name)
		assert.NoFileExists(t, oldFull, name)
		assert.NoFileExists(t, oldFull+sidecarSuffix, name)
	}
}

// A move stopped after the new pair was written only has the original left to
// remove; a dry run says nothing is to move.
func TestAMoveStoppedAfterItsSidecarOnlyRemovesTheOriginal(t *testing.T) {
	oldFull, newFull := stoppedMove(t, func(_, newFull string) {
		require.NoError(t, os.WriteFile(newFull, []byte(wholeObject), 0o640))
		require.NoError(t, os.WriteFile(newFull+sidecarSuffix, []byte(`{"x-amz-meta-a":"2"}`), 0o640))
	})
	ref := storage.ObjectRef{Bucket: "b", Key: "k"}
	moved, _, err := movePair(oldFull, newFull, ref, true)
	require.NoError(t, err)
	assert.False(t, moved)
	assert.FileExists(t, oldFull)

	moved, _, err = movePair(oldFull, newFull, ref, false)
	require.NoError(t, err)
	assert.False(t, moved)
	_, sidecar := movedPair(t, newFull)
	assert.Equal(t, "2", sidecar["x-amz-meta-a"])
	assert.NoFileExists(t, oldFull)
}

// A copy holds the bytes of the original, and one that does not is refused;
// a copy from or to nowhere is an error.
func TestACopyIsCheckedAgainstTheOriginal(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	require.NoError(t, os.WriteFile(src, []byte(wholeObject), 0o640))
	require.NoError(t, copyFile(src, dst))
	require.NoError(t, verifyMoved(src, dst, int64(len(wholeObject)), false))

	require.NoError(t, os.WriteFile(dst, []byte("the whole OBJECT"), 0o640))
	assert.Error(t, verifyMoved(src, dst, int64(len(wholeObject)), false), "same size, other bytes")
	assert.NoError(t, verifyMoved(src, dst, int64(len(wholeObject)), true), "a link is checked by size")
	assert.Error(t, verifyMoved(src, dst, 3, true), "other size")

	assert.Error(t, copyFile(filepath.Join(dir, "none"), dst))
	assert.Error(t, copyFile(src, filepath.Join(dir, "no", "dir")))
}

// An object gone since it was listed is not moved; one that cannot be moved,
// a directory in its path, a sidecar that cannot be read, a directory where it
// goes, is an error and its pair stays where it was.
func TestAnObjectThatCannotBeMovedStays(t *testing.T) {
	ref := storage.ObjectRef{Bucket: "b", Key: "k"}
	gone, newFull := stoppedMove(t, func(oldFull, _ string) { require.NoError(t, os.Remove(oldFull)) })
	moved, _, err := movePair(gone, newFull, ref, false)
	require.NoError(t, err)
	assert.False(t, moved)
	assert.NoFileExists(t, newFull)

	for name, leftover := range map[string]func(oldFull, newFull string){
		"a directory in its path": func(oldFull, _ string) {
			require.NoError(t, os.Remove(oldFull))
			require.NoError(t, os.Mkdir(oldFull, 0o750))
		},
		"a sidecar that cannot be read": func(oldFull, _ string) {
			require.NoError(t, os.WriteFile(oldFull+sidecarSuffix, []byte("not json"), 0o640))
		},
		"a directory where it goes": func(_, newFull string) {
			require.NoError(t, os.MkdirAll(filepath.Join(newFull, "x"), 0o750))
		},
	} {
		oldFull, newFull := stoppedMove(t, leftover)
		before, _ := os.ReadFile(oldFull + sidecarSuffix)
		_, _, err := movePair(oldFull, newFull, ref, false)
		assert.Error(t, err, name)
		assert.NoFileExists(t, newFull+sidecarSuffix, name)
		after, _ := os.ReadFile(oldFull + sidecarSuffix)
		assert.Equal(t, before, after, name)
		assert.DirExists(t, filepath.Dir(oldFull), name)
		if info, err := os.Stat(oldFull); err == nil && !info.IsDir() {
			data, _ := os.ReadFile(oldFull)
			assert.Equal(t, wholeObject, string(data), name)
		}
	}
}

// An object whose size is not the one read when it was listed, changed since,
// is not placed, and its original stays.
func TestAnObjectThatChangedIsNotPlaced(t *testing.T) {
	oldFull, newFull := stoppedMove(t, func(string, string) {})
	assert.Error(t, placeObject(oldFull, newFull, int64(len(wholeObject))+1, map[string]string{}))
	assert.NoFileExists(t, newFull)
	assert.NoFileExists(t, newFull+sidecarSuffix)
	data, err := os.ReadFile(oldFull)
	require.NoError(t, err)
	assert.Equal(t, wholeObject, string(data))
}
