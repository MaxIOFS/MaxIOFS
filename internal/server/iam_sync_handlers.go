package server

// Receiving end of IAM cluster synchronization, plus the tombstone helper the
// IAM handler uses when it deletes something.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/sirupsen/logrus"
)

// handleReceiveIAMSync applies a batch of IAM entities pushed by a peer.
func (s *Server) handleReceiveIAMSync(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	sourceNodeID, ok := ctx.Value("cluster_node_id").(string)
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var payload cluster.IAMSyncPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	// What cannot be checked stops the batch: the peer sends it again.
	applied := 0
	for _, apply := range []func() (int, error){
		func() (int, error) { return s.applyIAMPolicies(ctx, payload.Policies) },
		func() (int, error) { return s.applyIAMRoles(ctx, payload.Roles) },
		func() (int, error) { return s.applyIAMAttachments(ctx, payload.Attachments) },
		func() (int, error) { return s.applyIAMInlinePolicies(ctx, payload.Inline) },
	} {
		n, err := apply()
		applied += n
		if err != nil {
			logrus.WithError(err).Warn("IAM sync batch not stored whole: a change could not be checked")
			http.Error(w, "Failed to check a synced change", http.StatusInternalServerError)
			return
		}
	}

	removed := s.applyIAMDeletions(ctx, &payload, sourceNodeID)

	logrus.WithFields(logrus.Fields{
		"source_node_id": sourceNodeID,
		"applied":        applied,
		"removed":        removed,
	}).Debug("Applied IAM sync batch")

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"applied": applied, "removed": removed})
}

func (s *Server) applyIAMPolicies(ctx context.Context, policies []*cluster.IAMPolicyData) (int, error) {
	applied := 0
	for _, p := range policies {
		// A policy always has its default version: a copy without it is one a
		// write cut short left on the peer.
		if !slices.ContainsFunc(p.Versions, func(v *cluster.IAMPolicyVersionRow) bool { return v.VersionID == p.DefaultVersionID }) {
			logrus.WithField("policy", p.Name).Warn("A peer sent an IAM policy without its default version; this node keeps its own")
			continue
		}
		superseded, err := cluster.DeletionSupersedes(ctx, s.db, cluster.EntityTypeIAMPolicy, p.Name, p.UpdatedAt)
		if err != nil {
			return applied, err
		}
		if superseded {
			continue
		}
		newer, err := s.iamIncomingIsNewer(ctx, `SELECT updated_at FROM iam_policies WHERE name = ?`, p.Name, p.UpdatedAt)
		if err != nil {
			return applied, err
		}
		if !newer {
			continue
		}
		if err := s.storeIAMPolicy(ctx, p); err != nil {
			logrus.WithError(err).WithField("policy", p.Name).Error("Failed to store synchronized IAM policy")
			continue
		}
		applied++
	}
	return applied, nil
}

// storeIAMPolicy replaces a policy and its versions with p, all or nothing.
func (s *Server) storeIAMPolicy(ctx context.Context, p *cluster.IAMPolicyData) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit

	if _, err := tx.ExecContext(ctx, `
		INSERT OR REPLACE INTO iam_policies
		(name, arn, path, description, default_version_id, is_builtin, tenant_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, p.Name, p.ARN, p.Path, nullableString(p.Description), p.DefaultVersionID,
		boolToInt(p.IsBuiltin), nullableString(p.TenantID), p.CreatedAt, p.UpdatedAt); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM iam_policy_versions WHERE policy_name = ?`, p.Name); err != nil {
		return err
	}
	for _, v := range p.Versions {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO iam_policy_versions (policy_name, version_id, document, created_at)
			VALUES (?, ?, ?, ?)
		`, p.Name, v.VersionID, v.Document, v.CreatedAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Server) applyIAMRoles(ctx context.Context, roles []*cluster.IAMRoleData) (int, error) {
	applied := 0
	for _, role := range roles {
		superseded, err := cluster.DeletionSupersedes(ctx, s.db, cluster.EntityTypeIAMRole, role.Name, role.UpdatedAt)
		if err != nil {
			return applied, err
		}
		if superseded {
			continue
		}
		newer, err := s.iamIncomingIsNewer(ctx, `SELECT updated_at FROM iam_roles WHERE name = ?`, role.Name, role.UpdatedAt)
		if err != nil {
			return applied, err
		}
		if !newer {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `
			INSERT OR REPLACE INTO iam_roles
			(name, arn, path, description, assume_role_policy, max_session_duration, tenant_id, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, role.Name, role.ARN, role.Path, nullableString(role.Description), role.AssumeRolePolicy,
			role.MaxSessionDuration, nullableString(role.TenantID), role.CreatedAt, role.UpdatedAt); err != nil {
			logrus.WithError(err).WithField("role", role.Name).Error("Failed to store synchronized IAM role")
			continue
		}
		applied++
	}
	return applied, nil
}

