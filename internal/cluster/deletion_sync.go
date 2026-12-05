package cluster

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/sirupsen/logrus"
)

// syncTable is where a kind's sync manager records what each node took.
type syncTable interface {
	needsSynchronization(ctx context.Context, id, nodeID, checksum string) (bool, error)
	updateSyncStatus(ctx context.Context, id, sourceNodeID, destNodeID, checksum string) error
}

// deletedChecksum is the checksum a sync table records for a deletion a node
// took.
const deletedChecksum = "DELETED"

// deletionSync sends the deletions of one kind of entity, as the deletion log
// holds them, to other nodes.
type deletionSync struct {
	db             *sql.DB
	clusterManager *Manager
	proxyClient    *ProxyClient
	log            *logrus.Entry
	entityType     string // the kind, as the deletion log names it
	noun           string // the kind, as the log names it
	path           string // where a node takes them, under /api/internal/cluster/
	idField        string // the log field of an entity's ID
	// taken, when set, records what each node took: a deletion is not sent
	// again to a node that took it. Without it, every round sends them all.
	taken syncTable
}

// run sends every deletion of the kind to each of targetNodes.
func (d deletionSync) run(ctx context.Context, targetNodes []*Node, localNodeID string) {
	deletions, err := ListDeletions(ctx, d.db, d.entityType)
	if err != nil {
		d.log.WithError(err).Error("Failed to list " + d.noun + " deletion tombstones")
		return
	}
	if len(deletions) == 0 {
		return
	}
	nodeToken, err := d.clusterManager.GetLocalNodeToken(ctx)
	if err != nil {
		d.log.WithError(err).Error("Failed to get node token for " + d.noun + " deletion sync")
		return
	}
	for _, deletion := range deletions {
		for _, node := range targetNodes {
			d.deliver(ctx, deletion, node, localNodeID, nodeToken)
		}
	}
}

// deliver sends deletion to node, unless it took it already.
func (d deletionSync) deliver(ctx context.Context, deletion *DeletionEntry, node *Node, localNodeID, nodeToken string) {
	if d.taken != nil {
		if need, err := d.taken.needsSynchronization(ctx, deletion.EntityID, node.ID, deletedChecksum); err == nil && !need {
			return
		}
	}
	if err := d.send(ctx, deletion, node, localNodeID, nodeToken); err != nil {
		d.log.WithFields(logrus.Fields{
			d.idField: deletion.EntityID,
			"node_id": node.ID,
			"error":   err,
		}).Warn("Failed to send " + d.noun + " deletion to node")
		return
	}
	if d.taken == nil {
		return
	}
	if err := d.taken.updateSyncStatus(ctx, deletion.EntityID, localNodeID, node.ID, deletedChecksum); err != nil {
		d.log.WithError(err).Warn("Failed to record " + d.noun + " tombstone delivery status")
	}
}

func (d deletionSync) send(ctx context.Context, deletion *DeletionEntry, node *Node, sourceNodeID, nodeToken string) error {
	payload, _ := json.Marshal(map[string]any{"id": deletion.EntityID, "deleted_at": deletion.DeletedAt})
	url := node.Endpoint + "/api/internal/cluster/" + d.path

	req, err := d.proxyClient.CreateAuthenticatedRequest(ctx, "POST", url, bytes.NewReader(payload), sourceNodeID, nodeToken)
	if err != nil {
		return fmt.Errorf("failed to create deletion request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.proxyClient.DoAuthenticatedRequest(req)
	if err != nil {
		return fmt.Errorf("failed to execute deletion request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("unexpected status code %d: %s", resp.StatusCode, string(body))
	}
	return nil
}
