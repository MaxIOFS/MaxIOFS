package s3compat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// panickingBuckets is a bucket manager with a bug: it panics reading a bucket.
type panickingBuckets struct{ bucket.Manager }

func (panickingBuckets) GetBucketInfo(context.Context, string, string) (*bucket.Bucket, error) {
	panic("a bug")
}

// A request about Object Lock whose handler panics is answered with an
// internal error, never with a success that says nothing.
func TestAPanicInAnObjectLockRequestIsAnError(t *testing.T) {
	env := setupCoverageTestEnvironment(t)
	defer env.cleanup()
	require.NoError(t, env.bucketManager.CreateBucket(context.Background(), env.tenantID, "locked", "admin"))
	working := env.handler.bucketManager
	env.handler.bucketManager = panickingBuckets{working}
	defer func() { env.handler.bucketManager = working }()
	admin := &auth.User{ID: "admin", TenantID: env.tenantID, Roles: []string{"admin"}}
	body := `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`

	for method, handle := range map[string]http.HandlerFunc{
		http.MethodGet: env.handler.GetObjectLockConfiguration,
		http.MethodPut: env.handler.PutObjectLockConfiguration,
	} {
		req := httptest.NewRequest(method, "/locked?object-lock", strings.NewReader(body))
		req = mux.SetURLVars(req, map[string]string{"bucket": "locked"})
		req = req.WithContext(context.WithValue(req.Context(), "user", admin))
		w := httptest.NewRecorder()
		handle(w, req)
		assert.Equal(t, http.StatusInternalServerError, w.Code, method)
		assert.Contains(t, w.Body.String(), "InternalError", method)
	}
}
