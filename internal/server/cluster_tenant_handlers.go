package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/sirupsen/logrus"
)

// handleReceiveTenantSync stores a tenant another node sends.
// This endpoint is authenticated with HMAC signatures
func (s *Server) handleReceiveTenantSync(w http.ResponseWriter, r *http.Request) {
	receiveRow(s, w, r, tenantSyncs)
}

var tenantSyncs = syncedRow[cluster.TenantData]{
	entityType: cluster.EntityTypeTenant, noun: "tenant", field: "tenant_id",
	id:        func(t *cluster.TenantData) string { return t.ID },
	changedAt: func(t *cluster.TenantData) int64 { return t.UpdatedAt },
	fields:    func(t *cluster.TenantData) logrus.Fields { return logrus.Fields{"tenant_name": t.Name} },
	store:     (*Server).upsertTenant,
}

// upsertTenant stores a tenant another node sends: new here, or changed later
// than this node's copy, on the sender's times. Usage is what this node
// stores, never another's. A tenant named as one here under another ID is
// refused: taking its ID would leave the buckets of one without a tenant.
func (s *Server) upsertTenant(ctx context.Context, tenant *cluster.TenantData) error {
	metadataJSON, err := json.Marshal(tenant.Metadata)
	if err != nil {
		return fmt.Errorf("failed to marshal metadata: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO tenants (
			id, name, display_name, description, status,
			max_access_keys, max_storage_bytes, max_bandwidth_bytes_per_sec, current_storage_bytes,
			max_buckets, current_buckets, metadata, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, 0, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			display_name = excluded.display_name,
			description = excluded.description,
			status = excluded.status,
			max_access_keys = excluded.max_access_keys,
			max_storage_bytes = excluded.max_storage_bytes,
			max_bandwidth_bytes_per_sec = excluded.max_bandwidth_bytes_per_sec,
			max_buckets = excluded.max_buckets,
			metadata = excluded.metadata,
			updated_at = excluded.updated_at
		WHERE excluded.updated_at > tenants.updated_at
	`,
		tenant.ID, tenant.Name, tenant.DisplayName, tenant.Description, tenant.Status,
		tenant.MaxAccessKeys, tenant.MaxStorageBytes, tenant.MaxBandwidthBytesPerSec,
		tenant.MaxBuckets, string(metadataJSON), tenant.CreatedAt, tenant.UpdatedAt,
	)
	switch {
	case err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: tenants.name"):
		return fmt.Errorf("a tenant named %q exists here under another ID than %s: %w", tenant.Name, tenant.ID, err)
	case err != nil:
		return fmt.Errorf("failed to store tenant: %w", err)
	}
	return nil
}

// handleReceiveUserSync stores a user another node sends.
// This endpoint is authenticated with HMAC signatures
func (s *Server) handleReceiveUserSync(w http.ResponseWriter, r *http.Request) {
	receiveRow(s, w, r, userSyncs)
}

var userSyncs = syncedRow[cluster.UserData]{
	entityType: cluster.EntityTypeUser, noun: "user", field: "user_id",
	id:        func(u *cluster.UserData) string { return u.ID },
	changedAt: func(u *cluster.UserData) int64 { return u.UpdatedAt },
	fields:    func(u *cluster.UserData) logrus.Fields { return logrus.Fields{"username": u.Username} },
	store:     (*Server).upsertUser,
}

// upsertUser takes a user another node sent when it changed after this node's
// copy, in a later second.
func (s *Server) upsertUser(ctx context.Context, user *cluster.UserData) error {
	var localUpdatedAt int64
	err := s.db.QueryRowContext(ctx, `SELECT updated_at FROM users WHERE id = ?`, user.ID).Scan(&localUpdatedAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return s.insertSyncedUser(ctx, user)
	case err != nil:
		return fmt.Errorf("failed to read local user updated_at: %w", err)
	case user.UpdatedAt <= localUpdatedAt:
		logrus.WithField("user_id", user.ID).Debug("Skipping user update: local record is newer or equal (LWW)")
		return nil
	}
	return s.updateSyncedUser(ctx, user)
}

// updateSyncedUser writes user over this node's copy, with the other node's
// updated_at so all nodes agree on it. A lock set by failed sign-ins here
// stays unless user was unlocked after them.
func (s *Server) updateSyncedUser(ctx context.Context, user *cluster.UserData) error {
	tenantID := sql.NullString{String: user.TenantID, Valid: user.TenantID != ""}
	_, err := s.db.ExecContext(ctx, `
		UPDATE users SET
			username = ?,
			password_hash = ?,
			display_name = ?,
			email = ?,
			status = ?,
			tenant_id = ?,
			roles = ?,
			policies = ?,
			metadata = ?,
			failed_login_attempts = CASE WHEN ? > COALESCE(unlocked_at, 0) AND ? >= COALESCE(last_failed_login, 0) THEN 0 ELSE failed_login_attempts END,
			locked_until = CASE WHEN ? > COALESCE(unlocked_at, 0) AND ? >= COALESCE(last_failed_login, 0) THEN 0 ELSE locked_until END,
			unlocked_at = MAX(COALESCE(unlocked_at, 0), ?),
			theme_preference = ?,
			language_preference = ?,
			auth_provider = ?,
			external_id = ?,
			two_factor_enabled = ?,
			two_factor_secret = ?,
			two_factor_setup_at = ?,
			backup_codes = ?,
			backup_codes_used = ?,
			updated_at = ?
		WHERE id = ?
	`,
		user.Username,
		user.PasswordHash,
		user.DisplayName,
		user.Email,
		user.Status,
		tenantID,
		user.Roles,
		user.Policies,
		user.Metadata,
		// Each node keeps the lock its failed sign-ins set: only an unlock
		// later than them clears it, not whatever else changed in the user.
		user.UnlockedAt, user.UnlockedAt,
		user.UnlockedAt, user.UnlockedAt,
		user.UnlockedAt,
		user.ThemePreference,
		user.LanguagePreference,
		user.AuthProvider,
		user.ExternalID,
		user.TwoFactorEnabled,
		nullableString(user.TwoFactorSecret),
		sql.NullInt64{Int64: user.TwoFactorSetupAt, Valid: user.TwoFactorSetupAt != 0},
		nullableString(user.BackupCodes),
		nullableString(user.BackupCodesUsed),
		user.UpdatedAt,
		user.ID,
	)
	if err != nil {
		return fmt.Errorf("failed to update user: %w", err)
	}
	logrus.WithField("user_id", user.ID).Debug("Updated existing user")
	return nil
}

// insertSyncedUser adds user, with the other node's created_at and
// updated_at. A user made here meanwhile is updated instead; one of the same
// name under another ID is the same user, and takes its ID.
func (s *Server) insertSyncedUser(ctx context.Context, user *cluster.UserData) error {
	tenantID := sql.NullString{String: user.TenantID, Valid: user.TenantID != ""}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO users (
			id, username, password_hash, display_name, email, status, tenant_id,
			roles, policies, metadata, failed_login_attempts, locked_until,
			last_failed_login, theme_preference, language_preference,
			auth_provider, external_id, two_factor_enabled, two_factor_secret, two_factor_setup_at,
			backup_codes, backup_codes_used, created_at, updated_at, unlocked_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		user.ID,
		user.Username,
		user.PasswordHash,
		user.DisplayName,
		user.Email,
		user.Status,
		tenantID,
		user.Roles,
		user.Policies,
		user.Metadata,
		user.FailedLoginAttempts,
		user.LockedUntil,
		user.LastFailedLogin,
		user.ThemePreference,
		user.LanguagePreference,
		user.AuthProvider,
		user.ExternalID,
		user.TwoFactorEnabled,
		nullableString(user.TwoFactorSecret),
		sql.NullInt64{Int64: user.TwoFactorSetupAt, Valid: user.TwoFactorSetupAt != 0},
		nullableString(user.BackupCodes),
		nullableString(user.BackupCodesUsed),
		user.CreatedAt,
		user.UpdatedAt,
		user.UnlockedAt,
	)
	switch {
	case err == nil:
		logrus.WithField("user_id", user.ID).Debug("Inserted new user")
		return nil
	case strings.Contains(err.Error(), "UNIQUE constraint failed: users.id"):
		logrus.WithField("user_id", user.ID).Debug("User created concurrently, updating instead")
		return s.upsertUser(ctx, user)
	case strings.Contains(err.Error(), "UNIQUE constraint failed: users.username"):
		rekeyed, rekeyErr := s.takeLocalUserNamed(ctx, user)
		if rekeyErr != nil {
			return rekeyErr
		}
		if rekeyed {
			return s.upsertUser(ctx, user)
		}
	}
	return fmt.Errorf("failed to insert user: %w", err)
}

// takeLocalUserNamed gives the local user named as user the ID of user, and
// reports whether there is one: it has that ID already when two nodes sent a
// new user at once.
func (s *Server) takeLocalUserNamed(ctx context.Context, user *cluster.UserData) (bool, error) {
	var localID string
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM users WHERE username = ?`, user.Username).Scan(&localID); err != nil || localID == user.ID {
		return err == nil, nil
	}
	logrus.WithFields(logrus.Fields{
		"incoming_id": user.ID,
		"existing_id": localID,
		"username":    user.Username,
	}).Warn("Username conflict during user sync: re-keying local user to canonical ID from primary node")
	if err := s.rekeyUser(ctx, localID, user.ID); err != nil {
		return false, fmt.Errorf("failed to re-key conflicting user %s: %w", localID, err)
	}
	return true, nil
}

// userIDReferences move what names a user by its ID to another ID: the
// statements take the new ID, then the old one.
var userIDReferences = []string{
	`UPDATE users SET id = ? WHERE id = ?`,
	`UPDATE access_keys SET user_id = ? WHERE user_id = ?`,
	`UPDATE bucket_permissions SET user_id = ? WHERE user_id = ?`,
	`UPDATE group_members SET user_id = ? WHERE user_id = ?`,
	`UPDATE user_capability_overrides SET user_id = ? WHERE user_id = ?`,
	`UPDATE sts_sessions SET user_id = ? WHERE user_id = ?`,
	`UPDATE console_sessions SET user_id = ? WHERE user_id = ?`,
	`UPDATE OR IGNORE iam_inline_policies SET target_id = ? WHERE target_type = 'user' AND target_id = ?`,
	`UPDATE OR IGNORE iam_policy_attachments SET target_id = ? WHERE target_type = 'user' AND target_id = ?`,
}

// rekeyUser gives the user from the ID to, with all that names it, in one
// transaction: the foreign keys are checked when it commits.
func (s *Server) rekeyUser(ctx context.Context, from, to string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys = ON`); err != nil {
		return err
	}
	for _, query := range userIDReferences {
		if _, err := tx.ExecContext(ctx, query, to, from); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// handleReceiveTenantDeleteSync handles incoming tenant deletion from cluster sync
// POST /api/internal/cluster/tenant-delete-sync
func (s *Server) handleReceiveTenantDeleteSync(w http.ResponseWriter, r *http.Request) {
	s.receiveDeletion(w, r, tenantDeletions)
}

// handleReceiveUserDeleteSync handles incoming user deletion from cluster sync
// POST /api/internal/cluster/user-delete-sync
func (s *Server) handleReceiveUserDeleteSync(w http.ResponseWriter, r *http.Request) {
	s.receiveDeletion(w, r, userDeletions)
}
