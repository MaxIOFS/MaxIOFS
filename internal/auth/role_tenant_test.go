package auth

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A tenant's role is assumed by its own users and by no other tenant's; a
// role of the deployment, by anyone its trust policy names.
func TestARoleIsAssumedInItsTenant(t *testing.T) {
	am, user, cleanup := setupSTSTest(t)
	defer cleanup()
	ctx := context.Background()
	for _, tenant := range []string{"", "t1"} {
		_, err := am.CreateIAMRole(ctx, "role-"+tenant, "/", "", trustAnyone, 0, tenant)
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		caller, role string
		allowed      bool
	}{
		{"t1", "t1", true},
		{"t2", "t1", false},
		{"", "t1", false},
		{"t1", "", true},
		{"", "", true},
	} {
		caller := *user
		caller.TenantID = tc.caller
		_, err := am.AssumeIAMRole(ctx, &caller, IAMRoleARN("role-"+tc.role), "s", 0, "")
		if tc.allowed {
			assert.NoError(t, err, "%+v", tc)
		} else {
			assert.ErrorIs(t, err, ErrIAMTrustDenied, "%+v", tc)
		}
	}
}