func (s *Server) applyIAMAttachments(ctx context.Context, attachments []*cluster.IAMAttachmentData) (int, error) {
	applied := 0
	for _, a := range attachments {
		id := cluster.IAMAttachmentID(a.PolicyName, a.TargetType, a.TargetID)
		superseded, err := cluster.DeletionSupersedes(ctx, s.db, cluster.EntityTypeIAMAttachment, id, a.AttachedAt)
		if err != nil {
			return applied, err
		}
		if superseded {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `
			INSERT INTO iam_policy_attachments (policy_name, target_type, target_id, attached_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(policy_name, target_type, target_id) DO NOTHING
		`, a.PolicyName, a.TargetType, a.TargetID, a.AttachedAt); err != nil {
			logrus.WithError(err).Warn("Failed to store synchronized IAM attachment")
			continue
		}
		applied++
	}
	return applied, nil
}

func (s *Server) applyIAMInlinePolicies(ctx context.Context, inline []*cluster.IAMInlinePolicyData) (int, error) {
	applied := 0
	for _, p := range inline {
		id := cluster.IAMInlinePolicyID(p.TargetType, p.TargetID, p.Name)
		superseded, err := cluster.DeletionSupersedes(ctx, s.db, cluster.EntityTypeIAMInlinePolicy, id, p.UpdatedAt)
		if err != nil {
			return applied, err
		}
		if superseded {
			continue
		}

		var localUpdated int64
		err = s.db.QueryRowContext(ctx, `
			SELECT updated_at FROM iam_inline_policies
			WHERE target_type = ? AND target_id = ? AND name = ?
		`, p.TargetType, p.TargetID, p.Name).Scan(&localUpdated)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return applied, fmt.Errorf("read the local copy of inline policy %s: %w", p.Name, err)
		case localUpdated > p.UpdatedAt:
			continue
		}

		if _, err := s.db.ExecContext(ctx, `
			INSERT OR REPLACE INTO iam_inline_policies
			(target_type, target_id, name, document, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)
		`, p.TargetType, p.TargetID, p.Name, p.Document, p.CreatedAt, p.UpdatedAt); err != nil {
			logrus.WithError(err).Warn("Failed to store synchronized IAM inline policy")
			continue
		}
		applied++
	}
	return applied, nil
}

// applyIAMDeletions records the deletions a peer sends and removes each
// entity this node holds that did not change after its deletion. An earlier
// release sends no time: the deletion log carries it.
func (s *Server) applyIAMDeletions(ctx context.Context, payload *cluster.IAMSyncPayload, sourceNodeID string) int {
	removed := 0
	for entityType, ids := range payload.Deletions {
		for _, id := range ids {
			deletedAt := payload.DeletedAt[entityType][id]
			if deletedAt <= 0 {
				deletedAt = cluster.DeletionTime(ctx, s.db, entityType, id)
			}
			gone, err := s.applyReceivedDeletion(ctx, entityType, id, deletedAt, sourceNodeID)
			if err != nil {
				logrus.WithError(err).WithField("entity_type", entityType).Warn("Failed to apply IAM deletion")
			}
			if gone {
				removed++
			}
		}
	}
	return removed
}

