package cluster

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/maxiofs/maxiofs/internal/bgwork"
	"io"
	"math/rand"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/sirupsen/logrus"
)

// Pebble key under which the scrubber persists its mid-cycle checkpoint.
const scrubCheckpointKey = "ha:scrub:checkpoint"

// Defaults applied if cluster_global_config does not have a value yet.
const (
	defaultScrubIntervalHours = 24
	defaultScrubRateLimit     = 50
	defaultScrubBatchSize     = 500
	scrubRunsKeepRecent       = 30
)

// ScrubCheckpoint is the JSON blob written to Pebble between batches so that
// a server restart resumes mid-cycle from the same place.
type ScrubCheckpoint struct {
	CycleID          string    `json:"cycle_id"`
	StartedAt        time.Time `json:"started_at"`
	BucketOrder      []string  `json:"bucket_order"`
	CurrentBucketIdx int       `json:"current_bucket_idx"`
	LastKey          string    `json:"last_key"`
	BucketsScanned   int       `json:"buckets_scanned"`
	ObjectsCompared  int64     `json:"objects_compared"`
	DivergencesFound int64     `json:"divergences_found"`
	DivergencesFixed int64     `json:"divergences_fixed"`
	RunID            int64     `json:"run_id"`
	// Since, when set, limits a catch-up cycle to objects modified at or after
	// this unix time.
	Since int64 `json:"since,omitempty"`
	// Unreconciled counts objects left uncompared or unrepaired: a peer that
	// did not answer, or a push, pull or delete that failed.
	Unreconciled int64 `json:"unreconciled,omitempty"`
}

// ScrubRun mirrors one row of the ha_scrub_runs table for status display.
type ScrubRun struct {
	ID               int64      `json:"id"`
	CycleID          string     `json:"cycle_id"`
	StartedAt        time.Time  `json:"started_at"`
	CompletedAt      *time.Time `json:"completed_at,omitempty"`
	Status           string     `json:"status"`
	BucketsScanned   int        `json:"buckets_scanned"`
	ObjectsCompared  int64      `json:"objects_compared"`
	DivergencesFound int64      `json:"divergences_found"`
	DivergencesFixed int64      `json:"divergences_fixed"`
	ErrorMessage     string     `json:"error_message,omitempty"`
}

// AntiEntropyScrubber compares local objects with their peer replicas on a
// schedule and reconciles divergences via LWW.  One instance runs per node.
type AntiEntropyScrubber struct {
	objMgr    object.Manager
	bucketMgr bucket.Manager
	mgr       *Manager
	rawKV     metadata.RawKVStore
	buckets   *BucketStates

	bgwork.Worker
	mu        sync.Mutex
	cancel    context.CancelFunc
	currentCP *ScrubCheckpoint // in-memory snapshot for status endpoint

	caughtUp chan struct{}        // signalled by CatchUp
	pending  map[string]time.Time // node ID → earliest write it missed

	afterCycle atomic.Pointer[func()]
	place      atomic.Pointer[func(context.Context) error]
}

// catchUpMargin widens a catch-up window: a delete's tombstone is dated a
// moment before the fan-out that records the miss.
const catchUpMargin = time.Minute

// NewAntiEntropyScrubber wires a scrubber.  rawKV is used for the persistent
// mid-cycle checkpoint; passing the underlying metadata store works.
func NewAntiEntropyScrubber(objMgr object.Manager, bucketMgr bucket.Manager, mgr *Manager, rawKV metadata.RawKVStore) *AntiEntropyScrubber {
	return &AntiEntropyScrubber{
		objMgr:    objMgr,
		bucketMgr: bucketMgr,
		mgr:       mgr,
		rawKV:     rawKV,
		caughtUp:  make(chan struct{}, 1),
		pending:   make(map[string]time.Time),
	}
}

// AfterCycle sets what runs after each full cycle completes.
func (s *AntiEntropyScrubber) AfterCycle(fn func()) {
	s.afterCycle.Store(&fn)
}

// SetPlaceWrites sets what places the writes held here before a cycle or a
// catch-up sends entries (see HASyncWorker.PlaceWrites).
func (s *AntiEntropyScrubber) SetPlaceWrites(fn func(context.Context) error) {
	s.place.Store(&fn)
}

func (s *AntiEntropyScrubber) placeWrites(ctx context.Context) error {
	if fn := s.place.Load(); fn != nil {
		return (*fn)(ctx)
	}
	return nil
}

// SetBucketStates makes every cycle start by sending the peers every bucket,
// so the objects it compares have a bucket to go into.
func (s *AntiEntropyScrubber) SetBucketStates(b *BucketStates) {
	s.buckets = b
}

// CatchUp brings a node that is back up to date with the writes and deletes
// it missed since the given time. It runs as soon as no other cycle is
// running, whether or not the periodic scrub is enabled: it is the rebuild of
// a mirror, not a scrub.
func (s *AntiEntropyScrubber) CatchUp(nodeID string, since time.Time) {
	s.mu.Lock()
	if prev, ok := s.pending[nodeID]; !ok || since.Before(prev) {
		s.pending[nodeID] = since
	}
	s.mu.Unlock()
	select {
	case s.caughtUp <- struct{}{}:
	default:
	}
}

// Start launches the background scheduler goroutine.  Returns immediately.
// Safe to call once at server startup; subsequent calls are no-ops.
func (s *AntiEntropyScrubber) Start(ctx context.Context) {
	s.mu.Lock()
	if s.cancel != nil {
		s.mu.Unlock()
		return
	}
	scrubCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.mu.Unlock()

	s.Spawn(func() { s.run(scrubCtx) })
}

// Stop terminates the scheduler.  In-flight cycle is cancelled cleanly; the
// current checkpoint stays in Pebble so the next Start resumes from there.
func (s *AntiEntropyScrubber) Stop() {
	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.mu.Unlock()

	s.Worker.Stop()
}

// CurrentCheckpoint returns a snapshot of the in-progress cycle (nil when
// idle).  Used by the status endpoint.
func (s *AntiEntropyScrubber) CurrentCheckpoint() *ScrubCheckpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.currentCP == nil {
		return nil
	}
	cp := *s.currentCP
	cp.BucketOrder = append([]string(nil), s.currentCP.BucketOrder...)
	return &cp
}

