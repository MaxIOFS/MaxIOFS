package replication

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An object replicated to a remote S3 server is sent with its content type
// and user metadata; one the server refuses is an error.
func TestAnObjectIsPutOnTheRemoteServer(t *testing.T) {
	type put struct{ path, contentType, meta, body string }
	var got []put
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, put{r.Method + " " + r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("X-Amz-Meta-Origin"), string(body)})
		w.WriteHeader(status)
	}))
	defer srv.Close()
	client := NewS3RemoteClient(srv.URL, "us-east-1", "ak", "sk", true)

	require.NoError(t, client.PutObject(context.Background(), "dst", "a/k.txt", strings.NewReader("data"), 4, "text/plain",
		map[string]string{"origin": "maxiofs"}))
	require.Len(t, got, 1)
	assert.Equal(t, put{"PUT /dst/a/k.txt", "text/plain", "maxiofs", "data"}, got[0])

	status = http.StatusForbidden
	assert.Error(t, client.PutObject(context.Background(), "dst", "k", strings.NewReader("x"), 1, "text/plain", nil))
}
