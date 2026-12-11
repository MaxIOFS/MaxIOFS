package auth

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A transaction that reads before it writes is not refused because another
// connection wrote meanwhile: the other waits for it.
func TestATransactionThatReadsFirstWaitsForNoOther(t *testing.T) {
	store, err := NewSQLiteStore(t.TempDir())
	require.NoError(t, err)
	defer store.Close()
	_, err = store.db.Exec(`CREATE TABLE counted (n INTEGER)`)
	require.NoError(t, err)

	const writers, each = 8, 25
	failed := make(chan error, writers)
	for range writers {
		go func() {
			failed <- func() error {
				for range each {
					tx, err := store.db.Begin()
					if err != nil {
						return err
					}
					var n int
					if err := tx.QueryRow(`SELECT COUNT(*) FROM counted`).Scan(&n); err != nil {
						return err
					}
					if _, err := tx.Exec(`INSERT INTO counted VALUES (?)`, n); err != nil {
						_ = tx.Rollback()
						return err
					}
					if err := tx.Commit(); err != nil {
						return err
					}
				}
				return nil
			}()
		}()
	}
	for range writers {
		require.NoError(t, <-failed)
	}
	var total, distinct int
	require.NoError(t, store.db.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT n) FROM counted`).Scan(&total, &distinct))
	require.Equal(t, []int{writers * each, writers * each}, []int{total, distinct})
}