func (s *AntiEntropyScrubber) publishCheckpoint(cp *ScrubCheckpoint) {
	if cp == nil {
		return
	}
	s.mu.Lock()
	snapshot := *cp
	snapshot.BucketOrder = append([]string(nil), cp.BucketOrder...)
	s.currentCP = &snapshot
	s.mu.Unlock()
}

// ListRecentRuns returns the last `limit` scrub runs newest first.
func (s *AntiEntropyScrubber) ListRecentRuns(ctx context.Context, limit int) ([]ScrubRun, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.mgr.db.QueryContext(ctx,
		`SELECT id, cycle_id, started_at, completed_at, status,
		        buckets_scanned, objects_compared, divergences_found,
		        divergences_fixed, error_message
		 FROM ha_scrub_runs ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var runs []ScrubRun
	for rows.Next() {
		var r ScrubRun
		var completedAt sql.NullTime
		var errMsg sql.NullString
		if err := rows.Scan(
			&r.ID, &r.CycleID, &r.StartedAt, &completedAt, &r.Status,
			&r.BucketsScanned, &r.ObjectsCompared, &r.DivergencesFound,
			&r.DivergencesFixed, &errMsg,
		); err != nil {
			continue
		}
		if completedAt.Valid {
			r.CompletedAt = &completedAt.Time
		}
		if errMsg.Valid {
			r.ErrorMessage = errMsg.String
		}
		runs = append(runs, r)
	}
	return runs, rows.Err()
}

// ---------------------------------------------------------------------------
// Scheduler
// ---------------------------------------------------------------------------

// errCycleIncomplete: a cycle ended with objects not compared or not repaired.
var errCycleIncomplete = errors.New("anti-entropy cycle incomplete")

func (s *AntiEntropyScrubber) run(ctx context.Context) {
	// The buckets first, whether or not the periodic scrub is enabled: a peer
	// that lacks one refuses every object written into it.
	s.buckets.SyncPeers(ctx)

	// Random jitter (5-60 min) before the first cycle so multi-node clusters
	// do not all start scanning at the same instant after a synchronized boot.
	jitter := time.Duration(5+rand.Intn(56)) * time.Minute //nolint:gosec // G404: timing jitter
	logrus.WithField("first_run_in", jitter).Info("AntiEntropyScrubber: scheduled first cycle")

	// On boot, if a checkpoint exists immediately resume — the previous
	// process was killed mid-cycle and we should finish that cycle first.
	if cp := s.loadCheckpoint(ctx); cp != nil {
		logrus.WithFields(logrus.Fields{
			"cycle_id":         cp.CycleID,
			"resume_bucket":    safeIndex(cp.BucketOrder, cp.CurrentBucketIdx),
			"buckets_scanned":  cp.BucketsScanned,
			"objects_compared": cp.ObjectsCompared,
		}).Info("AntiEntropyScrubber: resuming interrupted cycle")
		s.runCycle(ctx, cp, 0)
	}

	timer := time.NewTimer(jitter)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if !s.scrubEnabled(ctx) {
				logrus.Debug("AntiEntropyScrubber: disabled by config, skipping cycle")
			} else {
				_ = s.mgr.observeTask("anti_entropy", func() error {
					if !s.runCycle(ctx, nil, 0) {
						return errCycleIncomplete
					}
					return nil
				})
			}
			timer.Reset(s.cycleInterval(ctx))
		case <-s.caughtUp:
			s.runCatchUp(ctx)
		}
	}
}

// runCatchUp compares every object modified since the earliest pending miss
// with the peers, then sends each returning node the deletes and the queued
// metadata changes it missed. What fails is recorded as missed again, so the
// next health check retries it.
func (s *AntiEntropyScrubber) runCatchUp(ctx context.Context) {
	s.mu.Lock()
	pending := s.pending
	s.pending = make(map[string]time.Time)
	s.mu.Unlock()
	retry := func(nodeID string, t time.Time) {
		if ctx.Err() == nil {
			s.mgr.noteMissedWrites(ctx, "", t, nodeID)
		}
	}
	// A node down again by now is caught up when it is next back.
	for nodeID, t := range pending {
		if node, err := s.mgr.GetNode(ctx, nodeID); err != nil || !node.InService() {
			retry(nodeID, t)
			delete(pending, nodeID)
		}
	}
	if len(pending) == 0 {
		return
	}
	var since time.Time
	for _, t := range pending {
		if since.IsZero() || t.Before(since) {
			since = t
		}
	}

	logrus.WithFields(logrus.Fields{"nodes": len(pending), "since": since}).
		Info("AntiEntropyScrubber: catching up nodes that missed writes")
	if !s.runCycle(ctx, nil, since.Add(-catchUpMargin).Unix()) {
		for nodeID, t := range pending {
			retry(nodeID, t)
		}
		return
	}

	localID, err := s.mgr.GetLocalNodeID(ctx)
	if err != nil {
		for nodeID, t := range pending {
			retry(nodeID, t)
		}
		return
	}
	client := NewProxyClient(s.mgr.GetTLSConfig())
	for nodeID, t := range pending {
		node, err := s.mgr.GetNode(ctx, nodeID)
		if err == nil {
			err = s.replayDeletes(ctx, client, node, localID, t.Add(-catchUpMargin))
		}
		if err == nil {
			err = s.mgr.replayMetadataOps(ctx, client, node, localID)
		}
		if err != nil {
			logrus.WithError(err).WithField("node_id", nodeID).
				Warn("AntiEntropyScrubber: deletes not caught up, retrying at the next health check")
			retry(nodeID, t)
			continue
		}
		s.mgr.CatchUpEnded(ctx, nodeID, t.Unix())
	}
}

// runCycle performs one full pass.  When `resume` is non-nil it picks up from
// that checkpoint; otherwise a brand-new cycle is started.
//
// since, for a new cycle, limits it to objects modified at or after that unix
// time; 0 compares everything. It reports whether the cycle completed with
// every object compared and every divergence repaired.
func (s *AntiEntropyScrubber) runCycle(ctx context.Context, resume *ScrubCheckpoint, since int64) bool {
	if !s.mgr.IsClusterEnabled() {
		return true
	}
	if err := s.placeWrites(ctx); err != nil {
		logrus.WithError(err).Warn("AntiEntropyScrubber: the writes held here are not placed; skipping cycle")
		return false
	}

	s.buckets.SyncPeers(ctx)

	cp, runID, err := s.beginCycle(ctx, resume, since)
	if err != nil {
		logrus.WithError(err).Error("AntiEntropyScrubber: failed to begin cycle")
		return false
	}

	s.publishCheckpoint(cp)

	defer func() {
		s.mu.Lock()
		s.currentCP = nil
		s.mu.Unlock()
	}()

	cycleErr := s.executeCycle(ctx, cp)

	if cycleErr != nil && ctx.Err() == nil {
		// Real failure (not shutdown).  Mark the run failed, but leave the
		// checkpoint in place so the next interval retries.
		s.mgr.db.ExecContext(context.Background(), //nolint:errcheck
			`UPDATE ha_scrub_runs SET status='failed', completed_at=?, error_message=?,
			        buckets_scanned=?, objects_compared=?, divergences_found=?, divergences_fixed=?
			 WHERE id=?`,
			time.Now(), cycleErr.Error(),
			cp.BucketsScanned, cp.ObjectsCompared, cp.DivergencesFound, cp.DivergencesFixed,
			runID)
		logrus.WithError(cycleErr).Error("AntiEntropyScrubber: cycle failed")
		return false
	}

	if ctx.Err() != nil {
		// Shutdown: leave run as 'running' and checkpoint intact so resume works.
		return false
	}

	// Clean completion: clear checkpoint, mark run done, prune old run rows.
	s.deleteCheckpoint(ctx)
	s.mgr.db.ExecContext(context.Background(), //nolint:errcheck
		`UPDATE ha_scrub_runs SET status='done', completed_at=?,
		        buckets_scanned=?, objects_compared=?, divergences_found=?, divergences_fixed=?
		 WHERE id=?`,
		time.Now(),
		cp.BucketsScanned, cp.ObjectsCompared, cp.DivergencesFound, cp.DivergencesFixed,
		runID)
	s.pruneRuns(ctx)
	if fn := s.afterCycle.Load(); fn != nil && cp.Since <= 0 {
		(*fn)()
	}

	logrus.WithFields(logrus.Fields{
		"cycle_id":          cp.CycleID,
		"buckets_scanned":   cp.BucketsScanned,
		"objects_compared":  cp.ObjectsCompared,
		"divergences_found": cp.DivergencesFound,
		"divergences_fixed": cp.DivergencesFixed,
		"unreconciled":      cp.Unreconciled,
	}).Info("AntiEntropyScrubber: cycle completed")
	return cp.Unreconciled == 0
}

// beginCycle returns the checkpoint to use and the ha_scrub_runs row id.
func (s *AntiEntropyScrubber) beginCycle(ctx context.Context, resume *ScrubCheckpoint, since int64) (*ScrubCheckpoint, int64, error) {
	if resume != nil {
		return resume, resume.RunID, nil
	}

	buckets, err := s.bucketMgr.ListBuckets(ctx, "")
	if err != nil {
		return nil, 0, fmt.Errorf("list buckets: %w", err)
	}
	order := make([]string, 0, len(buckets))
	for _, b := range buckets {
		order = append(order, bucketPath(b))
	}
	rand.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] }) //nolint:gosec // G404: scan order

	cycleID := uuid.New().String()
	now := time.Now()
	res, err := s.mgr.db.ExecContext(ctx,
		`INSERT INTO ha_scrub_runs (cycle_id, started_at, status) VALUES (?, ?, 'running')`,
		cycleID, now)
	if err != nil {
		return nil, 0, fmt.Errorf("insert ha_scrub_runs: %w", err)
	}
	runID, _ := res.LastInsertId()

	cp := &ScrubCheckpoint{
		CycleID:     cycleID,
		StartedAt:   now,
		BucketOrder: order,
		RunID:       runID,
		Since:       since,
	}
	s.saveCheckpoint(ctx, cp)
	return cp, runID, nil
}

// executeCycle iterates buckets in checkpoint order, comparing each against
// every healthy peer.  Updates the checkpoint after every batch.
func (s *AntiEntropyScrubber) executeCycle(ctx context.Context, cp *ScrubCheckpoint) error {
	rateLimit := s.cycleRateLimit(ctx)
	perObjectDelay := time.Second / time.Duration(rateLimit)
	batchSize := s.cycleBatchSize(ctx)

	localID, err := s.mgr.GetLocalNodeID(ctx)
	if err != nil {
		return fmt.Errorf("get local node ID: %w", err)
	}
	client := NewProxyClient(s.mgr.GetTLSConfig())

	for ; cp.CurrentBucketIdx < len(cp.BucketOrder); cp.CurrentBucketIdx++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		bp := cp.BucketOrder[cp.CurrentBucketIdx]
		marker := cp.LastKey

		for {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			result, listErr := s.objMgr.ListObjects(ctx, bp, "", "", marker, batchSize)
			if listErr != nil {
				logrus.WithError(listErr).WithField("bucket", bp).
					Warn("AntiEntropyScrubber: list error, skipping bucket")
				break
			}
			if len(result.Objects) == 0 {
				break
			}

			objects := result.Objects
			if cp.Since > 0 {
				objects = modifiedSince(objects, cp.Since)
			}
			if len(objects) > 0 {
				peers, err := s.mgr.healthyPeers(ctx, localID)
				if err != nil || len(peers) == 0 {
					logrus.WithError(err).Warn("AntiEntropyScrubber: no healthy peers, aborting cycle")
					return fmt.Errorf("no healthy peers")
				}
				s.processBatch(ctx, client, peers, localID, bp, objects, cp, perObjectDelay)
			}

			marker = result.NextMarker
			cp.LastKey = marker
			s.publishCheckpoint(cp)
			s.saveCheckpoint(ctx, cp)
			s.persistRunProgress(ctx, cp)

			if !result.IsTruncated {
				break
			}
		}

		cp.BucketsScanned++
		cp.LastKey = ""
		s.publishCheckpoint(cp)
		s.saveCheckpoint(ctx, cp)
	}
	return nil
}

// replayDeletes sends node the deletes recorded here since the given time. A
// version delete names one version and is always sent. A delete of a whole key
// is sent only while the key is still deleted here and node's copy was written
// before the second of the delete — the rule the scrubber applies to deletes —
// so a key the node wrote after the delete, during a partition, is kept.
func (s *AntiEntropyScrubber) replayDeletes(ctx context.Context, client *ProxyClient, node *Node, localID string, since time.Time) error {
	versions, keys, err := s.deletionsSince(ctx, since)
	if err != nil {
		return err
	}
	var errs error
	for _, v := range versions {
		errs = errors.Join(errs, sendHADelete(ctx, client, node, localID, v.bucket, v.key, v.versionID, "", time.Unix(v.deletedAt, 0)))
	}
	batch := s.cycleBatchSize(ctx)
	for bucketPath, deletes := range keys {
		for start := 0; start < len(deletes); start += batch {
			errs = errors.Join(errs, s.replayKeyDeletes(ctx, client, node, localID, bucketPath, deletes[start:min(start+batch, len(deletes))]))
		}
	}
	return errs
}

// keyDelete is a delete of a whole key recorded here.
type keyDelete struct {
	key       string
	deletedAt int64
}

// versionDelete is a delete of one version recorded here.
type versionDelete struct {
	bucket, key, versionID string
	deletedAt              int64
}

// deletionsSince reads the deletes of objects recorded here since the given
// time: those of one version, and those of a whole key by bucket.
func (s *AntiEntropyScrubber) deletionsSince(ctx context.Context, since time.Time) ([]versionDelete, map[string][]keyDelete, error) {
	rows, err := s.mgr.db.QueryContext(ctx, `
		SELECT entity_type, entity_id, deleted_at FROM cluster_deletion_log
		WHERE entity_type IN (?, ?) AND deleted_at >= ?`,
		EntityTypeObject, EntityTypeObjectVersion, since.Unix())
	if err != nil {
		return nil, nil, fmt.Errorf("read deletion log: %w", err)
	}
	defer rows.Close()
	var versions []versionDelete
	keys := make(map[string][]keyDelete)
	for rows.Next() {
		var entityType, entityID string
		var deletedAt int64
		if err := rows.Scan(&entityType, &entityID, &deletedAt); err != nil {
			return nil, nil, fmt.Errorf("read deletion log: %w", err)
		}
		if entityType == EntityTypeObjectVersion {
			if b, k, v, ok := DecodeObjectVersionTombstoneID(entityID); ok {
				versions = append(versions, versionDelete{b, k, v, deletedAt})
			}
		} else if b, k, ok := DecodeObjectTombstoneID(entityID); ok {
			keys[b] = append(keys[b], keyDelete{k, deletedAt})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("read deletion log: %w", err)
	}
	return versions, keys, nil
}

// replayKeyDeletes sends node the deletes of keys of bucketPath that its copy
// predates, while the key is still deleted here.
func (s *AntiEntropyScrubber) replayKeyDeletes(ctx context.Context, client *ProxyClient, node *Node, localID, bucketPath string, deletes []keyDelete) error {
	there, err := peerCopies(ctx, client, node, localID, bucketPath, deletes)
	if err != nil {
		return err
	}
	var errs error
	for _, d := range deletes {
		e, ok := there[d.key]
		if !ok || !e.Found || e.LastModified >= d.deletedAt {
			continue
		}
		marker, markedAt, live, err := s.deletedHere(ctx, bucketPath, d.key)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		if !live {
			errs = errors.Join(errs, sendHADelete(ctx, client, node, localID, bucketPath, d.key, "", marker, markedAt))
		}
	}
	return errs
}

// peerCopies is what node holds of the keys of deletes, by key.
func peerCopies(ctx context.Context, client *ProxyClient, node *Node, localID, bucketPath string, deletes []keyDelete) (map[string]ChecksumEntry, error) {
	names := make([]string, len(deletes))
	for i, d := range deletes {
		names[i] = d.key
	}
	entries, _, err := fetchPeerChecksums(ctx, client, node, localID, bucketPath, names, false)
	if err != nil {
		return nil, err
	}
	there := make(map[string]ChecksumEntry, len(entries))
	for _, e := range entries {
		there[e.Key] = e
	}
	return there, nil
}

// deletedHere reports whether key is live on this node and, when it is not and
// the bucket keeps versions, the delete marker that hides it and its time.
func (s *AntiEntropyScrubber) deletedHere(ctx context.Context, bucketPath, key string) (marker string, markedAt time.Time, live bool, err error) {
	if _, err := s.objMgr.GetObjectMetadata(ctx, bucketPath, key); err == nil {
		return "", time.Time{}, true, nil
	} else if !errors.Is(err, object.ErrObjectNotFound) {
		return "", time.Time{}, false, err
	}
	versions, err := s.objMgr.GetObjectVersions(ctx, bucketPath, key)
	if err != nil && !errors.Is(err, object.ErrObjectNotFound) {
		return "", time.Time{}, false, err
	}
	for _, v := range versions {
		if v.IsLatest && v.IsDeleteMarker {
			return v.VersionID, v.LastModified, false, nil
		}
	}
	return "", time.Time{}, false, nil
}

// modifiedSince keeps the objects modified at or after the unix time since.
func modifiedSince(objects []object.Object, since int64) []object.Object {
	kept := make([]object.Object, 0, len(objects))
	for _, o := range objects {
		if o.LastModified.Unix() >= since {
			kept = append(kept, o)
		}
	}
	return kept
}

// processBatch compares one page of local objects against every peer and
// reconciles divergences.  Errors against individual peers/objects are logged
// but do not abort the cycle.
func (s *AntiEntropyScrubber) processBatch(
	ctx context.Context,
	client *ProxyClient,
	peers []*Node,
	localID, bucketPath string,
	localObjects []object.Object,
	cp *ScrubCheckpoint,
	perObjectDelay time.Duration,
) {
	keys, localByKey := objectsByKey(localObjects)
	for _, peer := range peers {
		if ctx.Err() != nil {
			return
		}
		entries, listed, err := fetchPeerChecksums(ctx, client, peer, localID, bucketPath, keys, true)
		if err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{
				"peer": peer.ID, "bucket": bucketPath,
			}).Warn("AntiEntropyScrubber: checksum-batch failed, skipping peer for this batch")
			cp.Unreconciled += int64(len(keys))
			continue
		}

		peerByKey := make(map[string]*ChecksumEntry, len(entries))
		for i := range entries {
			peerByKey[entries[i].Key] = &entries[i]
		}
		t := scrubTarget{client: client, peer: peer, localID: localID, bucketPath: bucketPath}
		for _, key := range keys {
			if ctx.Err() != nil {
				return
			}
			s.compareKey(ctx, t, key, localByKey[key], peerByKey[key], listed, cp)
			s.publishCheckpoint(cp)
			pause(ctx, perObjectDelay)
		}
	}
}

// objectsByKey lists the keys of objects, in order, and finds each object by
// its key.
func objectsByKey(objects []object.Object) ([]string, map[string]*object.Object) {
	keys := make([]string, 0, len(objects))
	byKey := make(map[string]*object.Object, len(objects))
	for i := range objects {
		keys = append(keys, objects[i].Key)
		byKey[objects[i].Key] = &objects[i]
	}
	return keys, byKey
}

// pause waits d, or until ctx ends.
func pause(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// scrubTarget is the peer one bucket is compared with.
type scrubTarget struct {
	client     *ProxyClient
	peer       *Node
	localID    string
	bucketPath string
}

// repairPlan is what a peer lacks of one key, or holds older, and how it is
// set right.
type repairPlan struct {
	divergence divergenceKind
	action     reconcileAction
	// The versions and delete markers held here that the peer lacks, the data
	// it is to hold and lacks, and the entries it holds older.
	missing, lost, behind []object.ObjectVersion
	// unlisted reports that the key's versions could not be listed.
	unlisted bool
}

func (p repairPlan) diverges() bool {
	return p.divergence != divNone || len(p.missing) > 0 || len(p.lost) > 0 || len(p.behind) > 0 || p.unlisted
}

// compareKey compares key with the peer's entry and sets right what differs.
func (s *AntiEntropyScrubber) compareKey(ctx context.Context, t scrubTarget, key string, local *object.Object, peerEntry *ChecksumEntry, listed bool, cp *ScrubCheckpoint) {
	cp.ObjectsCompared++
	var deletedAt int64
	if peerEntry == nil || !peerEntry.Found {
		// A key whose deletion cannot be told is left for the next round:
		// neither copied back nor removed.
		var err error
		if deletedAt, err = DeletedAt(ctx, s.mgr.db, EntityTypeObject, ObjectTombstoneID(t.bucketPath, key)); err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{"bucket": t.bucketPath, "key": key}).
				Warn("AntiEntropyScrubber: deletion check failed, key left for the next round")
			cp.Unreconciled++
			return
		}
	}
	plan := s.planRepair(ctx, t, key, local, peerEntry, listed, deletedAt)
	if !plan.diverges() {
		return
	}
	cp.DivergencesFound++
	if s.repair(ctx, t, key, local, peerEntry, plan) {
		cp.DivergencesFixed++
	} else {
		cp.Unreconciled++
	}
}

// planRepair finds what the peer lacks of key, or holds older.
func (s *AntiEntropyScrubber) planRepair(ctx context.Context, t scrubTarget, key string, local *object.Object, peerEntry *ChecksumEntry, listed bool, deletedAt int64) repairPlan {
	var p repairPlan
	p.divergence, p.action = classifyDivergence(local, peerEntry, deletedAt)
	// The versions and delete markers held here that the peer lacks are sent
	// to it, and the data it is to hold and lacks; the peer sends those it
	// holds alone.
	if listed {
		var err error
		if p.missing, p.lost, p.behind, err = s.versionsToSend(ctx, t.bucketPath, key, t.localID, t.peer.ID, peerEntry); err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{
				"bucket": t.bucketPath, "key": key,
			}).Warn("AntiEntropyScrubber: cannot list the versions of a key")
			p.unlisted = true
		}
	}
	// The current version, when the peer lacks it, goes with them.
	if p.action == actPushToPeer && slices.ContainsFunc(p.missing, func(v object.ObjectVersion) bool { return v.VersionID == local.VersionID }) {
		p.action = actNone
	}
	if local.VersionID == "" {
		p.addCurrent(local, peerEntry, t, listed)
	}
	// A shard a peer lacks is made again by one node only: the first of the
	// write's other holders in service.
	p.lost = slices.DeleteFunc(p.lost, func(v object.ObjectVersion) bool {
		return isSharded(v) && !s.rebuildsFor(ctx, v, t.peer.ID, t.localID)
	})
	return p
}

// addCurrent adds what the peer lacks of the current object without a
// version, local: when the peer holds the same, the data it is to hold or the
// newer locations; when it is pushed to the peer cut in shards, the shard the
// peer is to hold, made for it, as the push sends the entry alone.
func (p *repairPlan) addCurrent(local *object.Object, peerEntry *ChecksumEntry, t scrubTarget, listed bool) {
	current := object.ObjectVersion{Object: *local}
	switch {
	case listed && p.divergence == divNone: // the peer holds the key
		if lacksCurrentData(local, peerEntry, t.localID, t.peer.ID) {
			p.lost = append(p.lost, current)
		} else if holdsOlderLocations(local, peerEntry) {
			// A node that was away missed their change.
			p.behind = append(p.behind, current)
		}
	case p.action == actPushToPeer && isSharded(current) && slices.Contains(local.Locations, t.peer.ID):
		p.lost = append(p.lost, current)
	}
}

// lacksCurrentData reports that the peer, holding the current object, lacks
// the data it is to hold.
func lacksCurrentData(local *object.Object, peer *ChecksumEntry, localID, peerID string) bool {
	return !peer.HoldsCurrent && slices.Contains(local.Locations, peerID) && slices.Contains(local.Locations, localID)
}

// holdsOlderLocations reports that the peer, holding the current object,
// holds it with older locations.
func holdsOlderLocations(local *object.Object, peer *ChecksumEntry) bool {
	return local.LocationsGen > peer.LocationsGen
}

// repair sends the peer what plan finds it lacks, and reports whether all of
// it went.
func (s *AntiEntropyScrubber) repair(ctx context.Context, t scrubTarget, key string, local *object.Object, peerEntry *ChecksumEntry, plan repairPlan) bool {
	fixed := !plan.unlisted
	if plan.action != actNone {
		fixed = s.applyAction(ctx, t.client, t.peer, t.localID, t.bucketPath, key, local, peerEntry, plan.action) && fixed
	}
	fields := logrus.Fields{"peer": t.peer.ID, "bucket": t.bucketPath, "key": key}
	if _, err := sendVersions(ctx, t.client, s.objMgr, t.peer, t.localID, t.bucketPath, key, plan.missing, peerEntry); err != nil {
		logrus.WithError(err).WithFields(fields).Warn("AntiEntropyScrubber: versions not sent")
		fixed = false
	}
	for _, v := range plan.lost {
		if !s.sendLost(ctx, t, key, v, fields) {
			fixed = false
		}
	}
	for _, v := range plan.behind {
		if err := sendEntryOf(ctx, t.client, s.objMgr, t.peer, t.localID, t.bucketPath, key, v.VersionID); err != nil {
			logrus.WithError(err).WithFields(fields).Warn("AntiEntropyScrubber: newer locations not sent")
			fixed = false
		}
	}
	return fixed
}

// sendLost sends the peer data of v it is to hold and lacks: its shard, made
// again, or its data.
func (s *AntiEntropyScrubber) sendLost(ctx context.Context, t scrubTarget, key string, v object.ObjectVersion, fields logrus.Fields) bool {
	if isSharded(v) {
		if err := s.rebuildShardFor(ctx, t.client, t.peer, t.localID, v); err != nil {
			logrus.WithError(err).WithFields(fields).Warn("AntiEntropyScrubber: a shard was not made again for a node that is to hold it")
			return false
		}
		return true
	}
	if err := sendObjectVersion(ctx, t.client, s.objMgr, t.peer, t.localID, t.bucketPath, key, v.VersionID); err != nil {
		logrus.WithError(err).WithFields(fields).Warn("AntiEntropyScrubber: data not sent to a node that is to hold it")
		return false
	}
	return true
}

// ChecksumEntry is the per-key payload returned by /api/internal/cluster/ha/checksum-batch.
type ChecksumEntry struct {
	Key          string `json:"key"`
	Found        bool   `json:"found"`
	ETag         string `json:"etag,omitempty"`
	Size         int64  `json:"size,omitempty"`
	LastModified int64  `json:"last_modified,omitempty"` // unix seconds
	// WrittenAt is when the write was made (unix nanoseconds), when known.
	WrittenAt int64 `json:"written_at,omitempty"`
	// Versions are the IDs of the key's versions and delete markers, when
	// the request asks for them; Held, those whose data the node holds.
	Versions []string `json:"versions,omitempty"`
	Held     []string `json:"held,omitempty"`
	// Gens are the numbers of the locations of the versions, those above 0.
	Gens map[string]int64 `json:"gens,omitempty"`
	// Locations are the nodes the current object's entry names, LocationsGen
	// the number of their change; HoldsCurrent, whether the node holds its
	// data. Given with the versions.
	LocationsGen int64    `json:"locations_gen,omitempty"`
	Locations    []string `json:"locations,omitempty"`
	HoldsCurrent bool     `json:"holds_current,omitempty"`
	// Sharded reports that the current object's data is cut in shards.
	Sharded bool `json:"sharded,omitempty"`
}

type divergenceKind int

const (
	divNone divergenceKind = iota
	divPeerMissing
	divLocalNewer
	divPeerNewer
	divTieDifferentETag // same last_modified, different ETag — log only
)

type reconcileAction int

const (
	actNone reconcileAction = iota
	actPushToPeer
	actPullFromPeer
	actDeleteLocal
)

// classifyDivergence applies the LWW rules.  multipart objects (ETag has a
// "-N" suffix) skip checksum compare and rely on existence + size + 1s
// last_modified tolerance.
// deletedAt is when the cluster recorded a delete for this key, or 0 if it
// never did. Without it "the peer does not have it" and "the peer deleted it"
// are the same observation, and the scrubber resurrects deleted objects. A
// copy written in the second of the delete or later is kept.
func classifyDivergence(local *object.Object, peer *ChecksumEntry, deletedAt int64) (divergenceKind, reconcileAction) {
	if local == nil {
		return divNone, actNone
	}
	if peer == nil || !peer.Found {
		if deletedAt > 0 && local.LastModified.Unix() < deletedAt {
			return divPeerMissing, actDeleteLocal
		}
		return divPeerMissing, actPushToPeer
	}

	multipart := metadata.IsMultipartETag(local.ETag) || metadata.IsMultipartETag(peer.ETag)

	if multipart {
		// Existence + size + ~1s mtime tolerance.
		if local.Size != peer.Size || abs64(local.LastModified.Unix()-peer.LastModified) > 1 {
			return lwwClassify(local, peer)
		}
		return divNone, actNone
	}

	if local.ETag == peer.ETag {
		return divNone, actNone
	}
	return lwwClassify(local, peer)
}

func lwwClassify(local *object.Object, peer *ChecksumEntry) (divergenceKind, reconcileAction) {
	switch compareWrites(local.LastModified.Unix(), local.WrittenAt, peer.LastModified, peer.WrittenAt) {
	case 1:
		return divLocalNewer, actPushToPeer
	case -1:
		return divPeerNewer, actPullFromPeer
	}
	if local.ETag < peer.ETag {
		return divTieDifferentETag, actPullFromPeer
	}
	return divTieDifferentETag, actPushToPeer
}

// compareWrites orders two writes of an object: by second, then within one
// second by the time each was written, when both carry it. It is 0 when they
// cannot be told apart.
func compareWrites(aSec, aWritten, bSec, bWritten int64) int {
	return object.CompareWrites(aSec, aWritten, bSec, bWritten)
}

func abs64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

// applyAction performs the reconciliation push or pull.  Returns true on
// success so the caller can increment divergences_fixed.
func (s *AntiEntropyScrubber) applyAction(
	ctx context.Context,
	client *ProxyClient,
	peer *Node,
	localID, bucketPath, key string,
	local *object.Object,
	peerEntry *ChecksumEntry,
	action reconcileAction,
) bool {
	switch action {
	case actPushToPeer:
		if _, err := sendCopy(ctx, client, s.objMgr, peer, localID, bucketPath, key, object.ObjectVersion{Object: *local}, peerEntry); err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{
				"peer": peer.ID, "bucket": bucketPath, "key": key,
			}).Warn("AntiEntropyScrubber: push failed")
			return false
		}
		logrus.WithFields(logrus.Fields{
			"peer": peer.ID, "bucket": bucketPath, "key": key,
		}).Info("AntiEntropyScrubber: pushed local copy to peer")
		return true

	case actPullFromPeer:
		pull := s.pullObjectFromPeer
		if peerEntry != nil && len(peerEntry.Locations) > 0 && (peerEntry.Sharded || !slices.Contains(peerEntry.Locations, localID)) {
			pull = s.pullEntryFromPeer
		}
		if err := pull(ctx, client, peer, localID, bucketPath, key); err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{
				"peer": peer.ID, "bucket": bucketPath, "key": key,
			}).Warn("AntiEntropyScrubber: pull failed")
			return false
		}
		logrus.WithFields(logrus.Fields{
			"peer": peer.ID, "bucket": bucketPath, "key": key,
		}).Info("AntiEntropyScrubber: pulled newer copy from peer")
		return true

	case actDeleteLocal:
		if _, err := s.objMgr.DeleteObject(ctx, bucketPath, key, false); err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{
				"peer": peer.ID, "bucket": bucketPath, "key": key,
			}).Warn("AntiEntropyScrubber: local delete failed")
			return false
		}
		logrus.WithFields(logrus.Fields{
			"peer": peer.ID, "bucket": bucketPath, "key": key,
		}).Info("AntiEntropyScrubber: removed a local copy the cluster had deleted")
		return true

	default:
		// actNone — should not occur in practice (all divergence kinds resolve to an action).
		logrus.WithFields(logrus.Fields{
			"peer": peer.ID, "bucket": bucketPath, "key": key,
			"local_etag": local.ETag, "local_mtime": local.LastModified.Unix(),
		}).Warn("AntiEntropyScrubber: divergence with no reconcile action (programming error)")
		return false
	}
}

// fetchPeerChecksums calls POST /api/internal/cluster/ha/checksum-batch on the
// peer. With versions it asks for the IDs of each key's versions too; listed
// reports whether the peer gave them.
func fetchPeerChecksums(
	ctx context.Context,
	client *ProxyClient,
	peer *Node,
	localID, bucketPath string,
	keys []string,
	versions bool,
) (entries []ChecksumEntry, listed bool, err error) {
	body, err := json.Marshal(ChecksumRequest{Bucket: bucketPath, Keys: keys, Versions: versions})
	if err != nil {
		return nil, false, err
	}

	url := fmt.Sprintf("%s/api/internal/cluster/ha/checksum-batch", peer.Endpoint)
	req, err := client.CreateAuthenticatedRequest(ctx, "POST", url, bytes.NewReader(body), localID, peer.NodeToken)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.DoAuthenticatedRequest(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return nil, false, fmt.Errorf("checksum-batch %d: %s", resp.StatusCode, string(b))
	}

	var out ChecksumResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, false, fmt.Errorf("decode response: %w", err)
	}
	return out.Entries, out.Versions, nil
}

// ChecksumRequest asks a peer for the state of keys of a bucket.
type ChecksumRequest struct {
	Bucket   string   `json:"bucket"`
	Keys     []string `json:"keys"`
	Versions bool     `json:"versions,omitempty"`
}

// ChecksumResponse is a peer's answer; Versions reports whether its entries
// list the keys' versions.
type ChecksumResponse struct {
	Entries  []ChecksumEntry `json:"entries"`
	Versions bool            `json:"versions,omitempty"`
}

// versionsToSend sorts the versions and delete markers of key held here
// against the peer's entry, oldest first: those it lacks, and those whose data
// both this node and the peer are to hold and the peer does not.
func (s *AntiEntropyScrubber) versionsToSend(ctx context.Context, bucketPath, key, localID, peerID string, peer *ChecksumEntry) (missing, lost, behind []object.ObjectVersion, err error) {
	versions, err := keyVersions(ctx, s.objMgr, bucketPath, key)
	if err != nil {
		return nil, nil, nil, err
	}
	there, held := make(map[string]bool), make(map[string]bool)
	if peer != nil {
		for _, id := range peer.Versions {
			there[id] = true
		}
		for _, id := range peer.Held {
			held[id] = true
		}
	}
	for _, v := range versions {
		switch {
		case !there[v.VersionID]:
			missing = append(missing, v)
			// A shard it is to hold is made for it after its entry.
			if !v.IsDeleteMarker && isSharded(v) && slices.Contains(v.Locations, peerID) {
				lost = append(lost, v)
			}
		case !v.IsDeleteMarker && !held[v.VersionID] &&
			slices.Contains(v.Locations, peerID) && slices.Contains(v.Locations, localID):
			lost = append(lost, v)
		case !v.IsDeleteMarker && v.LocationsGen > peer.Gens[v.VersionID]:
			behind = append(behind, v)
		}
	}
	return missing, lost, behind, nil
}

// rebuildsFor reports whether this node makes again the shard peer lacks of
// write v: the first of the write's other holders in service does.
func (s *AntiEntropyScrubber) rebuildsFor(ctx context.Context, v object.ObjectVersion, peerID, localID string) bool {
	for _, id := range slices.Sorted(slices.Values(v.Locations)) {
		if id == peerID {
			continue
		}
		if id == localID {
			return true
		}
		if n, err := s.mgr.GetNode(ctx, id); err == nil && n.InService() {
			return false
		}
	}
	return false
}

// rebuildShardFor makes again from the other shards the shard of write v that
// peer is to hold, and stores it there.
func (s *AntiEntropyScrubber) rebuildShardFor(ctx context.Context, client *ProxyClient, peer *Node, localID string, v object.ObjectVersion) error {
	ha, ok := s.objMgr.(*HAObjectManager)
	if !ok {
		return fmt.Errorf("this node keeps no shards")
	}
	index := slices.Index(v.Locations, peer.ID)
	errs := ha.rebuildShards(ctx, client, &v.Object, map[int]*Node{index: peer}, v.LocationsGen, localID)
	return errs[index]
}

// pullObjectFromPeer fetches the peer's copy and stores it locally as a
// replica write (suppresses re-fanout via WithHAReplicaContext).
func (s *AntiEntropyScrubber) pullObjectFromPeer(
	ctx context.Context,
	client *ProxyClient,
	peer *Node,
	localID, bucketPath, key string,
) error {
	url := fmt.Sprintf("%s/api/internal/cluster/ha/objects/%s?bucket=%s", peer.Endpoint, escapeHAObjectKey(key), urlEscapeBucket(bucketPath))
	req, err := client.CreateAuthenticatedRequest(ctx, "GET", url, nil, localID, peer.NodeToken)
	if err != nil {
		return err
	}
	resp, err := client.DoAuthenticatedRequest(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		logrus.WithFields(logrus.Fields{
			"peer": peer.ID, "bucket": bucketPath, "key": key,
		}).Info("AntiEntropyScrubber: object absent on peer during pull — divergence resolved remotely")
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("GET object returned %d: %s", resp.StatusCode, string(b))
	}
	written, _ := HALastModifiedFromHeader(resp.Header)
	if deleted, err := VersionDeleted(ctx, s.mgr.db, bucketPath, key, resp.Header.Get(HAObjectVersionHeader), written); err != nil || deleted {
		return err
	}

	_, err = s.objMgr.PutObject(ReplicaWriteContext(ctx, resp.Header), bucketPath, key, resp.Body, resp.Header.Clone())
	return err
}

// pullEntryFromPeer takes the peer's entry of key's current object, whose
// data this node is not to hold.
func (s *AntiEntropyScrubber) pullEntryFromPeer(
	ctx context.Context,
	client *ProxyClient,
	peer *Node,
	localID, bucketPath, key string,
) error {
	entry, err := entryOn(ctx, client, peer, localID, bucketPath, key, "")
	if err != nil || entry == nil {
		return err
	}
	if deleted, err := CopyDeleted(ctx, s.mgr.db, bucketPath, key, entry.VersionID, entry.LastModified); err != nil || deleted {
		return err
	}
	writer, ok := ReplicaWriter(s.objMgr)
	if !ok {
		return fmt.Errorf("this node keeps no entries")
	}
	entry.Bucket, entry.Key = bucketPath, key
	return writer.PutReplicaMetadata(WithHAReplicaContext(ctx), entry)
}

// urlEscapeBucket escapes only `?` and `&` and `#` so the bucket query value
// survives bucket paths that contain a literal `/` (tenant/bucket form).
func urlEscapeBucket(b string) string {
	r := strings.NewReplacer("?", "%3F", "&", "%26", "#", "%23", " ", "%20")
	return r.Replace(b)
}

// ---------------------------------------------------------------------------
// Helpers: config, checkpoint persistence
// ---------------------------------------------------------------------------

func (s *AntiEntropyScrubber) scrubEnabled(ctx context.Context) bool {
	v, err := GetGlobalConfig(ctx, s.mgr.db, "ha.scrub_enabled")
	if err != nil {
		return true
	}
	return v == "true"
}

func (s *AntiEntropyScrubber) cycleInterval(ctx context.Context) time.Duration {
	v, err := GetGlobalConfig(ctx, s.mgr.db, "ha.scrub_interval_hours")
	if err != nil {
		return time.Duration(defaultScrubIntervalHours) * time.Hour
	}
	hours, err := strconv.Atoi(v)
	if err != nil || hours <= 0 {
		return time.Duration(defaultScrubIntervalHours) * time.Hour
	}
	return time.Duration(hours) * time.Hour
}

func (s *AntiEntropyScrubber) cycleRateLimit(ctx context.Context) int {
	v, err := GetGlobalConfig(ctx, s.mgr.db, "ha.scrub_rate_limit")
	if err != nil {
		return defaultScrubRateLimit
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return defaultScrubRateLimit
	}
	return n
}

func (s *AntiEntropyScrubber) cycleBatchSize(ctx context.Context) int {
	v, err := GetGlobalConfig(ctx, s.mgr.db, "ha.scrub_batch_size")
	if err != nil {
		return defaultScrubBatchSize
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return defaultScrubBatchSize
	}
	return n
}

func (s *AntiEntropyScrubber) loadCheckpoint(ctx context.Context) *ScrubCheckpoint {
	if s.rawKV == nil {
		return nil
	}
	data, err := s.rawKV.GetRaw(ctx, scrubCheckpointKey)
	if err != nil || len(data) == 0 {
		return nil
	}
	var cp ScrubCheckpoint
	if err := json.Unmarshal(data, &cp); err != nil {
		return nil
	}
	return &cp
}

func (s *AntiEntropyScrubber) saveCheckpoint(ctx context.Context, cp *ScrubCheckpoint) {
	if s.rawKV == nil || cp == nil {
		return
	}
	data, err := json.Marshal(cp)
	if err != nil {
		return
	}
	_ = s.rawKV.PutRaw(ctx, scrubCheckpointKey, data)
}

func (s *AntiEntropyScrubber) deleteCheckpoint(ctx context.Context) {
	if s.rawKV == nil {
		return
	}
	_ = s.rawKV.DeleteRaw(ctx, scrubCheckpointKey)
}

func (s *AntiEntropyScrubber) persistRunProgress(ctx context.Context, cp *ScrubCheckpoint) {
	s.mgr.db.ExecContext(ctx, //nolint:errcheck
		`UPDATE ha_scrub_runs SET buckets_scanned=?, objects_compared=?,
		        divergences_found=?, divergences_fixed=? WHERE id=?`,
		cp.BucketsScanned, cp.ObjectsCompared, cp.DivergencesFound, cp.DivergencesFixed, cp.RunID)
}

func (s *AntiEntropyScrubber) pruneRuns(ctx context.Context) {
	s.mgr.db.ExecContext(ctx, //nolint:errcheck
		`DELETE FROM ha_scrub_runs WHERE id NOT IN (
			SELECT id FROM ha_scrub_runs ORDER BY id DESC LIMIT ?
		)`, scrubRunsKeepRecent)
}

func safeIndex(s []string, i int) string {
	if i < 0 || i >= len(s) {
		return ""
	}
	return s[i]
}
