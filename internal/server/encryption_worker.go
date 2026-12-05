package server

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/maxiofs/maxiofs/internal/object"
	"net/http"
	"slices"
	"time"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/sirupsen/logrus"
)

// Background encryption worker: converts pre-existing plaintext objects

const (
	encWorkerStateKey = "encryption_worker:state"

	encWorkerInitialDelay = 2 * time.Minute
	encWorkerRescanEvery  = 24 * time.Hour
	encWorkerPageSize     = 200
	encWorkerLoadWait     = 30 * time.Second
	encWorkerMaxCPU       = 60.0 // percent
	encWorkerMaxMemory    = 85.0 // percent
)

// encryptionWorkerState is the persisted progress/checkpoint of the worker.
type encryptionWorkerState struct {
	Status        string `json:"status"` // idle | running | waiting_load | done
	CurrentBucket string `json:"currentBucket,omitempty"`
	Marker        string `json:"marker,omitempty"`
	BucketsDone   int    `json:"bucketsDone"`
	BucketsTotal  int    `json:"bucketsTotal"`
	Converted     int64  `json:"converted"`
	Skipped       int64  `json:"skipped"`
	Failed        int64  `json:"failed"`
	LastRunStart  int64  `json:"lastRunStart,omitempty"`
	LastRunEnd    int64  `json:"lastRunEnd,omitempty"`
	LastError     string `json:"lastError,omitempty"`
	UpdatedAt     int64  `json:"updatedAt"`
}

// objectEncryptor is the object-manager capability the worker needs. The HA
// wrapper promotes it through embedding, so the conversion always runs on the
// local node without cluster fanout (each node converts its own replicas).
type objectEncryptor interface {
	EncryptExistingObject(ctx context.Context, bucket, key string) (converted, skipped int, err error)
}

// startEncryptionWorker launches the background conversion goroutine. The
// first pass starts shortly after boot (so startup isn't burdened); after a
// completed pass it re-scans daily to catch strays.
func (s *Server) startEncryptionWorker(ctx context.Context) {
	if _, ok := s.objectManager.(objectEncryptor); !ok {
		logrus.Warn("Encryption worker: object manager does not support conversion, worker disabled")
		return
	}
	workerCtx, cancel := context.WithCancel(ctx)
	s.encWorkerMu.Lock()
	if s.encWorkersClosed || s.encWorkerCancel != nil {
		s.encWorkerMu.Unlock()
		cancel()
		return
	}
	s.encWorkerCancel = cancel
	s.encWorkerMu.Unlock()
	if !s.goEncryptionWorker("encryption periodic worker", func() {
		select {
		case <-workerCtx.Done():
			return
		case <-time.After(encWorkerInitialDelay):
		}
		s.runEncryptionPass(workerCtx)

		ticker := time.NewTicker(encWorkerRescanEvery)
		defer ticker.Stop()
		for {
			select {
			case <-workerCtx.Done():
				return
			case <-ticker.C:
				s.runEncryptionPass(workerCtx)
			}
		}
	}) {
		cancel()
	}
}

func (s *Server) startEncryptionPass(ctx context.Context) bool {
	if _, ok := s.objectManager.(objectEncryptor); !ok {
		logrus.Warn("Encryption worker: object manager does not support conversion, worker disabled")
		return false
	}
	if !s.encWorkerRunning.CompareAndSwap(false, true) {
		return false
	}
	if !s.goEncryptionWorker("encryption pass", func() {
		defer s.encWorkerRunning.Store(false)
		s.runTask(ctx, "encryption", func() error { return s.encryptionPass(ctx) })
	}) {
		s.encWorkerRunning.Store(false)
		return false
	}
	return true
}

// runEncryptionPass walks every bucket and converts plaintext objects.
func (s *Server) runEncryptionPass(ctx context.Context) {
	// Single-flight guard.
	if !s.encWorkerRunning.CompareAndSwap(false, true) {
		return
	}
	defer s.encWorkerRunning.Store(false)

	s.runTask(ctx, "encryption", func() error { return s.encryptionPass(ctx) })
}

// encryptionPass runs a pass and returns the last error it recorded.
func (s *Server) encryptionPass(ctx context.Context) error {
	s.runEncryptionPassLocked(ctx)
	if state := s.loadEncryptionWorkerState(ctx); state.LastError != "" {
		return errors.New(state.LastError)
	}
	return nil
}

