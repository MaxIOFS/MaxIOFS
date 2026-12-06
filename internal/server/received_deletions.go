package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/sirupsen/logrus"
)

// applyReceivedDeletion takes a deletion another node made at deletedAt (unix
// seconds): the deletion is recorded with its time and this node's copy is
// removed, unless the copy changed at or after it. Every channel a deletion
// arrives by applies it here: the deletion log, the IAM and STS payloads and
// the delete calls of each kind of entity.
func (s *Server) applyReceivedDeletion(ctx context.Context, entityType, id string, deletedAt int64, source string) (removed bool, err error) {
	if id == "" || deletedAt <= 0 {
		return false, nil
	}
	if cluster.EntityIsNewerThanTombstone(ctx, s.db, entityType, id, deletedAt) {
		return false, nil
	}
	if err := cluster.RecordDeletion(ctx, s.db, entityType, id, source, deletedAt); err != nil {
		return false, err
	}
	return s.deleteEntityLocally(ctx, entityType, id, deletedAt, source)
}

// deleteEntityLocally removes this node's copy of an entity deleted on another
// node, with what goes with it: the database removes what references it, but
// a tenant's users, which it makes global. Objects are left to the catch-up
// and the anti-entropy, which compare them with their copies on the other
// nodes.
func (s *Server) deleteEntityLocally(ctx context.Context, entityType, id string, deletedAt int64, source string) (bool, error) {
	if query, ok := rowDeletions[entityType]; ok {
		return s.deleteRows(ctx, query, id)
	}
	if query, ok := iamKeyDeletions[entityType]; ok {
		return s.deleteByIAMKey(ctx, query, id)
	}
	if rows, ok := txDeletions[entityType]; ok {
		return s.inTx(ctx, func(tx *sql.Tx) (int64, error) { return rows.delete(ctx, tx, id) })
	}
	if deleteEntity, ok := serverDeletions[entityType]; ok {
		return deleteEntity(s, ctx, id, deletedAt, source)
	}
	return false, nil
}

// serverDeletions remove an entity the server holds beyond its rows.
var serverDeletions = map[string]func(s *Server, ctx context.Context, id string, deletedAt int64, source string) (bool, error){
	cluster.EntityTypeLoggingTarget: (*Server).deleteLoggingTarget,
	cluster.EntityTypeClusterNode:   (*Server).removeClusterNode,
}

// deleteLoggingTarget removes a logging target, and stops sending to it.
func (s *Server) deleteLoggingTarget(ctx context.Context, id string, _ int64, _ string) (bool, error) {
	removed, err := s.deleteRows(ctx, `DELETE FROM logging_targets WHERE id = ?`, id)
	if removed && s.loggingManager != nil {
		s.loggingManager.Reconfigure()
	}
	return removed, err
}

// removeClusterNode removes a node from the cluster, unless it is this one.
func (s *Server) removeClusterNode(ctx context.Context, id string, deletedAt int64, source string) (bool, error) {
	if localID, err := s.clusterManager.GetLocalNodeID(ctx); err == nil && localID == id {
		return false, nil
	}
	return true, s.clusterManager.RemoveNodeAt(ctx, id, deletedAt, source)
}

// rowDeletions remove an entity by its ID.
var rowDeletions = map[string]string{
	cluster.EntityTypeUser:             `DELETE FROM users WHERE id = ?`,
	cluster.EntityTypeAccessKey:        `DELETE FROM access_keys WHERE access_key_id = ?`,
	cluster.EntityTypeBucketPermission: `DELETE FROM bucket_permissions WHERE id = ?`,
	cluster.EntityTypeIDPProvider:      `DELETE FROM identity_providers WHERE id = ?`,
	cluster.EntityTypeGroupMapping:     `DELETE FROM idp_group_mappings WHERE id = ?`,
	cluster.EntityTypeSTSSession:       `DELETE FROM sts_sessions WHERE temp_access_key_id = ?`,
	cluster.EntityTypeIAMRole:          `DELETE FROM iam_roles WHERE name = ?`,
}

// iamKeyDeletions remove an IAM entity by the three parts of its ID, in their
// order.
var iamKeyDeletions = map[string]string{
	cluster.EntityTypeIAMAttachment:   `DELETE FROM iam_policy_attachments WHERE policy_name = ? AND target_type = ? AND target_id = ?`,
	cluster.EntityTypeIAMInlinePolicy: `DELETE FROM iam_inline_policies WHERE target_type = ? AND target_id = ? AND name = ?`,
}

// txDeletions remove an entity and what the database does not remove with it,
// in one transaction.
var txDeletions = map[string]entityRows{
	cluster.EntityTypeTenant:    tenantRows,
	cluster.EntityTypeGroup:     groupRows,
	cluster.EntityTypeIAMPolicy: iamPolicyRows,
}

