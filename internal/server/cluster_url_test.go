package server

import (
	"testing"

	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/stretchr/testify/assert"
)

// The other nodes reach this one at the public API URL's host on the cluster
// port; with no cluster port set, at the public API URL.
func TestTheClusterURLIsThePublicHostOnTheClusterPort(t *testing.T) {
	for listen, want := range map[string]string{
		"":             "https://s3.example.test:8443",
		":8082":        "https://s3.example.test:8082",
		"0.0.0.0:9000": "https://s3.example.test:9000",
		"7000":         "https://s3.example.test:7000",
	} {
		cfg := &config.Config{PublicAPIURL: "https://s3.example.test:8443", ClusterListen: listen}
		assert.Equal(t, want, clusterURLOf(cfg), "cluster_listen %q", listen)
	}
}
