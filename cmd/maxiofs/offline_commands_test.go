package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/maxiofs/maxiofs/internal/kek"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/maxiofs/maxiofs/internal/storage"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

// runOffline runs an offline command as the binary does, with the data
// directory flag the root command gives it, and returns what it printed.
func runOffline(t *testing.T, cmd *cobra.Command, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd.Flags().String("data-dir", "", "")
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err = cmd.Execute()
	return out.String(), errOut.String(), err
}

func openStoreAt(t *testing.T, dataDir string) *metadata.PebbleStore {
	t.Helper()
	store, err := metadata.NewPebbleStore(metadata.PebbleOptions{DataDir: dataDir, Logger: logrus.StandardLogger()})
	require.NoError(t, err)
	return store
}

// versionEntry is the raw version entry of key in bucket b, flagged latest.
func versionEntry(t *testing.T, key, versionID string) []byte {
	t.Helper()
	data, err := json.Marshal(&metadata.ObjectMetadata{Bucket: "b", Key: key, VersionID: versionID,
		IsLatest: true, Size: 4, ETag: "etag", LastModified: time.Now()})
	require.NoError(t, err)
	return data
}

func TestRepairPointersCommand(t *testing.T) {
	dataDir := t.TempDir()
	store := openStoreAt(t, dataDir)
	require.NoError(t, store.RawBatch(context.Background(), map[string][]byte{
		"version:b:lost:1765000000000000000.aaaa": versionEntry(t, "lost", "1765000000000000000.aaaa"),
		"version:nobucket":                        []byte("{}"),
	}, nil))
	require.NoError(t, store.Close())

	out, _, err := runOffline(t, newRepairPointersCmd(), "--data-dir", dataDir, "--dry-run")
	require.NoError(t, err)
	assert.Contains(t, out, "Pointers that WOULD be rebuilt: 1\n")
	assert.Contains(t, out, "Version entries naming no bucket (1)")
	assert.Contains(t, out, "Remove them with --drop-orphans.\n  version:nobucket\n")
	assert.Contains(t, out, "Dry run — nothing was written.")

	out, _, err = runOffline(t, newRepairPointersCmd(), "--data-dir", dataDir)
	require.NoError(t, err)
	assert.Contains(t, out, "Pointers rebuilt:          1\n")
	assert.Contains(t, out, "Remove them with --drop-orphans.", "orphans are kept unless asked")
	assert.Contains(t, out, "Done. Start the server")
	assert.NotContains(t, out, "FAILURES")

	out, _, err = runOffline(t, newRepairPointersCmd(), "--data-dir", dataDir, "--drop-orphans")
	require.NoError(t, err)
	assert.Contains(t, out, "Pointers already present:  1\n")
	assert.Contains(t, out, "rebuilt from them. Removed 1.\n")
}

// A run that fails on some keys says so in its exit status, and lists the
// first twenty of them.
func TestRepairPointersCommandFailsOnUnreadableEntries(t *testing.T) {
	for _, failures := range []int{1, 21} {
		dataDir := t.TempDir()
		store := openStoreAt(t, dataDir)
		broken := map[string][]byte{}
		for i := range failures {
			broken["version:b:broken-"+strconv.Itoa(i)+":1765000000000000000.aaaa"] = []byte("not json")
		}
		require.NoError(t, store.RawBatch(context.Background(), broken, nil))
		require.NoError(t, store.Close())

		out, _, err := runOffline(t, newRepairPointersCmd(), "--data-dir", dataDir, "--dry-run")
		require.ErrorContains(t, err, "repair completed with "+strconv.Itoa(failures)+" failure(s)")
		assert.Contains(t, out, "FAILURES ("+strconv.Itoa(failures)+"):\n")
		assert.Equal(t, min(failures, 20), strings.Count(out, "bad version JSON"))
		if failures > 20 {
			assert.Contains(t, out, "  ... and 1 more\n")
		} else {
			assert.NotContains(t, out, "more\n")
		}
	}

	_, _, err := runOffline(t, newRepairPointersCmd(), "--dry-run")
	require.ErrorContains(t, err, "--data-dir is required")
}

// v1Deployment is a data directory in the layout before the current one: the
// object key is the file's path.
func v1Deployment(t *testing.T) string {
	t.Helper()
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "objects", "photos")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".maxiofs-bucket"), nil, 0o640))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cat.txt"), []byte("meow"), 0o640))
	sidecar, err := json.Marshal(map[string]string{"size": "4", "etag": "etag-cat",
		"last_modified": strconv.FormatInt(time.Now().Unix(), 10), "content-type": "text/plain"})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cat.txt.metadata"), sidecar, 0o640))

	store := openStoreAt(t, dataDir)
	ctx := context.Background()
	require.NoError(t, store.CreateBucket(ctx, &metadata.BucketMetadata{Name: "photos", OwnerID: "u"}))
	for _, key := range []string{"cat.txt", "gone.txt"} {
		require.NoError(t, store.PutObject(ctx, &metadata.ObjectMetadata{Bucket: "photos", Key: key,
			Size: 4, ETag: "etag-cat", LastModified: time.Now()}))
	}
	require.NoError(t, store.Close())
	return dataDir
}