// deleteIAMEntityLocally removes whichever entity a tombstone names.
func (s *Server) deleteIAMEntityLocally(ctx context.Context, entityType, id string) bool {
	var err error
	switch entityType {
	case cluster.EntityTypeIAMPolicy:
		_, err = s.db.ExecContext(ctx, `DELETE FROM iam_policy_versions WHERE policy_name = ?`, id)
		if err == nil {
			_, err = s.db.ExecContext(ctx, `DELETE FROM iam_policies WHERE name = ?`, id)
		}
	case cluster.EntityTypeIAMRole:
		_, err = s.db.ExecContext(ctx, `DELETE FROM iam_roles WHERE name = ?`, id)
	case cluster.EntityTypeIAMAttachment:
		policyName, targetType, targetID, ok := cluster.SplitIAMID(id)
		if !ok {
			return false
		}
		_, err = s.db.ExecContext(ctx, `
			DELETE FROM iam_policy_attachments
			WHERE policy_name = ? AND target_type = ? AND target_id = ?
		`, policyName, targetType, targetID)
	case cluster.EntityTypeIAMInlinePolicy:
		targetType, targetID, name, ok := cluster.SplitIAMID(id)
		if !ok {
			return false
		}
		_, err = s.db.ExecContext(ctx, `
			DELETE FROM iam_inline_policies
			WHERE target_type = ? AND target_id = ? AND name = ?
		`, targetType, targetID, name)
	default:
		return false
	}

	if err != nil {
		logrus.WithError(err).WithField("entity_type", entityType).Warn("Failed to apply IAM deletion")
		return false
	}
	return true
}

// iamIncomingIsNewer reports whether a synchronized row should overwrite the
func (s *Server) iamIncomingIsNewer(ctx context.Context, query, key string, incomingUpdatedAt int64) (bool, error) {
	var localUpdated int64
	err := s.db.QueryRowContext(ctx, query, key).Scan(&localUpdated)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("read the local copy of %s: %w", key, err)
	}
	return incomingUpdatedAt >= localUpdated, nil
}

// --- tombstone recording, used by the IAM handler ---

// iamDeletion is an IAM entity a request is about to delete, with the time of
// its last change, read while it is still there.
type iamDeletion struct {
	entityType, id string
	lastChange     int64
}

// changedAt returns when this node's copy of an entity last changed (unix
// seconds), read before a deletion dates itself after it; 0 when unknown.
func (s *Server) changedAt(ctx context.Context, entityType, id string) int64 {
	if s.db == nil {
		return 0
	}
	at, _ := cluster.EntityUpdatedAt(ctx, s.db, entityType, id)
	return at
}

// iamAboutToDelete reads when each named IAM entity last changed, before the
// request deletes it.
func (s *Server) iamAboutToDelete(ctx context.Context, entityType string, ids ...string) []iamDeletion {
	out := make([]iamDeletion, 0, len(ids))
	for _, id := range ids {
		out = append(out, iamDeletion{entityType: entityType, id: id, lastChange: s.changedAt(ctx, entityType, id)})
	}
	return out
}

// recordIAMDeletions writes, once the entities are gone, the tombstones that
// stop a peer that still has them from bringing them back, each dated after
// the entity's last change, and pushes them out.
func (s *Server) recordIAMDeletions(ctx context.Context, deletions ...[]iamDeletion) {
	nodeID := ""
	if s.clusterManager != nil {
		if id, err := s.clusterManager.GetLocalNodeID(ctx); err == nil {
			nodeID = id
		}
	}
	for _, list := range deletions {
		for _, d := range list {
			if s.db == nil {
				break
			}
			if err := cluster.RecordDeletion(ctx, s.db, d.entityType, d.id, nodeID, cluster.DeletedAfter(d.lastChange)); err != nil {
				logrus.WithError(err).WithFields(logrus.Fields{
					"entity_type": d.entityType,
					"entity_id":   d.id,
				}).Warn("Failed to record IAM deletion tombstone")
			}
		}
	}
	s.triggerIAMSync(ctx)
}

// afterIAMWrite runs the side effects every IAM mutation shares: mark the local
func (s *Server) afterIAMWrite(ctx context.Context) {
	s.triggerIAMSync(ctx)
}

// triggerIAMSync pushes local IAM state to peers right away, so an identity or
// policy created here works on every node without waiting for the interval.
func (s *Server) triggerIAMSync(ctx context.Context) {
	if s.iamSyncMgr != nil {
		s.iamSyncMgr.TriggerSync(ctx)
	}
}

