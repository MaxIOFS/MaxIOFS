package s3compat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failingOwnership is a bucket manager that cannot set a bucket's ownership.
type failingOwnership struct{ bucket.Manager }

func (failingOwnership) SetOwnershipControls(context.Context, string, string, *bucket.OwnershipControlsConfig) error {
	return errors.New("the store went away")
}

// A bucket is created by a caller allowed to create it; what it is created
// with, Object Lock, an ownership or an ACL, asks the permission of each. An
// ownership or ACL S3 does not know is refused. Veeam's test buckets are
// refused to Veeam, which then provisions none. A bucket whose settings
// cannot be kept is not left behind.
func TestCreateBucket_WhatItIsCreatedWithAsksItsPermission(t *testing.T) {
	env := setupCoverageTestEnvironment(t)
	defer env.cleanup()
	ctx := context.Background()
	const creator = "creator"
	user := &auth.User{ID: creator, TenantID: env.tenantID, Roles: []string{"user"}}
	create := func(bucketName string, headers map[string]string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/"+bucketName, nil)
		req = mux.SetURLVars(req, map[string]string{"bucket": bucketName})
		req = req.WithContext(context.WithValue(req.Context(), "user", user))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		env.handler.CreateBucket(w, req)
		return w.Code, w.Body.String()
	}
	exists := func(bucketName string) bool {
		_, err := env.bucketManager.GetBucketInfo(ctx, env.tenantID, bucketName)
		return err == nil
	}

	grantExactly(t, env.authManager, creator, "*", auth.ActionCreateBucket)
	for name, headers := range map[string]map[string]string{
		"Object Lock":  {"x-amz-bucket-object-lock-enabled": "true"},
		"an ownership": {"x-amz-object-ownership": "ObjectWriter"},
		"an ACL":       {"x-amz-acl": "private"},
	} {
		code, body := create("asks-more", headers)
		assert.Equal(t, http.StatusForbidden, code, "%s: %s", name, body)
	}
	for name, headers := range map[string]map[string]string{
		"an unknown ownership": {"x-amz-object-ownership": "Nobody"},
		"an unknown ACL":       {"x-amz-acl": "everything"},
	} {
		code, body := create("asks-more", headers)
		assert.Equal(t, http.StatusBadRequest, code, "%s: %s", name, body)
	}
	assert.False(t, exists("asks-more"), "nothing refused was created")

	code, body := create("plain", nil)
	require.Equal(t, http.StatusOK, code, body)
	ownership, err := env.bucketManager.GetOwnershipControls(ctx, env.tenantID, "plain")
	require.NoError(t, err)
	assert.Equal(t, bucket.ObjectOwnershipBucketOwnerEnforced, ownership.ObjectOwnership, "ACLs off, as AWS creates one")

	code, body = create("veeamtest-1234", map[string]string{"User-Agent": "APN/1.0 Veeam/1.0 Backup/12.3"})
	assert.Equal(t, http.StatusMethodNotAllowed, code)
	assert.Contains(t, body, "MethodNotAllowed")
	assert.False(t, exists("veeamtest-1234"), "Veeam provisions no test bucket")
	code, _ = create("veeamtest-1234", nil)
	assert.Equal(t, http.StatusOK, code, "another client may")

	working := env.handler.bucketManager
	env.handler.bucketManager = failingOwnership{working}
	code, _ = create("half-made", nil)
	env.handler.bucketManager = working
	assert.Equal(t, http.StatusInternalServerError, code)
	assert.False(t, exists("half-made"), "not left behind")
}
