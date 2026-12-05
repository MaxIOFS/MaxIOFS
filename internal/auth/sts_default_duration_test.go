package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stsMaxSetting is a server whose STS maximum is set, and nothing else.
type stsMaxSetting int

func (s stsMaxSetting) GetInt(key string) (int, error) {
	if key == stsMaxDurationSettingKey {
		return int(s), nil
	}
	return 0, errors.New("not set")
}

func (stsMaxSetting) GetBool(string) (bool, error) { return false, errors.New("not set") }

func lifetime(t *testing.T, s *STSSession, err error) int64 {
	t.Helper()
	require.NoError(t, err)
	return s.ExpiresAt - s.CreatedAt
}

// A credential asked for without a duration lasts an hour, or the most the
// server or the role allows when that is less. One asked for longer than that
// is refused.
func TestASessionWithoutADurationLastsWhatIsAllowed(t *testing.T) {
	am, user, cleanup := setupSTSTest(t)
	defer cleanup()
	ctx := context.Background()
	_, err := am.CreateIAMRole(ctx, "short", "/", "", trustAnyone, 900, "")
	require.NoError(t, err)

	s, err := am.IssueSTSSession(ctx, user.ID, 0, "")
	assert.Equal(t, int64(3600), lifetime(t, s, err))
	s, err = am.AssumeIAMRole(ctx, user, IAMRoleARN("short"), "s", 0, "")
	assert.Equal(t, int64(900), lifetime(t, s, err), "the role allows less")

	am.SetSettingsManager(stsMaxSetting(1800))
	s, err = am.IssueSTSSession(ctx, user.ID, 0, "")
	assert.Equal(t, int64(1800), lifetime(t, s, err), "the server allows less")

	_, err = am.IssueSTSSession(ctx, user.ID, 1801, "")
	assert.ErrorIs(t, err, ErrSTSInvalidDuration)
	_, err = am.AssumeIAMRole(ctx, user, IAMRoleARN("short"), "s", 901, "")
	assert.ErrorIs(t, err, ErrSTSInvalidDuration)
	_, err = am.IssueSTSSession(ctx, user.ID, 899, "")
	assert.ErrorIs(t, err, ErrSTSInvalidDuration)
}

// A role stored without a maximum, as an earlier release could, lasts an hour.
func TestARoleWithoutAMaximumLastsAnHour(t *testing.T) {
	am, user, cleanup := setupSTSTest(t)
	defer cleanup()
	require.NoError(t, am.store.CreateIAMRole(&IAMRole{Name: "legacy", ARN: IAMRoleARN("legacy"), Path: "/", AssumeRolePolicy: trustAnyone}))

	s, err := am.AssumeIAMRole(context.Background(), user, IAMRoleARN("legacy"), "s", 0, "")
	assert.Equal(t, int64(3600), lifetime(t, s, err))
}