// sqlQueryer is a database or a transaction.
type sqlQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// iamHeldByTarget reads, from q, the inline policies and attachments an
// identity about to be deleted holds, with the time each last changed. What
// cannot be read whole is an error: the deletion would leave it on the other
// nodes.
func iamHeldByTarget(ctx context.Context, q sqlQueryer, targetType, targetID string) ([]iamDeletion, error) {
	var out []iamDeletion
	for _, part := range []struct {
		entityType, query string
		id                func(name string) string
	}{
		{cluster.EntityTypeIAMInlinePolicy,
			`SELECT name, updated_at FROM iam_inline_policies WHERE target_type = ? AND target_id = ?`,
			func(name string) string { return cluster.IAMInlinePolicyID(targetType, targetID, name) }},
		{cluster.EntityTypeIAMAttachment,
			`SELECT policy_name, attached_at FROM iam_policy_attachments WHERE target_type = ? AND target_id = ?`,
			func(name string) string { return cluster.IAMAttachmentID(name, targetType, targetID) }},
	} {
		held, err := queryHeld(ctx, q, part.query, targetType, targetID, func(name string, at int64) iamDeletion {
			return iamDeletion{entityType: part.entityType, id: part.id(name), lastChange: at}
		})
		if err != nil {
			return nil, err
		}
		out = append(out, held...)
	}
	return out, nil
}

// queryHeld reads the name and change time of each row of a query.
func queryHeld(ctx context.Context, q sqlQueryer, query, targetType, targetID string, held func(name string, at int64) iamDeletion) ([]iamDeletion, error) {
	rows, err := q.QueryContext(ctx, query, targetType, targetID)
	if err != nil {
		return nil, fmt.Errorf("read what %s %s holds: %w", targetType, targetID, err)
	}
	defer rows.Close()
	var out []iamDeletion
	for rows.Next() {
		var name string
		var at int64
		if err := rows.Scan(&name, &at); err != nil {
			return nil, fmt.Errorf("read what %s %s holds: %w", targetType, targetID, err)
		}
		out = append(out, held(name, at))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read what %s %s holds: %w", targetType, targetID, err)
	}
	return out, nil
}

// iamHeldByTargets is iamHeldByTarget on the server's database.
func (s *Server) iamHeldByTargets(ctx context.Context, targetType, targetID string) ([]iamDeletion, error) {
	if s.db == nil {
		return nil, nil
	}
	return iamHeldByTarget(ctx, s.db, targetType, targetID)
}

// iamHeldByTenantUsers reads what the users of a tenant about to be deleted
// hold.
func (s *Server) iamHeldByTenantUsers(ctx context.Context, tenantID string) ([]iamDeletion, error) {
	if s.db == nil {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM users WHERE tenant_id = ?`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("read the users of tenant %s: %w", tenantID, err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read the users of tenant %s: %w", tenantID, err)
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("read the users of tenant %s: %w", tenantID, err)
	}
	var out []iamDeletion
	for _, id := range ids {
		held, err := iamHeldByTarget(ctx, s.db, auth.IAMTargetUser, id)
		if err != nil {
			return nil, err
		}
		out = append(out, held...)
	}
	return out, nil
}

// iamHeldBy reads the inline policies and attachments an identity about to be
// deleted holds, with the time each last changed.
func (s *Server) iamHeldBy(ctx context.Context, im auth.IAMManager, targetType, targetID string) (inline, attached []iamDeletion) {
	if targetID == "" {
		return nil, nil
	}
	if policies, err := im.ListIAMInlinePolicies(ctx, targetType, targetID); err == nil {
		for _, p := range policies {
			inline = append(inline, s.iamAboutToDelete(ctx, cluster.EntityTypeIAMInlinePolicy,
				cluster.IAMInlinePolicyID(targetType, targetID, p.Name))...)
		}
	}
	if policies, err := im.ListAttachedIAMPolicies(ctx, targetType, targetID); err == nil {
		for _, p := range policies {
			attached = append(attached, s.iamAboutToDelete(ctx, cluster.EntityTypeIAMAttachment,
				cluster.IAMAttachmentID(p.Name, targetType, targetID))...)
		}
	}
	return inline, attached
}

func nullableString(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
