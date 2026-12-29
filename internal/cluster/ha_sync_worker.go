package cluster

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/maxiofs/maxiofs/internal/bgwork"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/sirupsen/logrus"
)

const (
	SyncJobRunning = "running"
	SyncJobDone    = "done"
	SyncJobFailed  = "failed"

	syncPageSize        = 500
	syncCheckpointEvery = 100
)

// SyncJobStatus represents the persisted state of one initial sync job.
type SyncJobStatus struct {
	ID                   int64      `json:"id"`
	TargetNodeID         string     `json:"target_node_id"`
	Status               string     `json:"status"`
	ObjectsSynced        int64      `json:"objects_synced"`
	LastCheckpointBucket string     `json:"last_checkpoint_bucket"`
	LastCheckpointKey    string     `json:"last_checkpoint_key"`
	StartedAt            time.Time  `json:"started_at"`
	CompletedAt          *time.Time `json:"completed_at,omitempty"`
	ErrorMessage         string     `json:"error_message,omitempty"`
}

// HASyncWorker copies the existing objects to new replica nodes when the
// replication factor grows or a node joins. One goroutine per target node; a
// checkpoint in the cluster DB lets a crash resume.
type HASyncWorker struct {
	objMgr    object.Manager
	bucketMgr bucket.Manager
	mgr       *Manager
	keys      keyLister
	buckets   *BucketStates

	bgwork.Worker
	mu      sync.Mutex
	running map[string]context.CancelFunc // nodeID → cancel func
	// repairing is set while a repair of the copies runs; repairAgain, when
	// one more is asked for.
	repairing   atomic.Bool
	repairAgain atomic.Bool
	// placing is held while PlaceWrites runs; placed is set once it has.
	placing sync.Mutex
	placed  atomic.Bool
	// drain follows the move of this node's objects while it is drained.
	drain drainProgress
}

// Stop cancels the in-flight syncs and waits for them. Their final status write
// goes to the same database the shutdown is about to close, so returning before
// they finish means writing into a closed handle.
func (w *HASyncWorker) Stop() {
	w.mu.Lock()
	for _, cancel := range w.running {
		cancel()
	}
	w.mu.Unlock()
	w.Worker.Stop()
}

// keyLister lists a bucket's keys from the index, including keys whose latest
// version is a delete marker.
type keyLister interface {
	ListObjects(ctx context.Context, bucket, prefix, marker string, maxKeys int) ([]*metadata.ObjectMetadata, string, error)
}

// NewHASyncWorker creates a worker.  Call Start once at server startup, then
// call Trigger whenever the replication factor changes. keys is the metadata
// index the sync walks.
func NewHASyncWorker(objMgr object.Manager, bucketMgr bucket.Manager, mgr *Manager, keys keyLister) *HASyncWorker {
	return &HASyncWorker{
		objMgr:    objMgr,
		bucketMgr: bucketMgr,
		mgr:       mgr,
		keys:      keys,
		running:   make(map[string]context.CancelFunc),
	}
}

// SetBucketStates makes a sync send the new replica every bucket before the
// objects that go into them.
func (w *HASyncWorker) SetBucketStates(b *BucketStates) {
	w.buckets = b
}

// Start resumes any sync jobs that were still running when the server last
// stopped. A node whose writes are not placed yet, with a factor of 1, places
// them and sends the other nodes its buckets and entries (see PlaceWrites).
// Must be called once at startup, before serving requests.
func (w *HASyncWorker) Start(ctx context.Context) {
	w.placeFirstWrites(ctx)
	jobs, err := w.runningJobs(ctx)
	if err != nil {
		logrus.WithError(err).Warn("HASyncWorker: failed to query in-progress jobs")
		return
	}
	for _, j := range jobs {
		node, err := w.mgr.GetNode(ctx, j.nodeID)
		if err != nil {
			logrus.WithField("node_id", j.nodeID).Warn("HASyncWorker: node not found on resume, skipping")
			continue
		}
		logrus.WithFields(logrus.Fields{
			"job_id": j.id, "node_id": j.nodeID,
		}).Info("HASyncWorker: resuming sync job")
		w.startJob(ctx, j.id, node, j.bucket, j.key)
	}
}