func TestMigrateLayoutCommand(t *testing.T) {
	dataDir := v1Deployment(t)

	out, _, err := runOffline(t, newMigrateLayoutCmd(), "--data-dir", dataDir, "--dry-run")
	require.NoError(t, err)
	assert.Contains(t, out, "DRY RUN — nothing was written.")
	_, statErr := os.Stat(filepath.Join(dataDir, "objects", "photos", "cat.txt"))
	require.NoError(t, statErr, "a dry run moves nothing")

	out, _, err = runOffline(t, newMigrateLayoutCmd(), "--data-dir", dataDir)
	require.NoError(t, err)
	assert.NotContains(t, out, "DRY RUN")
	assert.Contains(t, out, "Buckets migrated:   1\n")
	assert.Contains(t, out, "Objects moved:      1\n")
	assert.Contains(t, out, "Indexed objects with no data on disk (1):\n")
	assert.Contains(t, out, "gone.txt")

	backend, err := storage.NewFilesystemBackend(storage.Config{Root: filepath.Join(dataDir, "objects")})
	require.NoError(t, err)
	reader, _, err := backend.Get(context.Background(), storage.ObjectRef{Bucket: "photos", Key: "cat.txt"})
	require.NoError(t, err)
	body := new(bytes.Buffer)
	_, err = body.ReadFrom(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	assert.Equal(t, "meow", body.String())

	out, _, err = runOffline(t, newMigrateLayoutCmd(), "--data-dir", dataDir)
	require.NoError(t, err)
	assert.Contains(t, out, "Already on the current layout — nothing to move.")
	assert.NotContains(t, out, "Invented folders")

	// A folder an earlier release invented for a key's prefix is removed on
	// the current layout too.
	store := openStoreAt(t, dataDir)
	require.NoError(t, store.PutObject(context.Background(), &metadata.ObjectMetadata{Bucket: "photos", Key: "albums/",
		ContentType: "application/x-directory", ETag: "d41d8cd98f00b204e9800998ecf8427e", LastModified: time.Now(),
		Metadata: map[string]string{"x-maxiofs-implicit-folder": "true"}}))
	require.NoError(t, store.Close())
	out, _, err = runOffline(t, newMigrateLayoutCmd(), "--data-dir", dataDir)
	require.NoError(t, err)
	assert.Contains(t, out, "Already on the current layout — nothing to move.\nInvented folders:   1 removed\n")

	_, _, err = runOffline(t, newMigrateLayoutCmd())
	require.ErrorContains(t, err, "--data-dir is required")
}

const recoveryPassphrase = "offline-command-passphrase"

// recoverableDeployment is a data directory with one encrypted object, its
// recovery bundle and the bundle's passphrase in a file. Its metadata store
// lives apart, as if it were lost.
func recoverableDeployment(t *testing.T) (dataDir, bundlePath, passphraseFile string) {
	t.Helper()
	ctx := context.Background()
	dataDir = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dataDir, "db"), 0o750))
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "db", "maxiofs.db"))
	require.NoError(t, err)
	_, err = db.Exec(`
		CREATE TABLE encryption_keys (
			version INTEGER PRIMARY KEY, key_hex TEXT NOT NULL,
			is_current INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL,
			cluster_shared INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE system_settings (
			key TEXT PRIMARY KEY, value TEXT NOT NULL, type TEXT NOT NULL,
			category TEXT NOT NULL, description TEXT, editable INTEGER DEFAULT 1,
			created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
		);
	`)
	require.NoError(t, err)
	kekStore, err := kek.Bootstrap(db, "")
	require.NoError(t, err)

	objectsRoot := filepath.Join(dataDir, "objects")
	backend, err := storage.NewFilesystemBackend(storage.Config{Root: objectsRoot})
	require.NoError(t, err)
	store := openStoreAt(t, filepath.Join(dataDir, "lost"))
	require.NoError(t, store.CreateBucket(ctx, &metadata.BucketMetadata{Name: "b", OwnerID: "admin"}))
	require.NoError(t, backend.CreateBucket(ctx, "b"))
	objects := object.NewManager(backend, store, config.StorageConfig{Backend: "filesystem", Root: objectsRoot},
		object.WithKEKProvider(kekStore))
	_, err = objects.PutObject(ctx, "b", "hello.txt", strings.NewReader("hello"), http.Header{})
	require.NoError(t, err)

	bundle, err := kekStore.ExportBundle(recoveryPassphrase)
	require.NoError(t, err)
	bundlePath = filepath.Join(dataDir, "bundle.json")
	require.NoError(t, os.WriteFile(bundlePath, bundle, 0o600))
	passphraseFile = filepath.Join(dataDir, "passphrase.txt")
	require.NoError(t, os.WriteFile(passphraseFile, []byte(recoveryPassphrase+"\n"), 0o600))
	require.NoError(t, store.Close())
	require.NoError(t, db.Close())
	return dataDir, bundlePath, passphraseFile
}

