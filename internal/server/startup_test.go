package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A path that only starts with the letters of the base path is another's.
func TestTheBasePathIsTakenOffItsOwnPaths(t *testing.T) {
	served := func(base, path string) (string, string) {
		var got *http.Request
		withoutBasePath(base, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r })).
			ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
		return got.URL.Path, got.URL.EscapedPath()
	}
	for _, c := range []struct{ base, path, want, escaped string }{
		{"/", "/ui/x", "/ui/x", "/ui/x"},
		{"", "/ui/x", "/ui/x", "/ui/x"},
		{"/ui", "/ui", "/", "/"},
		{"/ui", "/ui/", "/", "/"},
		{"/ui/", "/ui/api/v1", "/api/v1", "/api/v1"},
		{"/ui", "/ui/a%2Fb", "/a/b", "/a%2Fb"},
		{"/ui", "/uiother", "/uiother", "/uiother"},
		{"/ui", "/uiother/a%2Fb", "/uiother/a/b", "/uiother/a%2Fb"},
		{"/ui", "/api/ui", "/api/ui", "/api/ui"},
	} {
		path, escaped := served(c.base, c.path)
		assert.Equal(t, c.want, path, c)
		assert.Equal(t, c.escaped, escaped, c)
	}
}

func TestATaskRunsAfterItsDelayAndThenEveryInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		start := time.Now()
		var runs []time.Duration
		done := make(chan struct{})
		go func() {
			runEvery(ctx, time.Minute, time.Hour, func() { runs = append(runs, time.Since(start)) })
			close(done)
		}()
		time.Sleep(2*time.Hour + 2*time.Minute)
		cancel()
		<-done
		assert.Equal(t, []time.Duration{time.Minute, time.Hour + time.Minute, 2*time.Hour + time.Minute}, runs)
		assert.Equal(t, 2*time.Hour+2*time.Minute, time.Since(start), "it ends with its context, not at its next run")
	})
}

func TestATaskOfAServerThatStopsDoesNotRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 50 {
		runEvery(ctx, 0, time.Hour, func() { t.Error("the server had stopped") })
	}
}

// A reconciliation that could not run is still to do at the next start.
func TestAReconciliationThatFailsIsRunAgain(t *testing.T) {
	dir := t.TempDir()
	start := func() *metadata.PebbleStore {
		store, err := metadata.NewPebbleStore(metadata.PebbleOptions{DataDir: dir, CacheSizeMB: 8})
		require.NoError(t, err)
		s := &Server{metadataStore: store, config: &config.Config{Storage: config.StorageConfig{Root: filepath.Join(dir, "objects")}}}
		s.startUncleanShutdownReconcile(context.Background())
		s.workers.wg.Wait()
		return store
	}
	require.NoError(t, start().Close())
	// A crash: the store was not closed.
	require.NoError(t, os.Remove(filepath.Join(dir, "metadata", "CLEAN_SHUTDOWN")))

	store := start() // the objects' directory is not there
	assert.False(t, store.WasCleanShutdown())
	require.NoError(t, store.Close())

	require.NoError(t, os.Mkdir(filepath.Join(dir, "objects"), 0o755))
	store = start()
	assert.False(t, store.WasCleanShutdown(), "the reconciliation is still to do")
	require.NoError(t, store.Close())

	store = start()
	assert.True(t, store.WasCleanShutdown(), "it was done")
	require.NoError(t, store.Close())
}