// placeFirstWrites places, once, the writes held in a cluster that keeps one
// copy and never placed them.
func (w *HASyncWorker) placeFirstWrites(ctx context.Context) {
	if !w.mgr.IsClusterEnabled() {
		return
	}
	factor, err := w.mgr.GetReplicationFactor(ctx)
	placed, perr := w.mgr.writesPlaced(ctx)
	if err != nil || perr != nil || factor > 1 || placed {
		return
	}
	w.Spawn(func() {
		if err := w.PlaceWrites(ctx); err != nil {
			logrus.WithError(err).Warn("HASyncWorker: the writes held here are not placed; the anti-entropy places them")
			return
		}
		w.Trigger(ctx)
	})
}

type runningJob struct {
	id     int64
	nodeID string
	bucket string
	key    string
}

// runningJobs are the sync jobs a stop left running, with their checkpoints.
func (w *HASyncWorker) runningJobs(ctx context.Context) ([]runningJob, error) {
	rows, err := w.mgr.db.QueryContext(ctx,
		`SELECT id, target_node_id, last_checkpoint_bucket, last_checkpoint_key
		 FROM ha_sync_jobs WHERE status = ?`, SyncJobRunning)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []runningJob
	for rows.Next() {
		var j runningJob
		if err := rows.Scan(&j.id, &j.nodeID, &j.bucket, &j.key); err == nil {
			jobs = append(jobs, j)
		}
	}
	return jobs, nil
}

// Trigger starts a sync job for every healthy node that has not had one
// completed: it is sent every entry, and the data it is to hold. It repairs the copies once those jobs end, so that every
// node holds the entries whose copies change (see RepairPlacement).
// Safe to call multiple times; already-running jobs are skipped.
func (w *HASyncWorker) Trigger(ctx context.Context) {
	if !w.mgr.IsClusterEnabled() {
		return
	}
	localID, err := w.mgr.GetLocalNodeID(ctx)
	if err != nil {
		return
	}
	healthy, err := w.mgr.GetHealthyNodes(ctx)
	if err != nil {
		return
	}

	var jobs []<-chan struct{}
	for _, n := range healthy {
		if n.ID == localID {
			continue
		}

		w.mu.Lock()
		_, alreadyRunning := w.running[n.ID]
		skipBecauseDone := false
		if !alreadyRunning {
			var existingStatus string
			if scanErr := w.mgr.db.QueryRowContext(ctx,
				`SELECT status FROM ha_sync_jobs WHERE target_node_id = ? ORDER BY id DESC LIMIT 1`, n.ID,
			).Scan(&existingStatus); scanErr == nil && existingStatus == SyncJobDone {
				skipBecauseDone = true
			} else {
				// Reserve the slot; startJob will overwrite with the real cancel.
				w.running[n.ID] = func() {}
			}
		}
		w.mu.Unlock()
		if alreadyRunning || skipBecauseDone {
			continue
		}

		result, insertErr := w.mgr.db.ExecContext(ctx,
			`INSERT INTO ha_sync_jobs
			 (target_node_id, status, objects_synced, last_checkpoint_bucket, last_checkpoint_key, started_at)
			 VALUES (?, ?, 0, '', '', ?)`,
			n.ID, SyncJobRunning, time.Now())
		if insertErr != nil {
			logrus.WithError(insertErr).WithField("node_id", n.ID).Warn("HASyncWorker: failed to create job")
			w.mu.Lock()
			delete(w.running, n.ID)
			w.mu.Unlock()
			continue
		}
		jobID, _ := result.LastInsertId()

		node := n // capture for goroutine
		logrus.WithFields(logrus.Fields{
			"job_id": jobID, "node_id": n.ID,
		}).Info("HASyncWorker: starting initial sync")
		jobs = append(jobs, w.startJob(ctx, jobID, node, "", ""))
	}
	if len(jobs) == 0 {
		w.StartRepair(ctx)
		return
	}
	w.Spawn(func() {
		for _, done := range jobs {
			<-done
		}
		w.StartRepair(ctx)
	})
}

