package idp

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Re-encryption rewrites the providers' refresh tokens kept with the sessions,
// leaves the ones the new secret encrypted, and ends a session whose token
// neither decrypts. A rewrite is later than the session's last change: the
// nodes of a cluster keep the later copy of a session.
func TestReencryptRewritesTheSessionTokens(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()
	seal := func(secret string) string {
		sealed, err := Encrypt("token", secret)
		require.NoError(t, err)
		return sealed
	}
	changed := time.Now().UnixNano()
	tokens := map[string]string{"old": seal("old"), "new": seal("new"), "lost": seal("other"), "none": ""}
	for id, token := range tokens {
		_, err := store.db.Exec(`INSERT INTO console_sessions (id, user_id, method, idp_refresh_token, created_at, refreshed_at, expires_at, updated_at)
			VALUES (?, 'u', 'oauth', ?, 1, 1, ?, ?)`, id, token, time.Now().Add(time.Hour).Unix(), changed)
		require.NoError(t, err)
	}

	refused, err := store.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	for _, secrets := range [][2]string{{"", "new"}, {"old", ""}} {
		_, err := ReencryptSessionTokens(ctx, refused, secrets[0], secrets[1])
		assert.ErrorIs(t, err, errSecretRequired, "both secrets are needed: %q", secrets)
	}
	require.NoError(t, refused.Rollback())

	tx, err := store.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	names, err := ReencryptSessionTokens(ctx, tx, "old", "new")
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	assert.Empty(t, names)

	type session struct {
		token              string
		revoked, updatedAt int64
	}
	read := func(id string) session {
		var s session
		require.NoError(t, store.db.QueryRow(`SELECT idp_refresh_token, revoked_at, updated_at FROM console_sessions WHERE id = ?`, id).
			Scan(&s.token, &s.revoked, &s.updatedAt))
		return s
	}
	old := read("old")
	plain, err := Decrypt(old.token, "new")
	require.NoError(t, err)
	assert.Equal(t, "token", plain)
	assert.Greater(t, old.updatedAt, changed)

	assert.Equal(t, session{token: tokens["new"], updatedAt: changed}, read("new"))
	assert.Equal(t, session{updatedAt: changed}, read("none"))

	lost := read("lost")
	assert.Empty(t, lost.token)
	assert.NotZero(t, lost.revoked)
	assert.Greater(t, lost.updatedAt, changed)
}
