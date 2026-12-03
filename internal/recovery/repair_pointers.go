package recovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/sirupsen/logrus"
)

// RepairReport summarises a pointer-repair run.
type RepairReport struct {
	VersionKeysScanned int
	DistinctObjects    int
	PointersPresent    int // obj: pointer already existed — left untouched
	PointersRebuilt    int // obj: pointer was missing — rebuilt from latest version
	DeleteMarkerLatest int // latest surviving version is a delete marker (pointer left absent)

	// Orphans are version entries that name no bucket. Nothing can reach them,
	// and no pointer can be rebuilt from them, so they are reported rather than
	// counted as a failure of the repair.
	Orphans        []string
	OrphansDropped int
	Failures       []string
}

// versionRecord is one surviving version entry for a key.
type versionRecord struct {
	versionID string
	meta      metadata.ObjectMetadata
}

// keyGroup is the versions of one key read so far. They are the entries under
// prefix, which sort together; a key that extends this one with a colon sorts
// among them, so the group is whole only once the scan has left its prefix.
type keyGroup struct {
	bucket, key, prefix string
	versions            []versionRecord
}

// pointerRepair is one run of RepairLatestPointers. open is the groups whose
// prefix the scan is still in, each within the one before it.
type pointerRepair struct {
	ctx    context.Context
	store  *metadata.PebbleStore
	dryRun bool
	logger *logrus.Logger
	report *RepairReport
	open   []*keyGroup
}

