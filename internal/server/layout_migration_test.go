package server

import (
	"os"
	"path/filepath"
	"testing"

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
