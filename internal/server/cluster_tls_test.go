package server

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Two nodes that serve their S3 API over TLS, with the cluster's own
// certificates between them: a part of an upload started on one is taken by
// the other, and one joined without the CA key gets it.
func TestNodesReachEachOtherOverTheClustersTLS(t *testing.T) {
	ctx := context.Background()
	a, b := newClusterTestNode(t), newClusterTestNode(t)
	listen := func() net.Listener {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		return ln
	}
	lnA, lnB := listen(), listen()
	token, err := a.clusterManager.InitializeCluster(ctx, "a", "us-east-1", "https://"+lnA.Addr().String())
	require.NoError(t, err)
	require.NoError(t, b.clusterManager.AcceptClusterJoin(ctx, &cluster.ClusterJoinPackage{NodeID: "node-b", NodeName: "b",
		ClusterToken: token, CACertPEM: a.clusterManager.GetCACertPEM(), CAKeyPEM: a.clusterManager.GetCAKeyPEM(),
		SelfEndpoint: "https://" + lnB.Addr().String(), APIURL: "https://" + lnB.Addr().String()}))
	// Made before each node knows the other, which a user is sent to.
	now := time.Now().Unix()
	for _, s := range []*Server{a, b} {
		require.NoError(t, s.authManager.CreateUser(ctx, &auth.User{ID: routingAdminID, Username: routingAdminID,
			Status: auth.UserStatusActive, Roles: []string{auth.RoleAdmin}, CreatedAt: now, UpdatedAt: now}))
	}
	nodesOfA, err := a.clusterManager.ListNodes(ctx)
	require.NoError(t, err)
	require.NoError(t, b.clusterManager.AddNode(ctx, nodesOfA[0]))
	rowOfB, err := b.clusterManager.GetNode(ctx, "node-b")
	require.NoError(t, err)
	require.NoError(t, a.clusterManager.AddNode(ctx, rowOfB))

	clients := map[*Server]*s3.Client{}
	for s, ln := range map[*Server]net.Listener{a: lnA, b: lnB} {
		_, err := s.db.ExecContext(ctx, `UPDATE cluster_nodes SET health_status = ?, node_token = ?`, cluster.HealthStatusHealthy, token)
		require.NoError(t, err)
		cfg, err := s.clusterManager.GetServerTLSConfig()
		require.NoError(t, err)
		srv := &http.Server{Handler: s.clusterServer.Handler, ReadHeaderTimeout: time.Minute}
		go srv.Serve(tls.NewListener(ln, cfg)) //nolint:errcheck
		t.Cleanup(func() { srv.Close() })
		api := httptest.NewTLSServer(s.httpServer.Handler)
		t.Cleanup(api.Close)
		key, err := s.authManager.GenerateAccessKey(ctx, routingAdminID)
		require.NoError(t, err)
		clients[s] = s3.New(s3.Options{BaseEndpoint: aws.String(api.URL), Region: "us-east-1", UsePathStyle: true, HTTPClient: api.Client(),
			Credentials:      credentials.NewStaticCredentialsProvider(key.AccessKeyID, key.SecretAccessKey, ""),
			RetryMaxAttempts: 1})
	}

	require.NoError(t, a.bucketManager.CreateBucket(ctx, "", "uploads", routingAdminID))
	upload, err := clients[a].CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("uploads"), Key: aws.String("k")})
	require.NoError(t, err)
	_, err = clients[b].UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("uploads"), Key: aws.String("k"), UploadId: upload.UploadId,
		PartNumber: aws.Int32(1), Body: strings.NewReader("data")})
	require.NoError(t, err)
	parts, err := a.objectManager.ListParts(ctx, *upload.UploadId)
	require.NoError(t, err)
	assert.Len(t, parts, 1)

	_, err = b.db.ExecContext(ctx, `UPDATE cluster_config SET ca_key = ''`)
	require.NoError(t, err)
	b.clusterManager.EnsureCAKey(ctx)
	assert.Equal(t, a.clusterManager.GetCAKeyPEM(), b.clusterManager.GetCAKeyPEM())
}