// deleteByIAMKey runs query with the parts of id. An ID that names nothing
// removes nothing, and does not stop the deletions after it.
func (s *Server) deleteByIAMKey(ctx context.Context, query, id string) (bool, error) {
	first, second, third, ok := cluster.SplitIAMID(id)
	if !ok {
		return false, nil
	}
	n, err := execAffected(ctx, s.db, query, first, second, third)
	return n > 0, err
}

func (s *Server) deleteRows(ctx context.Context, query, id string) (bool, error) {
	n, err := execAffected(ctx, s.db, query, id)
	return n > 0, err
}

func (s *Server) inTx(ctx context.Context, fn func(tx *sql.Tx) (int64, error)) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck
	n, err := fn(tx)
	if err != nil {
		return false, err
	}
	return n > 0, tx.Commit()
}

func execAffected(ctx context.Context, q interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, query string, args ...any) (int64, error) {
	res, err := q.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// entityRows are the rows of an entity: those that refer to it, removed
// first, and its own, whose removal is the entity's.
type entityRows struct {
	dependents []string
	own        string
}

// tenantRows are a tenant with its users and their keys.
var tenantRows = entityRows{
	dependents: []string{
		`DELETE FROM access_keys WHERE user_id IN (SELECT id FROM users WHERE tenant_id = ?)`,
		`DELETE FROM users WHERE tenant_id = ?`,
	},
	own: `DELETE FROM tenants WHERE id = ?`,
}

// groupRows are a group with its IAM policies. The database removes its
// members and the bucket permissions granted to it.
var groupRows = entityRows{
	dependents: []string{
		`DELETE FROM iam_inline_policies WHERE target_type = '` + auth.IAMTargetGroup + `' AND target_id = ?`,
		`DELETE FROM iam_policy_attachments WHERE target_type = '` + auth.IAMTargetGroup + `' AND target_id = ?`,
	},
	own: `DELETE FROM groups WHERE id = ?`,
}

// iamPolicyRows are an IAM policy with its versions.
var iamPolicyRows = entityRows{
	dependents: []string{`DELETE FROM iam_policy_versions WHERE policy_name = ?`},
	own:        `DELETE FROM iam_policies WHERE name = ?`,
}

// delete removes the rows of the entity of id, and gives how many of its own.
func (e entityRows) delete(ctx context.Context, tx *sql.Tx, id string) (int64, error) {
	for _, query := range e.dependents {
		if _, err := tx.ExecContext(ctx, query, id); err != nil {
			return 0, err
		}
	}
	return execAffected(ctx, tx, e.own, id)
}

// receivedDeletion is a kind of entity whose deletion a peer sends: noun
// names it in the log, idNoun in a refusal, field is its ID's log field.
type receivedDeletion struct{ entityType, noun, idNoun, field string }

var (
	groupDeletions            = receivedDeletion{cluster.EntityTypeGroup, "group", "group", "group_id"}
	tenantDeletions           = receivedDeletion{cluster.EntityTypeTenant, "tenant", "tenant", "tenant_id"}
	userDeletions             = receivedDeletion{cluster.EntityTypeUser, "user", "user", "user_id"}
	idpProviderDeletions      = receivedDeletion{cluster.EntityTypeIDPProvider, "IDP provider", "provider", "provider_id"}
	groupMappingDeletions     = receivedDeletion{cluster.EntityTypeGroupMapping, "group mapping", "mapping", "mapping_id"}
	accessKeyDeletions        = receivedDeletion{cluster.EntityTypeAccessKey, "access key", "access key", "access_key_id"}
	bucketPermissionDeletions = receivedDeletion{cluster.EntityTypeBucketPermission, "bucket permission", "permission", "permission_id"}
)

// receiveDeletion applies the deletion of one entity of kind a peer sends.
func (s *Server) receiveDeletion(w http.ResponseWriter, r *http.Request, kind receivedDeletion) {
	ctx := r.Context()
	sourceNodeID, ok := ctx.Value("cluster_node_id").(string)
	if !ok {
		logrus.Warn("Cluster node ID not found in context")
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var deleteData struct {
		ID        string `json:"id"`
		DeletedAt int64  `json:"deleted_at"`
	}
	if err := json.NewDecoder(r.Body).Decode(&deleteData); err != nil {
		logrus.WithError(err).Error("Failed to decode " + kind.noun + " deletion data")
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()
	if deleteData.ID == "" {
		http.Error(w, "Missing "+kind.idNoun+" ID", http.StatusBadRequest)
		return
	}
	logrus.WithFields(logrus.Fields{
		"source_node_id": sourceNodeID,
		kind.field:       deleteData.ID,
	}).Info("Receiving " + kind.noun + " deletion from synchronization")
	if _, err := s.applyReceivedDeletion(ctx, kind.entityType, deleteData.ID, receivedDeletionTime(deleteData.DeletedAt), sourceNodeID); err != nil {
		logrus.WithError(err).WithField("id", deleteData.ID).Error("Failed to apply a received deletion")
		http.Error(w, "Failed to apply deletion: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}