func (s *Server) runEncryptionPassLocked(ctx context.Context) {
	encryptor := s.objectManager.(objectEncryptor)
	state, resumeBucket, resumeMarker := s.encryptionPassState(ctx)
	allBuckets, err := s.metadataStore.ListBuckets(ctx, "")
	if err != nil {
		logrus.WithError(err).Error("Encryption worker: failed to list buckets")
		state.Status = "idle"
		state.LastError = err.Error()
		s.saveEncryptionWorkerState(ctx, state)
		return
	}
	state.BucketsTotal = len(allBuckets)
	s.saveEncryptionWorkerState(ctx, state)
	if resumeBucket != "" && !slices.ContainsFunc(allBuckets, func(b *metadata.BucketMetadata) bool {
		return buildBucketPath(b.TenantID, b.Name) == resumeBucket
	}) {
		logrus.WithField("bucket", resumeBucket).
			Warn("Encryption worker: checkpoint bucket no longer exists — restarting a full pass")
		resumeBucket, resumeMarker = "", ""
	}

	logrus.WithField("buckets", len(allBuckets)).Info("Encryption worker: pass started")
	started := time.Now()
	skipUntilResume := resumeBucket != ""
	for i, bkt := range allBuckets {
		if ctx.Err() != nil {
			s.saveEncryptionWorkerState(ctx, state)
			return
		}
		bucketPath := buildBucketPath(bkt.TenantID, bkt.Name)
		if skipUntilResume {
			if bucketPath != resumeBucket {
				state.BucketsDone = i + 1
				continue
			}
			skipUntilResume = false
		}
		state.CurrentBucket = bucketPath
		marker := ""
		if bucketPath == resumeBucket {
			marker = resumeMarker
		}
		if !s.encryptBucket(ctx, encryptor, state, bucketPath, marker) {
			return
		}
		state.BucketsDone = i + 1
		state.Marker = ""
		s.saveEncryptionWorkerState(ctx, state)
	}

	state.Status = "done"
	state.CurrentBucket = ""
	state.Marker = ""
	state.LastRunEnd = time.Now().Unix()
	s.saveEncryptionWorkerState(ctx, state)
	logrus.WithFields(logrus.Fields{
		"duration":  time.Since(started).String(),
		"converted": state.Converted,
		"skipped":   state.Skipped,
		"failed":    state.Failed,
	}).Info("Encryption worker: pass complete")
}

// encryptionPassState is the state a pass starts from: the checkpoint of a
// pass a restart interrupted, to resume, or a new pass.
func (s *Server) encryptionPassState(ctx context.Context) (state *encryptionWorkerState, resumeBucket, resumeMarker string) {
	state = s.loadEncryptionWorkerState(ctx)
	if state.Status == "running" || state.Status == "waiting_load" {
		resumeBucket, resumeMarker = state.CurrentBucket, state.Marker
		logrus.WithFields(logrus.Fields{"bucket": resumeBucket, "marker": resumeMarker}).
			Info("Encryption worker: resuming interrupted pass")
	} else {
		state = &encryptionWorkerState{LastRunStart: time.Now().Unix()}
	}
	state.Status = "running"
	state.LastError = ""
	return state, resumeBucket, resumeMarker
}

// encryptBucket converts a bucket's plaintext objects page by page from
// marker, checkpointing after each page and backing off while the node is
// busy. It reports false when the pass is to stop.
func (s *Server) encryptBucket(ctx context.Context, encryptor objectEncryptor, state *encryptionWorkerState, bucketPath, marker string) bool {
	for {
		if !s.waitForLowLoad(ctx, state) {
			return false
		}
		result, err := s.objectManager.ListObjects(ctx, bucketPath, "", "", marker, encWorkerPageSize)
		if err != nil {
			logrus.WithError(err).WithField("bucket", bucketPath).
				Error("Encryption worker: failed to list objects")
			state.LastError = err.Error()
			return true
		}
		if !s.encryptPage(ctx, encryptor, state, bucketPath, result.Objects) {
			return false
		}
		state.Marker = result.NextMarker
		s.saveEncryptionWorkerState(ctx, state)
		if !result.IsTruncated || result.NextMarker == "" {
			return true
		}
		marker = result.NextMarker
	}
}

