package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/sirupsen/logrus"
)

// syncedRow is a kind of row a peer sends to be stored here: noun names it in
// the log, field is its ID's log field and fields are the others it is logged
// with. changedAt is nil when any deletion of the row wins over a copy,
// however late the copy changed.
type syncedRow[T any] struct {
	entityType, noun, field string
	id                      func(*T) string
	changedAt               func(*T) int64
	fields                  func(*T) logrus.Fields
	store                   func(s *Server, ctx context.Context, row *T) error
}

// receiveRow stores one row of kind a peer sends, unless this node deleted it.
func receiveRow[T any](s *Server, w http.ResponseWriter, r *http.Request, kind syncedRow[T]) {
	ctx := r.Context()
	sourceNodeID, ok := ctx.Value("cluster_node_id").(string)
	if !ok {
		logrus.Warn("Cluster node ID not found in context")
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var row T
	if err := json.NewDecoder(r.Body).Decode(&row); err != nil {
		logrus.WithError(err).Error("Failed to decode " + kind.noun + " data")
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	id := kind.id(&row)
	fields := kind.fields(&row)
	fields[kind.field] = id
	logrus.WithFields(fields).WithField("source_node_id", sourceNodeID).Info("Receiving " + kind.noun + " from synchronization")

	// A deletion that cannot be checked is not overwritten: the peer sends again.
	deleted, err := kind.deleted(ctx, s.db, &row)
	if err != nil {
		logrus.WithError(err).WithField(kind.field, id).Warn("Synced change not stored: its deletion could not be checked")
		http.Error(w, "Failed to check for a deletion", http.StatusInternalServerError)
		return
	}
	if deleted {
		logrus.WithField(kind.field, id).Debug("Skipping sync for deleted " + kind.noun + " (tombstone exists)")
		writeSyncAnswer(w, "Skipped (deleted)")
		return
	}
	if err := kind.store(s, ctx, &row); err != nil {
		logrus.WithError(err).WithField(kind.field, id).Error("Failed to store " + kind.noun)
		http.Error(w, "Failed to store "+kind.noun+": "+err.Error(), http.StatusInternalServerError)
		return
	}
	synced := strings.ToUpper(kind.noun[:1]) + kind.noun[1:] + " synchronized successfully"
	logrus.WithFields(fields).Info(synced)
	writeSyncAnswer(w, synced)
}

// deleted reports whether this node deleted the row: at any time, or after the
// copy changed.
func (kind syncedRow[T]) deleted(ctx context.Context, db *sql.DB, row *T) (bool, error) {
	if kind.changedAt == nil {
		return cluster.HasDeletion(ctx, db, kind.entityType, kind.id(row))
	}
	return cluster.DeletionSupersedes(ctx, db, kind.entityType, kind.id(row), kind.changedAt(row))
}

func writeSyncAnswer(w http.ResponseWriter, message string) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "message": message})
}
