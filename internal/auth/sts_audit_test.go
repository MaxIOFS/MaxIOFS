package auth

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The audit of a temporary credential says whether it carries a session
// policy, whether it acts as a role or not.
func TestTheAuditSaysWhetherASessionHasAPolicy(t *testing.T) {
	am, user, cleanup := setupSTSTest(t)
	defer cleanup()
	ctx := context.Background()
	store, err := audit.NewSQLiteStore(filepath.Join(t.TempDir(), "audit.db"), logrus.StandardLogger())
	require.NoError(t, err)
	audits := audit.NewManager(store, logrus.StandardLogger())
	defer audits.Close()
	am.SetAuditManager(audits)
	_, err = am.CreateIAMRole(ctx, "r", "/", "", trustAnyone, 0, "")
	require.NoError(t, err)
	policy := allowDocument([]string{"s3:GetObject"})

	issued := map[string]bool{}
	for _, withPolicy := range []bool{false, true} {
		p := ""
		if withPolicy {
			p = policy
		}
		s, err := am.IssueSTSSession(ctx, user.ID, 0, p)
		require.NoError(t, err)
		issued[s.TempAccessKeyID] = withPolicy
		s, err = am.AssumeIAMRole(ctx, user, IAMRoleARN("r"), "s", 0, p)
		require.NoError(t, err)
		issued[s.TempAccessKeyID] = withPolicy
	}

	audits.Flush()
	logs, _, err := audits.GetLogs(ctx, &audit.AuditLogFilters{EventType: audit.EventTypeSTSSessionIssued, Page: 1, PageSize: 10})
	require.NoError(t, err)
	require.Len(t, logs, len(issued))
	for _, l := range logs {
		assert.Equal(t, issued[l.ResourceID], l.Details["has_session_policy"], l.ResourceID)
	}
}
