package replication

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A destination key of any length reads back as it was stored: what the
// encryption secret decrypts is what was stored. Another secret decrypts
// nothing.
func TestAShortDestinationKeyReadsBack(t *testing.T) {
	manager, _ := setupTestManager(t)
	manager.config.CredentialEncryptionKey = func() string { return "the encryption secret" }
	ctx := context.Background()
	rule := &ReplicationRule{TenantID: "t", SourceBucket: "b", DestinationBucket: "d", DestinationAccessKey: "a",
		DestinationSecretKey: "s", Enabled: true, Mode: ModeRealTime}
	require.NoError(t, manager.CreateRule(ctx, rule))

	got, err := manager.GetRule(ctx, rule.ID)
	require.NoError(t, err)
	assert.Equal(t, "s", got.DestinationSecretKey)
	rules, err := manager.ListRules(ctx, "t")
	require.NoError(t, err)
	require.Len(t, rules, 1)
	assert.Equal(t, "s", rules[0].DestinationSecretKey)

	manager.config.CredentialEncryptionKey = func() string { return "another secret" }
	_, err = manager.GetRule(ctx, rule.ID)
	assert.ErrorIs(t, err, ErrDecryptionFailed)
}