// encryptPage converts the objects of a page, gently paced as the scrubber
// is. It reports false when the pass is to stop.
func (s *Server) encryptPage(ctx context.Context, encryptor objectEncryptor, state *encryptionWorkerState, bucketPath string, objects []object.Object) bool {
	for _, obj := range objects {
		if ctx.Err() != nil {
			s.saveEncryptionWorkerState(ctx, state)
			return false
		}
		converted, _, err := encryptor.EncryptExistingObject(ctx, bucketPath, obj.Key)
		switch {
		case err != nil:
			state.Failed++
			state.LastError = err.Error()
			logrus.WithError(err).WithFields(logrus.Fields{
				"bucket": bucketPath, "key": obj.Key,
			}).Error("Encryption worker: conversion failed")
			continue
		case converted > 0:
			state.Converted += int64(converted)
		default:
			state.Skipped++
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

// waitForLowLoad blocks until CPU and memory are under the thresholds.
// Returns false only when the context is cancelled.
func (s *Server) waitForLowLoad(ctx context.Context, state *encryptionWorkerState) bool {
	for {
		if !s.nodeBusy() {
			if state.Status == "waiting_load" {
				state.Status = "running"
				s.saveEncryptionWorkerState(ctx, state)
			}
			return true
		}
		if state.Status != "waiting_load" {
			state.Status = "waiting_load"
			s.saveEncryptionWorkerState(ctx, state)
			logrus.Debug("Encryption worker: node busy, backing off")
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(encWorkerLoadWait):
		}
	}
}

// nodeBusy reports whether this node's CPU or memory is over what the worker
// leaves to the rest of the node. A reading it cannot take is no load.
func (s *Server) nodeBusy() bool {
	if s.systemMetrics == nil {
		return false
	}
	if cpu, err := s.systemMetrics.GetCPUUsage(); err == nil && cpu > encWorkerMaxCPU {
		return true
	}
	mem, err := s.systemMetrics.GetMemoryUsage()
	return err == nil && mem.UsedPercent > encWorkerMaxMemory
}

// loadEncryptionWorkerState reads the persisted state (fresh zero state when absent).
func (s *Server) loadEncryptionWorkerState(ctx context.Context) *encryptionWorkerState {
	state := &encryptionWorkerState{Status: "idle"}
	kv, ok := s.metadataStore.(metadata.RawKVStore)
	if !ok {
		return state
	}
	data, err := kv.GetRaw(ctx, encWorkerStateKey)
	if err != nil {
		return state
	}
	if err := json.Unmarshal(data, state); err != nil {
		return &encryptionWorkerState{Status: "idle"}
	}
	return state
}

// saveEncryptionWorkerState persists the state/checkpoint.
func (s *Server) saveEncryptionWorkerState(ctx context.Context, state *encryptionWorkerState) {
	kv, ok := s.metadataStore.(metadata.RawKVStore)
	if !ok {
		return
	}
	state.UpdatedAt = time.Now().Unix()
	data, err := json.Marshal(state)
	if err != nil {
		return
	}
	if err := kv.PutRaw(ctx, encWorkerStateKey, data); err != nil {
		logrus.WithError(err).Debug("Encryption worker: failed to persist state")
	}
}

// handleEncryptionWorkerStatus returns the worker's persisted progress.
// GET /api/v1/settings/encryption/worker-status  (global admin only)
func (s *Server) handleEncryptionWorkerStatus(w http.ResponseWriter, r *http.Request) {
	if user := s.requireGlobalAdmin(w, r, encryptionAdminOnly); user == nil {
		return
	}
	s.writeJSON(w, s.loadEncryptionWorkerState(r.Context()))
}

// handleEncryptionWorkerRun starts a pass immediately (instead of waiting for
// the daily re-scan) — e.g. right after upgrading an existing deployment.
// POST /api/v1/settings/encryption/worker-run  (global admin only)
func (s *Server) handleEncryptionWorkerRun(w http.ResponseWriter, r *http.Request) {
	user := s.requireGlobalAdmin(w, r, encryptionAdminOnly)
	if user == nil {
		return
	}
	if s.encWorkerRunning.Load() {
		s.writeJSON(w, map[string]interface{}{"started": false, "reason": "already running"})
		return
	}

	logrus.WithField("user", user.Username).Info("Encryption worker: manual pass requested")
	bg := s.serverCtx
	if bg == nil {
		bg = context.Background()
	}
	started := s.startEncryptionPass(bg)
	if !started {
		s.writeJSON(w, map[string]interface{}{"started": false, "reason": "already running"})
		return
	}
	s.writeJSON(w, map[string]interface{}{"started": true})
}
