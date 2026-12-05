package auth

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withBackupCodes turns on 2FA for a user with n backup codes, and returns them.
func withBackupCodes(t *testing.T, am *authManager, userID string, n int) []string {
	t.Helper()
	codes, err := GenerateBackupCodes()
	require.NoError(t, err)
	codes = codes[:n]
	hashed := make([]string, n)
	for i, code := range codes {
		hashed[i], err = HashBackupCode(code)
		require.NoError(t, err)
	}
	require.NoError(t, am.store.Enable2FA(context.Background(), userID, "JBSWY3DPEHPK3PXP", hashed))
	return codes
}

// verifyAtOnce runs Verify2FACode with each code at the same time and counts
// those it takes.
func verifyAtOnce(am *authManager, userID string, codes ...string) int32 {
	var taken atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, code := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if ok, _ := am.Verify2FACode(context.Background(), userID, code); ok {
				taken.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	return taken.Load()
}

// A backup code lets one sign-in in, however many send it at the same time.
func TestABackupCodeLetsOneSignInIn(t *testing.T) {
	am, user, cleanup := setupSTSTest(t)
	defer cleanup()
	code := withBackupCodes(t, am, user.ID, 1)[0]

	assert.Equal(t, int32(1), verifyAtOnce(am, user.ID, code, code, code, code, code, code))
	assert.Zero(t, verifyAtOnce(am, user.ID, code))
}

// Two backup codes used at the same time are both spent.
func TestBackupCodesUsedTogetherAreBothSpent(t *testing.T) {
	am, user, cleanup := setupSTSTest(t)
	defer cleanup()
	codes := withBackupCodes(t, am, user.ID, 2)

	assert.Equal(t, int32(2), verifyAtOnce(am, user.ID, codes...))
	assert.Zero(t, verifyAtOnce(am, user.ID, codes[0]), "the first is spent")
	assert.Zero(t, verifyAtOnce(am, user.ID, codes[1]), "the second is spent")
}

// A backup code used before is a wrong code: refused, not an error.
func TestASpentBackupCodeIsAWrongCode(t *testing.T) {
	am, user, cleanup := setupSTSTest(t)
	defer cleanup()
	code := withBackupCodes(t, am, user.ID, 1)[0]

	ok, err := am.Verify2FACode(context.Background(), user.ID, code)
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = am.Verify2FACode(context.Background(), user.ID, code)
	assert.NoError(t, err)
	assert.False(t, ok)
}
