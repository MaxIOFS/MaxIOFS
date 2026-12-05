package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A rule to a destination the server may not reach is a request it does not
// take: refused with the reason, on create and on update.
func TestARuleToAnInternalDestinationIsRefusedWithItsReason(t *testing.T) {
	server := getSharedServer()
	bucket := "repl-refused-destination"
	require.NoError(t, server.bucketManager.CreateBucket(context.Background(), "", bucket, ""))
	rule := func(endpoint string) string {
		return `{"destination_endpoint":"` + endpoint + `","destination_bucket":"remote","destination_access_key":"AKIAIOSFODNN7EXAMPLE",` +
			`"destination_secret_key":"wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY","enabled":false,"mode":"realtime"}`
	}
	send := func(handler http.HandlerFunc, method, path, body string, vars map[string]string) *httptest.ResponseRecorder {
		req := createAuthenticatedRequest(method, path, strings.NewReader(body), "", "admin-1", true)
		req = mux.SetURLVars(req, vars)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		handler(rr, req)
		return rr
	}
	path := "/api/v1/buckets/" + bucket + "/replication/rules"
	for _, endpoint := range []string{"http://[::]:9000", "http://10.0.0.1:9000"} {
		rr := send(server.handleCreateReplicationRule, "POST", path, rule(endpoint), map[string]string{"bucket": bucket})
		assert.Equal(t, http.StatusBadRequest, rr.Code, endpoint)
		assert.Contains(t, rr.Body.String(), "private/internal", endpoint)
	}

	rr := send(server.handleCreateReplicationRule, "POST", path, rule("https://s3.example.com"), map[string]string{"bucket": bucket})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &created))
	id := created.Data.ID
	rr = send(server.handleUpdateReplicationRule, "PUT", path+"/"+id, rule("http://127.0.0.1:9000"), map[string]string{"bucket": bucket, "ruleId": id})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "private/internal")
}
