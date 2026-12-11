package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/maxiofs/maxiofs/internal/layout"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The storage layout of a node already migrated is left as it is; a storage
// root the migration cannot read stops the node from starting on it.
func TestTheStorageLayoutIsMigratedOnce(t *testing.T) {
	s := newClusterTestNode(t)
	require.NoError(t, migrateStorageLayout(s.config, s.metadataStore))
	require.NoError(t, migrateStorageLayout(s.config, s.metadataStore), "again, nothing to do")

	notADirectory := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notADirectory, []byte("x"), 0o600))
	cfg := *s.config
	cfg.Storage.Root = notADirectory
	assert.ErrorContains(t, migrateStorageLayout(&cfg, s.metadataStore), "storage layout migration failed")
}

// What a migration moves or takes out of the index is counted again.
func TestAMigrationCountsTheObjectsAgain(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	for _, name := range []string{"one", "two"} {
		require.NoError(t, s.bucketManager.CreateBucket(ctx, "", name, ""))
		require.NoError(t, s.metadataStore.UpdateBucketMetrics(ctx, "", name, 99, 0))
	}
	objects := func(name string) int64 {
		b, err := s.metadataStore.GetBucket(ctx, "", name)
		require.NoError(t, err)
		return b.ObjectCount
	}
	require.NoError(t, migrateStorageLayout(s.config, s.metadataStore))
	assert.EqualValues(t, []int64{99, 99}, []int64{objects("one"), objects("two")}, "nothing was migrated")

	require.NoError(t, os.WriteFile(filepath.Join(s.config.Storage.Root, ".maxiofs-layout"), []byte("1"), 0o600))
	require.NoError(t, migrateStorageLayout(s.config, s.metadataStore))
	assert.EqualValues(t, []int64{0, 0}, []int64{objects("one"), objects("two")})
}

func TestWhatAMigrationCouldNotMoveIsLogged(t *testing.T) {
	logged := func(report *layout.Report) (lines []string) {
		hook := logtest.NewGlobal()
		defer func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) }()
		logLayoutReport(report)
		for _, e := range hook.AllEntries() {
			line := e.Level.String() + ": " + e.Message
			for _, field := range []string{"bucket", "object", "detail"} {
				if v, ok := e.Data[field]; ok {
					line += " " + field + "=" + v.(string)
				}
			}
			lines = append(lines, line)
		}
		return lines
	}
	assert.Empty(t, logged(&layout.Report{AlreadyCurrent: true}))
	assert.Equal(t, []string{"info: Removed folder objects earlier releases invented for parent prefixes"},
		logged(&layout.Report{AlreadyCurrent: true, FoldersPurged: 2}))
	assert.Equal(t, []string{
		"info: Storage layout migrated",
		"warning: Storage layout migration: bucket directory on disk is not in the metadata store — left in the old layout bucket=b",
		"warning: Storage layout migration: indexed object has no data on disk object=o1",
		"warning: Storage layout migration: object could not be migrated object=o2",
		"error: Storage layout migration: failure detail=d",
	}, logged(&layout.Report{Stranded: []string{"b"}, MissingData: []string{"o1"}, Damaged: []string{"o2"}, Failures: []string{"d"}}))
}
