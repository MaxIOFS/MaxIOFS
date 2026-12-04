package metadata

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	pebblev1 "github.com/cockroachdb/pebble"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeV1Store writes, in dataDir/metadata, a Pebble v1 database holding the
// entries of n objects of bucket b, as a release before Pebble v2 left it.
func writeV1Store(t *testing.T, dataDir string, n int) {
	t.Helper()
	db, err := pebblev1.Open(filepath.Join(dataDir, "metadata"), &pebblev1.Options{})
	require.NoError(t, err)
	for i := range n {
		key := fmt.Sprintf("k%05d", i)
		value := fmt.Sprintf(`{"bucket":"b","key":%q,"size":1,"etag":"e"}`, key)
		require.NoError(t, db.Set(objectKey("b", key), []byte(value), pebblev1.NoSync))
	}
	require.NoError(t, db.Close())
}

// openMigrated runs the migration a start runs, then opens the store as the
// start does.
func openMigrated(t *testing.T, dataDir string) *PebbleStore {
	t.Helper()
	require.NoError(t, MigrateFromPebbleV1IfNeeded(dataDir, logrus.StandardLogger()))
	store, err := NewPebbleStore(PebbleOptions{DataDir: dataDir, Logger: logrus.StandardLogger()})
	require.NoError(t, err)
	t.Cleanup(func() { store.Close() })
	return store
}

func assertObjects(t *testing.T, store *PebbleStore, n int) {
	t.Helper()
	objects, _, err := store.ListObjects(context.Background(), "b", "", "", n+10)
	require.NoError(t, err)
	assert.Len(t, objects, n)
}

// backups lists the copies of the v1 database a migration kept.
func backups(t *testing.T, dataDir string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(dataDir, "metadata_pebblev1_backup_*"))
	require.NoError(t, err)
	return found
}

func fileNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// A start on a Pebble v1 database migrates it: the store holds every entry,
// in more than one batch, each logged, and the v1 database is kept aside as
// it was.
func TestAStartMigratesAPebbleV1Store(t *testing.T) {
	dataDir := t.TempDir()
	writeV1Store(t, dataDir, 10_001)
	v1Files := fileNames(t, filepath.Join(dataDir, "metadata"))
	logger, hook := logtest.NewNullLogger()

	require.NoError(t, MigrateFromPebbleV1IfNeeded(dataDir, logger))

	assertObjects(t, openMigrated(t, dataDir), 10_001)
	kept := backups(t, dataDir)
	require.Len(t, kept, 1)
	assert.Equal(t, v1Files, fileNames(t, kept[0]), "the v1 database is opened to read only")
	assert.NoDirExists(t, filepath.Join(dataDir, "metadata_pebblev2"))
	var progress []any
	for _, entry := range hook.AllEntries() {
		if entry.Message == "Pebble v1→v2 migration progress" {
			progress = append(progress, entry.Data["keys_migrated"])
		}
	}
	assert.Equal(t, []any{int64(10_000)}, progress)
}

// A start on a store already in v2 changes nothing, and neither does one with
// no store yet.
func TestAStartLeavesAV2StoreAsItIs(t *testing.T) {
	dataDir := t.TempDir()
	require.NoError(t, MigrateFromPebbleV1IfNeeded(dataDir, logrus.StandardLogger()))
	assert.NoDirExists(t, filepath.Join(dataDir, "metadata"), "no store yet: nothing made")

	store := openMigrated(t, dataDir)
	require.NoError(t, store.PutObject(context.Background(), &ObjectMetadata{Bucket: "b", Key: "k", Size: 1, ETag: "e"}))
	require.NoError(t, store.Close())

	assertObjects(t, openMigrated(t, dataDir), 1)
	assert.Empty(t, backups(t, dataDir))
}

// A migration that stopped after the v1 database was set aside, before the v2
// one took its place, is finished at the next start.
func TestAStartFinishesAMigrationStoppedBetweenTheRenames(t *testing.T) {
	dataDir := t.TempDir()
	writeV1Store(t, dataDir, 3)
	require.NoError(t, MigrateFromPebbleV1IfNeeded(dataDir, logrus.StandardLogger()))
	// As it stood between the renames: v2 in the temporary directory, not
	// yet marked, and no metadata.
	tmp := filepath.Join(dataDir, "metadata_pebblev2")
	require.NoError(t, os.Rename(filepath.Join(dataDir, "metadata"), tmp))
	require.NoError(t, os.Remove(filepath.Join(tmp, PebbleV2SentinelFile)))

	assertObjects(t, openMigrated(t, dataDir), 3)
	assert.NoDirExists(t, tmp)
	assert.Len(t, backups(t, dataDir), 1, "the copy is not migrated again")
	assert.FileExists(t, filepath.Join(dataDir, "metadata", PebbleV2SentinelFile))
}

// A migration that stopped while it copied leaves the v1 database as it was:
// the next start drops the partial copy and migrates again.
func TestAStartRedoesAMigrationStoppedWhileCopying(t *testing.T) {
	dataDir := t.TempDir()
	writeV1Store(t, dataDir, 3)
	partial := filepath.Join(dataDir, "metadata_pebblev2")
	require.NoError(t, os.MkdirAll(partial, 0750))
	require.NoError(t, os.WriteFile(filepath.Join(partial, "000001.log"), []byte("partial"), 0640))

	assertObjects(t, openMigrated(t, dataDir), 3)
	assert.NoDirExists(t, partial)
}

// A store whose format mark was never written, as a first start stopped right
// after opening it leaves it, starts with its entries: a migration copies it
// again, which changes nothing.
func TestAStartOpensAV2StoreWithoutItsFormatMark(t *testing.T) {
	dataDir := t.TempDir()
	store := openMigrated(t, dataDir)
	require.NoError(t, store.PutObject(context.Background(), &ObjectMetadata{Bucket: "b", Key: "k", Size: 1, ETag: "e"}))
	require.NoError(t, store.Close())
	require.NoError(t, os.Remove(filepath.Join(dataDir, "metadata", PebbleV2SentinelFile)))

	assertObjects(t, openMigrated(t, dataDir), 1)
}

// An empty metadata directory, as a first start stopped before it opened the
// store leaves it, is a new store: the next start opens it.
func TestAStartOpensAnEmptyMetadataDirectory(t *testing.T) {
	dataDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dataDir, "metadata"), 0750))

	assertObjects(t, openMigrated(t, dataDir), 0)
	assert.Empty(t, backups(t, dataDir))
}
