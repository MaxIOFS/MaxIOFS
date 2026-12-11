package server

import (
	"context"
	"fmt"

	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/maxiofs/maxiofs/internal/layout"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/sirupsen/logrus"
)

func migrateStorageLayout(cfg *config.Config, store metadata.Store) error {
	report, err := layout.Migrate(context.Background(), layout.Options{
		Root:   cfg.Storage.Root,
		Store:  store,
		Logger: logrus.StandardLogger(),
	})
	if err != nil {
		return fmt.Errorf("storage layout migration failed: %w", err)
	}
	if !report.AlreadyCurrent || report.FoldersPurged > 0 {
		recountBuckets(store)
	}
	logLayoutReport(report)
	return nil
}

// logLayoutReport logs what a migration moved, and what it could not.
func logLayoutReport(report *layout.Report) {
	if report.AlreadyCurrent {
		if report.FoldersPurged > 0 {
			logrus.WithField("folders", report.FoldersPurged).
				Info("Removed folder objects earlier releases invented for parent prefixes")
		}
		return
	}

	logrus.WithFields(logrus.Fields{
		"buckets":           report.Buckets,
		"buckets_skipped":   report.BucketsSkipped,
		"files_moved":       report.ObjectsMoved + report.VersionsMoved,
		"from_object_path":  report.ObjectsMoved,
		"from_versions_dir": report.VersionsMoved,
		"markers_created":   report.MarkersCreated,
		"folders_purged":    report.FoldersPurged,
		"bytes":             report.BytesMoved,
	}).Info("Storage layout migrated")

	for _, problem := range []struct {
		level          logrus.Level
		field, message string
		entries        []string
	}{
		{logrus.WarnLevel, "bucket", "bucket directory on disk is not in the metadata store — left in the old layout", report.Stranded},
		{logrus.WarnLevel, "object", "indexed object has no data on disk", report.MissingData},
		{logrus.WarnLevel, "object", "object could not be migrated", report.Damaged},
		{logrus.ErrorLevel, "detail", "failure", report.Failures},
	} {
		for _, entry := range problem.entries {
			logrus.WithField(problem.field, entry).Log(problem.level, "Storage layout migration: "+problem.message)
		}
	}
}

// recountBuckets rebuilds the cached object count and size of every bucket. The
// migration writes index entries directly — it removes the invented folder
// objects and adds the marker files — so the counters the console reads are out
// by whatever it changed until something recalculates them.
func recountBuckets(store metadata.Store) {
	ctx := context.Background()
	buckets, err := store.ListBuckets(ctx, "")
	if err != nil {
		logrus.WithError(err).Warn("Could not list buckets to rebuild their counters after the layout migration")
		return
	}
	for _, b := range buckets {
		if err := store.RecalculateBucketStats(ctx, b.TenantID, b.Name); err != nil {
			logrus.WithError(err).WithField("bucket", b.Name).
				Warn("Could not rebuild the bucket counters after the layout migration")
		}
	}
	logrus.WithField("buckets", len(buckets)).Info("Bucket counters rebuilt after the layout migration")
}
