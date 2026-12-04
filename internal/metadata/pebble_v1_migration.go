package metadata

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	pebblev1 "github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/v2"
	"github.com/sirupsen/logrus"
)

// PebbleV2SentinelFile is written inside the metadata directory after a
// successful Pebble v2 open (or after a v1→v2 migration).  Its presence tells
// MigrateFromPebbleV1IfNeeded that the directory is already in v2 format.
const PebbleV2SentinelFile = "PEBBLE_FORMAT_V2"

// MigrateFromPebbleV1IfNeeded migrates, before the store opens, a metadata
// directory a release before Pebble v2 wrote, and finishes a migration a stop
// interrupted.
func MigrateFromPebbleV1IfNeeded(dataDir string, logger *logrus.Logger) error {
	metaDir := filepath.Join(dataDir, "metadata")
	v2TmpDir := filepath.Join(dataDir, "metadata_pebblev2")
	if done, err := finishInterruptedMigration(metaDir, v2TmpDir, logger); done {
		return err
	}
	if !holdsV1Store(metaDir) {
		return nil
	}

	logger.Info("Pebble v1 metadata format detected; migrating to v2 (this may take a moment)…")
	migrated, err := runPebbleV1toV2Migration(metaDir, v2TmpDir, logger)
	if err != nil {
		_ = os.RemoveAll(v2TmpDir)
		return fmt.Errorf("Pebble v1→v2 migration failed after %d keys: %w", migrated, err)
	}
	return promoteMigrated(dataDir, metaDir, v2TmpDir, migrated, logger)
}

// finishInterruptedMigration finishes a migration a stop interrupted. One
// stopped after the v1 store was set aside puts the copy in its place: done
// says the copy is the store, which marks its format when it opens. One
// stopped while it copied drops the partial copy; the v1 store is as it was.
// An error comes with done.
func finishInterruptedMigration(metaDir, v2TmpDir string, logger *logrus.Logger) (done bool, err error) {
	if _, err := os.Stat(v2TmpDir); err != nil {
		return false, nil
	}
	if _, err := os.Stat(metaDir); !os.IsNotExist(err) {
		_ = os.RemoveAll(v2TmpDir)
		return false, nil
	}
	logger.Info("Recovering incomplete Pebble v1→v2 migration: promoting tmp directory…")
	if err := os.Rename(v2TmpDir, metaDir); err != nil {
		return true, fmt.Errorf("failed to recover Pebble v2 migration: %w", err)
	}
	logger.Info("Pebble v1→v2 migration recovery complete")
	return true, nil
}

// holdsV1Store reports whether metaDir holds a store without the v2 format
// mark. A missing or empty directory holds none: it is a new store, as a first
// start stopped before it opened one leaves it.
func holdsV1Store(metaDir string) bool {
	entries, err := os.ReadDir(metaDir)
	if err != nil || len(entries) == 0 {
		return false
	}
	_, err = os.Stat(filepath.Join(metaDir, PebbleV2SentinelFile))
	return os.IsNotExist(err)
}

// promoteMigrated sets the v1 store aside and puts the migrated one in its
// place.
func promoteMigrated(dataDir, metaDir, v2TmpDir string, migrated int64, logger *logrus.Logger) error {
	backupDir := filepath.Join(dataDir,
		fmt.Sprintf("metadata_pebblev1_backup_%s", time.Now().Format("20060102_150405")))
	if err := os.Rename(metaDir, backupDir); err != nil {
		_ = os.RemoveAll(v2TmpDir)
		return fmt.Errorf("failed to rename v1 metadata directory: %w", err)
	}
	if err := os.Rename(v2TmpDir, metaDir); err != nil {
		// Best-effort restore
		_ = os.Rename(backupDir, metaDir)
		return fmt.Errorf("failed to promote v2 metadata directory: %w", err)
	}
	// Write sentinel so future starts skip this check
	_ = os.WriteFile(filepath.Join(metaDir, PebbleV2SentinelFile), []byte("v2\n"), 0640)

	logger.WithFields(logrus.Fields{
		"migrated_keys": migrated,
		"backup_dir":    backupDir,
	}).Info("Pebble v1→v2 migration complete")
	return nil
}

// runPebbleV1toV2Migration reads every key from the v1 database and writes it
// into a new v2 database at v2Dir.  Returns the number of keys migrated.
func runPebbleV1toV2Migration(v1Dir, v2Dir string, logger *logrus.Logger) (int64, error) {
	v1db, err := pebblev1.Open(v1Dir, &pebblev1.Options{
		ReadOnly: true,
		Logger:   &pebbleLogger{logger: logger}, // satisfies pebblev1.Logger (Infof+Fatalf)
	})
	if err != nil {
		return 0, fmt.Errorf("failed to open Pebble v1 database: %w", err)
	}
	defer v1db.Close() //nolint:errcheck

	if err := os.MkdirAll(v2Dir, 0750); err != nil {
		return 0, fmt.Errorf("failed to create v2 migration directory: %w", err)
	}
	v2cache := pebble.NewCache(256 << 20)
	defer v2cache.Unref()
	v2db, err := pebble.Open(v2Dir, &pebble.Options{
		Cache:  v2cache,
		Levels: [7]pebble.LevelOptions{},
		Logger: &pebbleLogger{logger: logger},
	})
	if err != nil {
		return 0, fmt.Errorf("failed to open Pebble v2 migration database: %w", err)
	}
	defer v2db.Close() //nolint:errcheck

	iter, err := v1db.NewIter(nil)
	if err != nil {
		return 0, fmt.Errorf("failed to create v1 iterator: %w", err)
	}
	defer iter.Close() //nolint:errcheck

	copied, err := copyKeys(iter, v2db, logger)
	if err != nil {
		return copied, err
	}
	if err := v2db.Flush(); err != nil {
		return copied, fmt.Errorf("failed to flush v2 database after migration: %w", err)
	}
	return copied, nil
}

// copyKeys writes every key iter gives into v2db, in batches; the last one is
// synced. A batch copies what it is given.
func copyKeys(iter *pebblev1.Iterator, v2db *pebble.DB, logger *logrus.Logger) (int64, error) {
	const batchSize = 10_000
	var copied int64
	batch := v2db.NewBatch()
	defer func() { _ = batch.Close() }()
	for iter.First(); iter.Valid(); iter.Next() {
		if err := batch.Set(iter.Key(), iter.Value(), nil); err != nil {
			return copied, fmt.Errorf("failed to stage key in v2 batch: %w", err)
		}
		copied++
		if copied%batchSize != 0 {
			continue
		}
		if err := batch.Commit(pebble.NoSync); err != nil {
			return copied, fmt.Errorf("failed to commit v2 batch at key %d: %w", copied, err)
		}
		_ = batch.Close()
		batch = v2db.NewBatch()
		logger.WithField("keys_migrated", copied).Info("Pebble v1→v2 migration progress")
	}
	if err := iter.Error(); err != nil {
		return copied, fmt.Errorf("v1 iterator error: %w", err)
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		return copied, fmt.Errorf("failed to commit final v2 batch: %w", err)
	}
	return copied, nil
}
