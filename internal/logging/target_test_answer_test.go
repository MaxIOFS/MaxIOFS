package logging

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
)

// A target's test is the endpoint's answer, wherever the endpoint is: a
// refusal fails it.
func TestATargetsTestIsTheEndpointsAnswer(t *testing.T) {
	answer := func(status int) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		t.Cleanup(server.Close)
		return server
	}
	entry := &LogEntry{Timestamp: time.Now(), Level: "info", Message: "test"}
	refusing := newHTTPOutputForTesting(answer(http.StatusUnauthorized).URL, "t", 100, time.Hour)
	defer refusing.Close()
	assert.ErrorContains(t, refusing.Probe(entry), "401")
	accepting := newHTTPOutputForTesting(answer(http.StatusOK).URL, "t", 100, time.Hour)
	defer accepting.Close()
	assert.NoError(t, accepting.Probe(entry))

	manager := NewManager(logrus.New())
	target := func(url string) *TargetConfig {
		return &TargetConfig{Name: "web", Type: "http", URL: url, BatchSize: 100, FlushInterval: 60}
	}
	assert.ErrorContains(t, manager.TestTargetConfig(target(answer(http.StatusUnauthorized).URL)), "401",
		"a batch is not sent before the test answers")
	assert.NoError(t, manager.TestTargetConfig(target(answer(http.StatusOK).URL)), "an endpoint on an internal network is reached")
}
