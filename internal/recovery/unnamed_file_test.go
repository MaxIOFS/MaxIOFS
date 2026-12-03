package recovery

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// In the current layout a file's name is a digest: a file whose sidecar does
// not name its object is no object a recovery can index, and is a failure of
// the report, as in the reconciliation after an unclean shutdown. A write still
// under way, its staging sidecar beside it, is passed over.
func TestRecoveryReportsAFileItCannotName(t *testing.T) {
	dataDir, bundlePath, passphrase := buildTestDeployment(t)
	opts := Options{DataDir: dataDir, BundlePath: bundlePath, Passphrase: passphrase, DryRun: true}
	before, err := Run(opts)
	require.NoError(t, err)
	require.Empty(t, before.Failures)

	bucketDir := filepath.Join(dataDir, "objects", "global-bucket")
	require.NoError(t, os.WriteFile(filepath.Join(bucketDir, "global-bucket"), []byte(`{"bucket":"global-bucket"}`), 0o640))
	writing := filepath.Join(bucketDir, "0a", "1b")
	require.NoError(t, os.MkdirAll(writing, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(writing, "c0ffee"), []byte("half"), 0o640))
	require.NoError(t, os.WriteFile(filepath.Join(writing, "c0ffee.metadata-staging"), []byte("{}"), 0o640))

	after, err := Run(opts)
	require.NoError(t, err)
	require.Len(t, after.Failures, 1, "failures: %v", after.Failures)
	assert.Contains(t, after.Failures[0], filepath.Join("global-bucket", "global-bucket")+": missing sidecar identity")
	assert.Equal(t, before.Objects, after.Objects)
	assert.Equal(t, before.Versions, after.Versions)
	assert.Equal(t, before.Plaintext, after.Plaintext)
}