// PlaceWrites gives this node, with a factor of 1, as the location of every
// write it holds that names no node: a write made before the node was in a
// cluster, or while a factor of 1 kept each bucket on one node. The other
// nodes are then sent its entry without its data. It runs once per node,
// before anything sends entries to another node (sync, anti-entropy and
// catch-up). A write it fails to place is placed by the repair (see adopt).
func (w *HASyncWorker) PlaceWrites(ctx context.Context) error {
	if w.placed.Load() {
		return nil
	}
	w.placing.Lock()
	defer w.placing.Unlock()
	if w.placed.Load() {
		return nil
	}
	factor, err := w.mgr.GetReplicationFactor(ctx)
	if err != nil {
		return err
	}
	if factor > 1 {
		return nil
	}
	done, err := w.mgr.writesPlaced(ctx)
	if err != nil {
		return err
	}
	if !done {
		logrus.Info("HASyncWorker: placing the writes held here")
		if err := w.claimWrites(ctx); err != nil {
			if ctx.Err() != nil || errors.Is(err, errWorkerStopped) {
				return err
			}
			logrus.WithError(err).Warn("HASyncWorker: some writes held here name no node; the repair finds their holders")
		}
		if err := w.mgr.setWritesPlaced(ctx); err != nil {
			return err
		}
		logrus.Info("HASyncWorker: the writes held here are placed")
	}
	w.placed.Store(true)
	return nil
}

// DropEntriesHeldElsewhere removes, once this node has left the cluster, its
// entries of the writes whose data the nodes of the cluster hold, which it no
// longer reaches, and of those cut in shards, which its shard alone cannot
// serve; the writes it holds whole stay. localID is the ID it had in the
// cluster.
func (w *HASyncWorker) DropEntriesHeldElsewhere(ctx context.Context, localID string) error {
	writer, ok := ReplicaWriter(w.objMgr)
	if !ok {
		return nil
	}
	return w.eachPage(ctx, func(ctx context.Context, bucket string, keys []string) error {
		var errs error
		for _, key := range keys {
			writes, err := keyWrites(ctx, w.objMgr, bucket, key)
			if err != nil {
				errs = errors.Join(errs, err)
				continue
			}
			for _, v := range writes {
				if v.IsDeleteMarker || len(v.Locations) == 0 || (slices.Contains(v.Locations, localID) && !isSharded(v)) {
					continue
				}
				errs = errors.Join(errs, writer.DropEntry(ctx, bucket, key, v.VersionID))
			}
		}
		return errs
	})
}

// claimWrites gives this node as the location of every write whose data it
// holds and that names no node.
func (w *HASyncWorker) claimWrites(ctx context.Context) error {
	writer, ok := ReplicaWriter(w.objMgr)
	if !ok {
		return nil
	}
	localID, err := w.mgr.GetLocalNodeID(ctx)
	if err != nil {
		return err
	}
	return w.eachPage(ctx, func(ctx context.Context, bucket string, keys []string) error {
		var errs error
		for _, key := range keys {
			writes, err := keyWrites(ctx, w.objMgr, bucket, key)
			if err != nil {
				errs = errors.Join(errs, err)
				continue
			}
			for _, v := range writes {
				if !unplaced(v) {
					continue
				}
				held, err := writer.HoldsData(ctx, bucket, key, v.VersionID)
				if err != nil || !held {
					errs = errors.Join(errs, err)
					continue
				}
				errs = errors.Join(errs, writer.SetLocations(ctx, bucket, key, locationsChange(v, []string{localID}, 1)))
			}
		}
		return errs
	})
}

