package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/sirupsen/logrus"
)

// groupSyncPayload mirrors cluster.GroupData for incoming requests.
type groupSyncPayload struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	DisplayName string   `json:"display_name"`
	Description string   `json:"description"`
	TenantID    string   `json:"tenant_id"`
	CreatedAt   int64    `json:"created_at"`
	UpdatedAt   int64    `json:"updated_at"`
	MemberIDs   []string `json:"member_ids"`
}

// handleReceiveGroupSync applies an incoming group + membership upsert from another node.
// POST /api/internal/cluster/group-sync
func (s *Server) handleReceiveGroupSync(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	sourceNodeID, ok := ctx.Value("cluster_node_id").(string)
	if !ok {
		logrus.Warn("Cluster node ID not found in context")
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var data groupSyncPayload
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		logrus.WithError(err).Error("Failed to decode group sync data")
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if data.ID == "" || data.Name == "" {
		http.Error(w, "Missing group id or name", http.StatusBadRequest)
		return
	}

	logrus.WithFields(logrus.Fields{
		"group_id":       data.ID,
		"group_name":     data.Name,
		"member_count":   len(data.MemberIDs),
		"source_node_id": sourceNodeID,
	}).Info("Receiving group synchronization")

	// Skip a copy older than a deletion this node recorded.
	superseded, checkErr := cluster.DeletionSupersedes(ctx, s.db, cluster.EntityTypeGroup, data.ID, data.UpdatedAt)
	if checkErr != nil {
		logrus.WithError(checkErr).Warn("Synced change not stored: its deletion could not be checked")
		http.Error(w, "Failed to check for a deletion", http.StatusInternalServerError)
		return
	}
	if superseded {
		logrus.WithField("group_id", data.ID).Debug("Skipping sync for deleted group (tombstone exists)")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "message": "Skipped (deleted)"})
		return
	}

	if err := s.upsertGroupAndMembers(ctx, &data); err != nil {
		logrus.WithError(err).WithField("group_id", data.ID).Error("Failed to upsert group")
		http.Error(w, fmt.Sprintf("Failed to sync group: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "Group synchronized successfully",
	})
}

// upsertGroupAndMembers takes a group another node sent, unless it is older
// than this node's copy: its row when it changed in a later second, and its
// members but those deleted here.
func (s *Server) upsertGroupAndMembers(ctx context.Context, g *groupSyncPayload) error {
	if err := s.membersArrived(ctx, g); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	older, err := upsertGroupRow(ctx, tx, g)
	if err != nil || older {
		return err
	}
	if err := replaceGroupMembers(ctx, tx, g); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	logrus.WithFields(logrus.Fields{
		"group_id": g.ID,
		"members":  len(g.MemberIDs),
	}).Debug("Group upsert applied")
	return nil
}

// membersArrived fails when g names a user this node lacks and has not deleted:
// kept without it, the group would go back so to the node that sent it.
func (s *Server) membersArrived(ctx context.Context, g *groupSyncPayload) error {
	for _, userID := range g.MemberIDs {
		var exists bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id = ?)`, userID).Scan(&exists); err != nil {
			return fmt.Errorf("check user %s: %w", userID, err)
		}
		if exists {
			continue
		}
		deleted, err := cluster.HasDeletion(ctx, s.db, cluster.EntityTypeUser, userID)
		if err != nil {
			return err
		}
		if !deleted {
			return fmt.Errorf("member %s has not arrived yet", userID)
		}
	}
	return nil
}

// upsertGroupRow writes the row of g when this node lacks it or g changed in
// a later second, and reports whether g is older than this node's copy.
func upsertGroupRow(ctx context.Context, tx *sql.Tx, g *groupSyncPayload) (older bool, err error) {
	tenantID := sql.NullString{String: g.TenantID, Valid: g.TenantID != ""}
	var localUpdatedAt int64
	err = tx.QueryRowContext(ctx, `SELECT updated_at FROM groups WHERE id = ?`, g.ID).Scan(&localUpdatedAt)
	switch {
	case err == sql.ErrNoRows:
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO groups (id, name, display_name, description, tenant_id, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`, g.ID, g.Name, g.DisplayName, g.Description, tenantID, g.CreatedAt, g.UpdatedAt); err != nil {
			return false, fmt.Errorf("insert group: %w", err)
		}
	case err != nil:
		return false, fmt.Errorf("read local updated_at: %w", err)
	case g.UpdatedAt < localUpdatedAt:
		// A copy sent before the latest change, by a coordinator that has
		// since stood down: nothing of it is taken.
		logrus.WithField("group_id", g.ID).Debug("Skipping group sync: local copy is newer")
		return true, nil
	case g.UpdatedAt > localUpdatedAt:
		if _, err := tx.ExecContext(ctx, `
			UPDATE groups SET name = ?, display_name = ?, description = ?, tenant_id = ?, updated_at = ?
			WHERE id = ?
		`, g.Name, g.DisplayName, g.Description, tenantID, g.UpdatedAt, g.ID); err != nil {
			return false, fmt.Errorf("update group: %w", err)
		}
	}
	return false, nil
}

// replaceGroupMembers makes the members of g the ones it names that this node
// has.
func replaceGroupMembers(ctx context.Context, tx *sql.Tx, g *groupSyncPayload) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM group_members WHERE group_id = ?`, g.ID); err != nil {
		return fmt.Errorf("clear members: %w", err)
	}
	now := time.Now().Unix()
	for _, userID := range g.MemberIDs {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id = ?)`, userID).Scan(&exists); err != nil {
			return fmt.Errorf("check user %s: %w", userID, err)
		}
		if !exists {
			logrus.WithFields(logrus.Fields{
				"group_id": g.ID,
				"user_id":  userID,
			}).Debug("Skipping group member: user deleted here")
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO group_members (group_id, user_id, added_at, added_by)
			VALUES (?, ?, ?, ?)
		`, g.ID, userID, now, ""); err != nil {
			return fmt.Errorf("insert member %s: %w", userID, err)
		}
	}
	return nil
}

// handleReceiveGroupDeleteSync applies an incoming group deletion tombstone.
// POST /api/internal/cluster/group-delete-sync
func (s *Server) handleReceiveGroupDeleteSync(w http.ResponseWriter, r *http.Request) {
	s.receiveDeletion(w, r, groupDeletions)
}
