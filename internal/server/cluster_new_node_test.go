package server

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTheAddressOfANode(t *testing.T) {
	for address, want := range map[string]string{
		"10.0.0.5":                 "http://10.0.0.5:8081",
		" node2 ":                  "http://node2:8081",
		"node2:9443":               "http://node2:9443",
		"https://node2:9443/ui?x=": "https://node2:9443",
		"[fd00::2]":                "http://[fd00::2]:8081",
		"https://[fd00::2]:9443":   "https://[fd00::2]:9443",
	} {
		got, err := parseNodeAddress(address, "8081")
		require.NoError(t, err, address)
		assert.Equal(t, want, got)
	}
	for _, address := range []string{"", "  ", "http://", ":8081", "http://a b", "169.254.169.254", "https://169.254.169.254:80/latest"} {
		_, err := parseNodeAddress(address, "8081")
		assert.Error(t, err, address)
	}
}

// A member that refuses the new node has not been told of it.
func TestAMemberIsToldOfANewNode(t *testing.T) {
	status := http.StatusOK
	var path, from, body string
	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		path, from, body = r.Method+" "+r.URL.Path, r.Header.Get("X-MaxIOFS-Node-ID"), string(data)
		w.WriteHeader(status)
	}))
	send := func() error {
		return sendNewNode(context.Background(), cluster.NewProxyClient(nil), &cluster.Node{ID: "b", Endpoint: member.URL + "/"}, []byte(`{"id":"c"}`), "a", "token")
	}
	require.NoError(t, send())
	assert.Equal(t, "POST /api/internal/cluster/peer-node", path)
	assert.Equal(t, "a", from)
	assert.Equal(t, `{"id":"c"}`, body)

	status = http.StatusForbidden
	assert.ErrorContains(t, send(), "403")
	member.Close()
	assert.Error(t, send())
}

// The server of the cluster serves with the node's certificate, and not while
// the node stops or before it has one.
func TestTheClustersServer(t *testing.T) {
	s := newClusterTestNode(t)
	s.clusterServer = nil
	require.ErrorContains(t, s.startClusterServer(), "certs are unavailable")
	_, err := s.clusterManager.InitializeCluster(context.Background(), "a", "us-east-1", "https://127.0.0.1:18082")
	require.NoError(t, err)
	require.NoError(t, s.startClusterServer(), "there is none to start")

	free, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := free.Addr().String()
	require.NoError(t, free.Close())
	server := &http.Server{Addr: addr, Handler: http.NotFoundHandler(), ReadHeaderTimeout: time.Minute}
	s.clusterServer = server
	stopped := make(chan error, 1)
	go func() { stopped <- s.startClusterServer() }()
	require.Eventually(t, func() bool {
		conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // G402: the certificate is not what is tested
		if err != nil {
			return false
		}
		return conn.Close() == nil
	}, 10*time.Second, 20*time.Millisecond)
	require.NoError(t, server.Close())
	assert.Equal(t, http.ErrServerClosed, <-stopped)

	s.shuttingDown.Store(true)
	defer s.shuttingDown.Store(false)
	assert.Equal(t, http.ErrServerClosed, s.startClusterServer())
}

func TestTheClustersTokenIsForGlobalAdministrators(t *testing.T) {
	s := newClusterTestNode(t)
	ask := func(tenantID string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleGetClusterToken(rec, createAuthenticatedRequest("GET", "/api/v1/cluster/token", nil, tenantID, "root", true))
		return rec
	}
	assert.Equal(t, http.StatusBadRequest, ask("").Code, "no cluster")
	_, err := s.clusterManager.InitializeCluster(context.Background(), "a", "us-east-1", "https://127.0.0.1:18082")
	require.NoError(t, err)
	config, err := s.clusterManager.GetConfig(context.Background())
	require.NoError(t, err)
	assert.Contains(t, ask("").Body.String(), config.ClusterToken)
	refused := ask("acme")
	assert.Equal(t, http.StatusForbidden, refused.Code)
	assert.NotContains(t, refused.Body.String(), config.ClusterToken)
}

// Another node goes on reading an object from the byte it got to.
func TestANodeIsServedFromTheByteItAsks(t *testing.T) {
	for _, tc := range []struct {
		header, body string
		status       int
	}{
		{"", "0123456789", http.StatusOK},
		{"bytes=0-", "0123456789", http.StatusOK},
		{"bytes=7-", "789", http.StatusPartialContent},
		{"bytes=10-", "", http.StatusRequestedRangeNotSatisfiable},
		{"bytes=2-5", "", http.StatusRequestedRangeNotSatisfiable},
		{"bytes=-3", "", http.StatusRequestedRangeNotSatisfiable},
	} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("Range", tc.header)
		rec := httptest.NewRecorder()
		serveHARange(rec, req, strings.NewReader("0123456789"), 10)
		assert.Equal(t, tc.status, rec.Code, tc.header)
		if tc.body != "" {
			assert.Equal(t, tc.body, rec.Body.String(), tc.header)
			assert.Equal(t, strconv.Itoa(len(tc.body)), rec.Header().Get("Content-Length"), tc.header)
		}
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Range", "bytes=7-")
	serveHARange(rec, req, strings.NewReader("01234"), 10)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "fewer bytes than the object has")
}