// RepairLatestPointers scans version: entries and rebuilds any missing obj:
// pointer from the latest surviving version. dryRun reports without writing.
func RepairLatestPointers(dataDir string, dryRun, dropOrphans bool, logger *logrus.Logger) (*RepairReport, error) {
	if logger == nil {
		logger = logrus.StandardLogger()
	}
	store, err := metadata.NewPebbleStore(metadata.PebbleOptions{
		DataDir: dataDir,
		Logger:  logger,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to open metadata store at %s: %w", dataDir, err)
	}
	defer store.Close() //nolint:errcheck

	r := &pointerRepair{ctx: context.Background(), store: store, dryRun: dryRun, logger: logger, report: &RepairReport{}}
	scanErr := store.RawScan(r.ctx, "version:", "", r.take)
	r.closeGroupsBefore("")
	if scanErr != nil {
		return r.report, fmt.Errorf("version keyspace scan failed: %w", scanErr)
	}
	if dropOrphans && !dryRun {
		r.dropOrphans()
	}
	return r.report, nil
}

// take reads one version entry into the group of its key.
func (r *pointerRepair) take(rawKey string, val []byte) bool {
	r.report.VersionKeysScanned++
	bucket, key, versionID, ok := parseVersionKey(rawKey)
	if !ok {
		r.report.Orphans = append(r.report.Orphans, rawKey)
		return true
	}
	r.closeGroupsBefore(rawKey)
	group := r.groupOf(bucket, key)

	rec := versionRecord{versionID: versionID}
	if err := json.Unmarshal(val, &rec.meta); err != nil {
		r.report.Failures = append(r.report.Failures, fmt.Sprintf("%s/%s@%s: bad version JSON: %v", bucket, key, versionID, err))
		return true
	}
	group.versions = append(group.versions, rec)
	return true
}

// closeGroupsBefore repairs the open groups none of whose entries can come at
// or after rawKey; "" closes them all.
func (r *pointerRepair) closeGroupsBefore(rawKey string) {
	for len(r.open) > 0 {
		last := r.open[len(r.open)-1]
		if rawKey != "" && strings.HasPrefix(rawKey, last.prefix) {
			return
		}
		r.open = r.open[:len(r.open)-1]
		r.repairGroup(last)
	}
}

// groupOf is the open group of key, opened now if it is not the last.
func (r *pointerRepair) groupOf(bucket, key string) *keyGroup {
	if n := len(r.open); n > 0 && r.open[n-1].bucket == bucket && r.open[n-1].key == key {
		return r.open[n-1]
	}
	group := &keyGroup{bucket: bucket, key: key, prefix: "version:" + bucket + ":" + key + ":"}
	r.open = append(r.open, group)
	return group
}

// repairGroup rebuilds the pointer of a whole group, counting it and its
// failure.
func (r *pointerRepair) repairGroup(group *keyGroup) {
	if len(group.versions) == 0 {
		return
	}
	r.report.DistinctObjects++
	if err := r.repairPointer(group); err != nil {
		r.report.Failures = append(r.report.Failures, fmt.Sprintf("%s/%s: %v", group.bucket, group.key, err))
	}
}

// repairPointer rebuilds the obj: pointer of a key if it is missing.
func (r *pointerRepair) repairPointer(group *keyGroup) error {
	objKey := fmt.Sprintf("obj:%s:%s", group.bucket, group.key)

	// Pointer already present → authoritative, leave it alone.
	_, err := r.store.GetRaw(r.ctx, objKey)
	if err == nil {
		r.report.PointersPresent++
		return nil
	}
	if !errors.Is(err, metadata.ErrNotFound) {
		return fmt.Errorf("probe obj pointer: %w", err)
	}

	latest := pickLatest(group.versions)
	if latest.meta.ETag == "" && latest.meta.Size == 0 {
		r.report.DeleteMarkerLatest++
		return nil
	}

	rebuilt := latest.meta
	rebuilt.IsLatest = true
	rebuilt.Bucket = group.bucket
	rebuilt.Key = group.key
	rebuilt.VersionID = latest.versionID
	data, err := json.Marshal(&rebuilt)
	if err != nil {
		return fmt.Errorf("marshal rebuilt pointer: %w", err)
	}
	if !r.dryRun {
		if err := r.store.PutRaw(r.ctx, objKey, data); err != nil {
			return fmt.Errorf("write rebuilt pointer: %w", err)
		}
		r.logger.WithFields(logrus.Fields{
			"bucket": group.bucket, "key": group.key, "version": latest.versionID,
		}).Info("Repair: rebuilt latest pointer from surviving version")
	}
	r.report.PointersRebuilt++
	return nil
}

// dropOrphans removes the version entries that name no bucket.
func (r *pointerRepair) dropOrphans() {
	if len(r.report.Orphans) == 0 {
		return
	}
	if err := r.store.RawBatch(r.ctx, nil, r.report.Orphans); err != nil {
		r.report.Failures = append(r.report.Failures, fmt.Sprintf("removing orphan version entries: %v", err))
		return
	}
	r.report.OrphansDropped = len(r.report.Orphans)
	r.logger.WithField("entries", r.report.OrphansDropped).
		Info("Repair: removed version entries that name no bucket")
}

// pickLatest is the latest of a key's versions, none empty: the one flagged
// latest or, when none or more than one is, as a crash halfway through a write
// can leave them, the newest, as the store orders versions.
func pickLatest(group []versionRecord) *versionRecord {
	if flagged := onlyFlagged(group); flagged != nil {
		return flagged
	}
	newest := &group[0]
	for i := range group[1:] {
		v := &group[i+1]
		if newerVersion(v.meta.LastModified, v.versionID, newest.meta.LastModified, newest.versionID) {
			newest = v
		}
	}
	return newest
}

// onlyFlagged is the one version flagged latest, nil when none or several are.
func onlyFlagged(group []versionRecord) *versionRecord {
	var flagged *versionRecord
	for i := range group {
		if !group[i].meta.IsLatest {
			continue
		}
		if flagged != nil {
			return nil
		}
		flagged = &group[i]
	}
	return flagged
}

// parseVersionKey splits "version:{bucket}:{key}:{versionID}".
func parseVersionKey(rawKey string) (bucket, key, versionID string, ok bool) {
	rest, found := strings.CutPrefix(rawKey, "version:")
	if !found {
		return "", "", "", false
	}
	firstColon := strings.IndexByte(rest, ':')
	lastColon := strings.LastIndexByte(rest, ':')
	if lastColon <= firstColon { // fewer than two colons, -1 for none
		return "", "", "", false
	}
	bucket = rest[:firstColon]
	key = rest[firstColon+1 : lastColon]
	versionID = rest[lastColon+1:]
	if bucket == "" || key == "" || versionID == "" {
		return "", "", "", false
	}
	return bucket, key, versionID, true
}