func TestRecoverCommand(t *testing.T) {
	dataDir, bundle, passphrase := recoverableDeployment(t)
	outDB := filepath.Join(t.TempDir(), "rebuilt")
	args := []string{"--data-dir", dataDir, "--recovery-bundle", bundle, "--passphrase-file", passphrase, "--out-db", outDB}

	out, stderr, err := runOffline(t, newRecoverCmd(), append(args, "--dry-run")...)
	require.NoError(t, err)
	assert.NotContains(t, stderr, "WARNING")
	assert.Contains(t, out, "Buckets:               1 ")
	assert.Contains(t, out, "Objects:               1 (+ 0 versions)\n")
	assert.Contains(t, out, "Encrypted (verified):  1\n")
	assert.Contains(t, out, "Dry run — nothing was written.")
	assert.NoDirExists(t, outDB)

	out, _, err = runOffline(t, newRecoverCmd(), args...)
	require.NoError(t, err)
	assert.Contains(t, out, "Rebuilt metadata store: "+outDB+"\n")
	assert.Contains(t, out, "Activate the recovered store:  mv "+outDB+" <data-dir>/metadata\n")
	assert.Contains(t, out, `whose latest "version" was a deletion come back VISIBLE`)
	assert.DirExists(t, outDB)
}

// A data key that no longer unwraps with the bundle's key is a failure of the
// recovery, a dry run's too: its exit status says so.
func TestRecoverCommandFailsWhenADataKeyDoesNotUnwrap(t *testing.T) {
	dataDir, bundle, passphrase := recoverableDeployment(t)
	corrupted := 0
	require.NoError(t, filepath.WalkDir(filepath.Join(dataDir, "objects"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".metadata") {
			return err
		}
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		var sidecar map[string]string
		if json.Unmarshal(data, &sidecar) != nil || sidecar["wrapped-dek"] == "" {
			return nil
		}
		sidecar["wrapped-dek"] = hex.EncodeToString(bytes.Repeat([]byte{7}, 48))
		data, err = json.Marshal(sidecar)
		require.NoError(t, err)
		corrupted++
		return os.WriteFile(path, data, 0o600)
	}))
	require.Equal(t, 1, corrupted)

	out, _, err := runOffline(t, newRecoverCmd(), "--data-dir", dataDir, "--recovery-bundle", bundle,
		"--passphrase-file", passphrase, "--dry-run")
	require.ErrorContains(t, err, "1 failure(s)")
	assert.Contains(t, out, "FAILURES (1):\n  - b/hello.txt: wrapped DEK does not unwrap")
	assert.Contains(t, out, "Dry run — nothing was written.")
}

func TestRecoverCommandOptions(t *testing.T) {
	dataDir, bundle, _ := recoverableDeployment(t)

	_, _, err := runOffline(t, newRecoverCmd(), "--dry-run")
	require.ErrorContains(t, err, "--data-dir is required")

	_, _, err = runOffline(t, newRecoverCmd(), "--data-dir", dataDir, "--recovery-bundle", bundle,
		"--passphrase-file", filepath.Join(dataDir, "missing.txt"), "--dry-run")
	require.ErrorContains(t, err, "failed to read passphrase file")

	// Without the bundle the objects are found, and their keys not checked.
	// Each object is logged only with --verbose.
	var logs bytes.Buffer
	level := logrus.GetLevel()
	logrus.SetOutput(&logs)
	logrus.SetLevel(logrus.InfoLevel)
	defer func() {
		logrus.SetOutput(os.Stderr)
		logrus.SetLevel(level)
	}()
	out, stderr, err := runOffline(t, newRecoverCmd(), "--data-dir", dataDir, "--dry-run")
	require.NoError(t, err)
	assert.Contains(t, stderr, "WARNING: no --recovery-bundle given")
	assert.Contains(t, out, "Encrypted (unverified):1\n")
	assert.NotContains(t, logs.String(), "Recovered object entry")

	_, _, err = runOffline(t, newRecoverCmd(), "--data-dir", dataDir, "--dry-run", "--verbose")
	require.NoError(t, err)
	assert.Contains(t, logs.String(), "Recovered object entry")
}