// GetSyncJobs returns all sync jobs ordered newest first (for status display).
func (w *HASyncWorker) GetSyncJobs(ctx context.Context) ([]SyncJobStatus, error) {
	rows, err := w.mgr.db.QueryContext(ctx,
		`SELECT id, target_node_id, status, objects_synced,
		        last_checkpoint_bucket, last_checkpoint_key,
		        started_at, completed_at, error_message
		 FROM ha_sync_jobs ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []SyncJobStatus
	for rows.Next() {
		var j SyncJobStatus
		var completedAt sql.NullTime
		var errMsg sql.NullString
		if err := rows.Scan(
			&j.ID, &j.TargetNodeID, &j.Status, &j.ObjectsSynced,
			&j.LastCheckpointBucket, &j.LastCheckpointKey,
			&j.StartedAt, &completedAt, &errMsg,
		); err != nil {
			continue
		}
		if completedAt.Valid {
			j.CompletedAt = &completedAt.Time
		}
		if errMsg.Valid {
			j.ErrorMessage = errMsg.String
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

// startJob runs a sync job; the channel it returns is closed when the job
// ends.
func (w *HASyncWorker) startJob(ctx context.Context, jobID int64, node *Node, startBucket, startKey string) <-chan struct{} {
	jobCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	w.mu.Lock()
	w.running[node.ID] = cancel
	w.mu.Unlock()

	started := w.Spawn(func() {
		defer func() {
			cancel()
			w.mu.Lock()
			delete(w.running, node.ID)
			w.mu.Unlock()
			close(done)
		}()

		syncStart := time.Now()
		syncErr := w.runSync(jobCtx, jobID, node, startBucket, startKey)
		now := time.Now()
		// A sync that shutdown or a cancelled job stopped is not a run.
		if jobCtx.Err() == nil {
			if o := w.mgr.taskObserver.Load(); o != nil && *o != nil {
				(*o)("ha_sync", now.Sub(syncStart), syncErr != nil)
			}
		}

		if syncErr != nil && jobCtx.Err() == nil {
			// Real failure (not context cancellation).
			logrus.WithError(syncErr).WithField("node_id", node.ID).Error("HASyncWorker: sync failed")
			w.mgr.db.ExecContext(context.Background(), //nolint:errcheck
				`UPDATE ha_sync_jobs SET status=?, completed_at=?, error_message=? WHERE id=?`,
				SyncJobFailed, now, syncErr.Error(), jobID)
		} else if syncErr == nil {
			logrus.WithFields(logrus.Fields{
				"job_id": jobID, "node_id": node.ID,
			}).Info("HASyncWorker: initial sync completed successfully")
			w.mgr.db.ExecContext(context.Background(), //nolint:errcheck
				`UPDATE ha_sync_jobs SET status=?, completed_at=? WHERE id=?`,
				SyncJobDone, now, jobID)
		}
		// If jobCtx.Err() != nil the server is shutting down — leave status as
		// "running" so that Start() resumes from the last checkpoint on next boot.
	})

	if !started {
		// Shutting down: leave the job "running" so the next boot resumes it.
		cancel()
		w.mu.Lock()
		delete(w.running, node.ID)
		w.mu.Unlock()
		close(done)
	}
	return done
}

func (w *HASyncWorker) runSync(ctx context.Context, jobID int64, node *Node, startBucket, startKey string) error {
	if err := w.PlaceWrites(ctx); err != nil {
		return fmt.Errorf("place the writes held here: %w", err)
	}
	localID, err := w.mgr.GetLocalNodeID(ctx)
	if err != nil {
		return fmt.Errorf("get local node ID: %w", err)
	}
	run := &syncRun{w: w, client: NewProxyClient(w.mgr.GetTLSConfig()), node: node, localID: localID, jobID: jobID}
	if err := w.buckets.SyncNode(ctx, run.client, node, localID); err != nil {
		return fmt.Errorf("send buckets: %w", err)
	}
	buckets, err := w.bucketMgr.ListBuckets(ctx, "")
	if err != nil {
		return fmt.Errorf("list buckets: %w", err)
	}
	if startBucket != "" {
		// A resumed job counts what it sent before.
		w.mgr.db.QueryRowContext(ctx, `SELECT objects_synced FROM ha_sync_jobs WHERE id=?`, jobID).Scan(&run.synced) //nolint:errcheck
	}
	// A checkpoint bucket deleted since resumes from the first bucket.
	startIdx := max(0, slices.IndexFunc(buckets, func(b bucket.Bucket) bool { return bucketPath(b) == startBucket }))
	for _, b := range buckets[startIdx:] {
		bp := bucketPath(b)
		marker := ""
		if bp == startBucket {
			marker = startKey
		}
		if err := run.bucket(ctx, bp, marker); err != nil {
			return err
		}
	}
	run.finish(ctx)
	return nil
}

// syncRun is one sync of a node and how far it got. What could not be sent is
// left to the catch-up: the node is recorded as having missed the writes since
// the oldest of it.
type syncRun struct {
	w               *HASyncWorker
	client          *ProxyClient
	node            *Node
	localID         string
	jobID           int64
	synced, skipped int64
	oldestSkipped   time.Time
}

func (r *syncRun) skip(modified time.Time) {
	r.skipped++
	if r.oldestSkipped.IsZero() || modified.Before(r.oldestSkipped) {
		r.oldestSkipped = modified
	}
}

// finish records what the sync could not send, for the catch-up, and its final
// progress, the checkpoint cleared.
func (r *syncRun) finish(ctx context.Context) {
	note := ""
	if r.skipped > 0 {
		r.w.mgr.noteMissedWrites(ctx, r.localID, r.oldestSkipped, r.node.ID)
		note = fmt.Sprintf("%d object(s) not sent; the catch-up sends them", r.skipped)
	}
	r.w.mgr.db.ExecContext(context.Background(), //nolint:errcheck
		`UPDATE ha_sync_jobs
		 SET objects_synced=?, last_checkpoint_bucket='', last_checkpoint_key='', error_message=?
		 WHERE id=?`,
		r.synced, note, r.jobID)
}

// bucket sends the node every key of bucket after marker.
func (r *syncRun) bucket(ctx context.Context, bucket, marker string) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		entries, next, err := r.w.keys.ListObjects(ctx, bucket, "", marker, syncPageSize)
		if err != nil {
			logrus.WithError(err).WithField("bucket", bucket).
				Warn("HASyncWorker: list objects error, skipping bucket")
			r.skip(time.Unix(1, 0))
			return nil
		}
		if err := r.page(ctx, bucket, entries); err != nil {
			return err
		}
		if next == "" {
			return nil
		}
		marker = next
	}
}

// page sends the node the keys of entries, with a checkpoint every
// syncCheckpointEvery objects sent.
func (r *syncRun) page(ctx context.Context, bucket string, entries []*metadata.ObjectMetadata) error {
	keys := make([]string, len(entries))
	for i, obj := range entries {
		keys[i] = obj.Key
	}
	held := heldBy(ctx, r.client, r.node, r.localID, bucket, keys)
	for _, obj := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var holds *ChecksumEntry
		if e, ok := held[obj.Key]; ok {
			holds = &e
		}
		if err := r.w.syncKey(ctx, r.client, r.node, r.localID, bucket, obj.Key, holds); err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{
				"bucket": bucket, "key": obj.Key, "node_id": r.node.ID,
			}).Warn("HASyncWorker: object sync failed, skipping")
			r.skip(obj.LastModified)
			continue
		}
		r.synced++
		if r.synced%syncCheckpointEvery == 0 {
			r.w.mgr.db.ExecContext(ctx, //nolint:errcheck
				`UPDATE ha_sync_jobs
				 SET objects_synced=?, last_checkpoint_bucket=?, last_checkpoint_key=?
				 WHERE id=?`,
				r.synced, bucket, obj.Key, r.jobID)
		}
	}
	return nil
}

// syncKey copies every version of key to node; held is what node holds of
// key, nil when unknown.
func (w *HASyncWorker) syncKey(ctx context.Context, client *ProxyClient, node *Node, localID, bucket, key string, held *ChecksumEntry) error {
	_, err := sendKeyVersions(ctx, client, w.objMgr, node, localID, bucket, key, held)
	return err
}

// heldBy asks node which writes of keys it holds, so that it is not sent data
// it holds. Without its answer, nil: the data it is to hold is sent.
func heldBy(ctx context.Context, client *ProxyClient, node *Node, localID, bucket string, keys []string) map[string]ChecksumEntry {
	if len(keys) == 0 {
		return nil
	}
	entries, _, err := fetchPeerChecksums(ctx, client, node, localID, bucket, keys, true)
	if err != nil {
		return nil
	}
	held := make(map[string]ChecksumEntry, len(entries))
	for _, e := range entries {
		held[e.Key] = e
	}
	return held
}

// sendKeyVersions copies every version of key to node, oldest first, so that
// the latest stays the latest there: stored versions with their IDs, lock
// state and attributes, delete markers as delete markers with their IDs and
// times, then the current object when it has no version ID — a bucket never
// versioned, or a write while versioning was suspended. held is what node
// holds of key, nil when unknown. It returns the bytes of data sent.
func sendKeyVersions(ctx context.Context, client *ProxyClient, objects object.Manager, node *Node, localID, bucket, key string, held *ChecksumEntry) (int64, error) {
	versions, err := keyVersions(ctx, objects, bucket, key)
	if err != nil {
		return 0, err
	}
	sent, err := sendVersions(ctx, client, objects, node, localID, bucket, key, versions, held)
	if err != nil {
		return sent, err
	}
	current, err := objects.GetObjectMetadata(ctx, bucket, key)
	switch {
	case errors.Is(err, object.ErrObjectNotFound):
		return sent, nil
	case err != nil:
		return sent, err
	case current.VersionID == "":
		data, err := sendCopy(ctx, client, objects, node, localID, bucket, key, object.ObjectVersion{Object: *current}, held)
		if err != nil {
			return sent, err
		}
		if data {
			sent += current.Size
		}
	}
	return sent, nil
}

// keyVersions lists the versions and delete markers of key, oldest first.
func keyVersions(ctx context.Context, objects object.Manager, bucket, key string) ([]object.ObjectVersion, error) {
	versions, err := objects.GetObjectVersions(ctx, bucket, key)
	if err != nil && !errors.Is(err, object.ErrObjectNotFound) {
		return nil, err
	}
	sort.SliceStable(versions, func(i, j int) bool {
		a, b := versions[i].LastModified.Unix(), versions[j].LastModified.Unix()
		if a != b {
			return a < b
		}
		return versions[i].VersionID < versions[j].VersionID
	})
	return versions, nil
}

// KeyVersionIDs lists the IDs of the versions and delete markers of key.
func KeyVersionIDs(ctx context.Context, objects object.Manager, bucket, key string) ([]string, error) {
	versions, err := keyVersions(ctx, objects, bucket, key)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(versions))
	for i, v := range versions {
		ids[i] = v.VersionID
	}
	return ids, nil
}

// sendVersions copies versions and delete markers of key to node, in order,
// and returns the bytes sent. held is what node holds of key, nil when
// unknown.
func sendVersions(ctx context.Context, client *ProxyClient, objects object.Manager, node *Node, localID, bucket, key string, versions []object.ObjectVersion, held *ChecksumEntry) (int64, error) {
	var sent int64
	for _, v := range versions {
		data, err := sendCopy(ctx, client, objects, node, localID, bucket, key, v, held)
		if err != nil {
			return sent, fmt.Errorf("version %s: %w", v.VersionID, err)
		}
		if data {
			sent += v.Size
		}
	}
	return sent, nil
}

// sendCopy sends node its copy of one version of key: a delete marker as a
// delete; the data when this node and node both hold it, or when the version
// names no node, unless held, what node holds of key, says it has the data;
// the entry otherwise, and a node that is to hold the data is sent it by one
// that holds it. It reports whether the data was sent.
func sendCopy(ctx context.Context, client *ProxyClient, objects object.Manager, node *Node, localID, bucket, key string, v object.ObjectVersion, held *ChecksumEntry) (bool, error) {
	switch {
	case v.IsDeleteMarker:
		return false, sendHADelete(ctx, client, node, localID, bucket, key, "", v.VersionID, v.LastModified)
	case held != nil && holdsWrite(*held, v):
	case isSharded(v):
		// A shard is made for its node from the other shards (see the
		// scrubber); the entry goes alone.
	case len(v.Locations) == 0 || (slices.Contains(v.Locations, node.ID) && slices.Contains(v.Locations, localID)):
		return true, sendObjectVersion(ctx, client, objects, node, localID, bucket, key, v.VersionID)
	}
	return false, sendEntryOf(ctx, client, objects, node, localID, bucket, key, v.VersionID)
}

// sendEntryOf sends node this node's entry of one version of key, or of its
// current object when versionID is empty.
func sendEntryOf(ctx context.Context, client *ProxyClient, objects object.Manager, node *Node, localID, bucket, key, versionID string) error {
	writer, ok := ReplicaWriter(objects)
	if !ok {
		return fmt.Errorf("this node keeps no entries to send")
	}
	entry, err := writer.ObjectEntry(ctx, bucket, key, versionID)
	if err != nil {
		return err
	}
	body, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	return sendObjectEntry(ctx, client, node, localID, bucket, body)
}

// ReplicaWriter is the manager that reads and stores this node's entries,
// below the HA layer.
func ReplicaWriter(objects object.Manager) (object.ReplicaMetadataWriter, bool) {
	if ha, ok := objects.(*HAObjectManager); ok {
		objects = ha.Manager
	}
	writer, ok := objects.(object.ReplicaMetadataWriter)
	return writer, ok
}

// bucketPath returns the canonical bucket path used by object.Manager:
// "tenantID/bucketName" when a tenant exists, or just "bucketName".
func bucketPath(b bucket.Bucket) string {
	if b.TenantID != "" {
		return b.TenantID + "/" + b.Name
	}
	return b.Name
}
