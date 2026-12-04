package migrations

import (
	"database/sql"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A migration whose statement fails runs none after it, keeps none before it,
// and is not recorded: the next start runs it again.
func TestAMigrationStopsAtTheStatementThatFails(t *testing.T) {
	db := createTestDB(t)
	m := &MigrationManager{db: db, logger: logrus.New(), migrations: []Migration{{
		Version:     1,
		Description: "fails halfway",
		Up: func(tx *sql.Tx) error {
			return execAll(tx, `CREATE TABLE before_it (x)`, `NOT A STATEMENT`, `CREATE TABLE after_it (x)`)
		},
	}}}

	require.Error(t, m.Migrate())

	for _, table := range []string{"before_it", "after_it"} {
		var n int
		require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = ?`, table).Scan(&n))
		assert.Zero(t, n, table)
	}
	version, err := m.GetCurrentVersion()
	require.NoError(t, err)
	assert.Zero(t, version)
}
