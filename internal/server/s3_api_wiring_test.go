package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/maxiofs/maxiofs/internal/replication"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The S3 API has what the server runs: an inventory is set over S3, and an
// object written to a bucket with a real-time replication rule is queued to
// be replicated.
func TestTheS3APIHasTheServersInventoryAndReplication(t *testing.T) {
	s := newClusterTestNodeWith(t, nil)
	c := sdkClient(t, s)
	ctx := context.Background()
	for _, name := range []string{"wired", "reports"} {
		_, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(name)})
		require.NoError(t, err)
	}

	_, err := c.PutBucketInventoryConfiguration(ctx, &s3.PutBucketInventoryConfigurationInput{
		Bucket: aws.String("wired"), Id: aws.String("daily"),
		InventoryConfiguration: &s3types.InventoryConfiguration{
			Id: aws.String("daily"), IsEnabled: aws.Bool(true),
			IncludedObjectVersions: s3types.InventoryIncludedObjectVersionsCurrent,
			Schedule:               &s3types.InventorySchedule{Frequency: s3types.InventoryFrequencyDaily},
			Destination: &s3types.InventoryDestination{S3BucketDestination: &s3types.InventoryS3BucketDestination{
				Bucket: aws.String("arn:aws:s3:::reports"), Format: s3types.InventoryFormatCsv}},
		},
	})
	require.NoError(t, err, "an inventory is set over S3")
	got, err := c.GetBucketInventoryConfiguration(ctx, &s3.GetBucketInventoryConfigurationInput{Bucket: aws.String("wired"), Id: aws.String("daily")})
	require.NoError(t, err)
	assert.Equal(t, "daily", aws.ToString(got.InventoryConfiguration.Id))

	require.NoError(t, s.replicationManager.CreateRule(ctx, &replication.ReplicationRule{SourceBucket: "wired",
		DestinationEndpoint: "https://s3.example.com", DestinationBucket: "remote", DestinationAccessKey: "AKIAIOSFODNN7EXAMPLE",
		DestinationSecretKey: "a secret key", Mode: replication.ModeRealTime, Enabled: true}))
	_, err = c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("wired"), Key: aws.String("replicated"), Body: strings.NewReader("data")})
	require.NoError(t, err)
	assert.Eventually(t, func() bool {
		var n int
		return s.db.QueryRow(`SELECT COUNT(*) FROM replication_queue WHERE bucket = ? AND object_key = ?`, "wired", "replicated").Scan(&n) == nil && n > 0
	}, 10*time.Second, 20*time.Millisecond, "queued to be replicated")
}

// A configuration S3 has and MaxIOFS does not is answered NotImplemented, as
// is any request for an object's torrent. None of them is taken as the
// operation on the bucket or the object: deleting a metrics configuration of
// an empty bucket does not delete the bucket, nor does setting one answer as
// if it were kept.
func TestAnUnsupportedSubresourceIsNotTheBucketOrTheObject(t *testing.T) {
	s := newClusterTestNodeWith(t, nil)
	c := sdkClient(t, s)
	ctx := context.Background()
	for _, name := range []string{"empty", "full"} {
		_, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(name)})
		require.NoError(t, err)
	}
	_, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("full"), Key: aws.String("kept"), Body: strings.NewReader("the content")})
	require.NoError(t, err)

	notImplemented := func(name string, err error) {
		t.Helper()
		var apiErr smithy.APIError
		if assert.True(t, errors.As(err, &apiErr), "%s: %v", name, err) {
			assert.Equal(t, "NotImplemented", apiErr.ErrorCode(), name)
		}
	}
	b, id := aws.String("empty"), aws.String("c")
	_, err = c.DeleteBucketMetricsConfiguration(ctx, &s3.DeleteBucketMetricsConfigurationInput{Bucket: b, Id: id})
	notImplemented("DeleteBucketMetricsConfiguration", err)
	_, err = c.DeleteBucketAnalyticsConfiguration(ctx, &s3.DeleteBucketAnalyticsConfigurationInput{Bucket: b, Id: id})
	notImplemented("DeleteBucketAnalyticsConfiguration", err)
	_, err = c.DeleteBucketIntelligentTieringConfiguration(ctx, &s3.DeleteBucketIntelligentTieringConfigurationInput{Bucket: b, Id: id})
	notImplemented("DeleteBucketIntelligentTieringConfiguration", err)
	_, err = c.PutBucketMetricsConfiguration(ctx, &s3.PutBucketMetricsConfigurationInput{Bucket: b, Id: id,
		MetricsConfiguration: &s3types.MetricsConfiguration{Id: id}})
	notImplemented("PutBucketMetricsConfiguration", err)
	_, err = c.GetBucketMetricsConfiguration(ctx, &s3.GetBucketMetricsConfigurationInput{Bucket: b, Id: id})
	notImplemented("GetBucketMetricsConfiguration", err)
	_, err = c.ListBucketAnalyticsConfigurations(ctx, &s3.ListBucketAnalyticsConfigurationsInput{Bucket: b})
	notImplemented("ListBucketAnalyticsConfigurations", err)
	_, err = c.GetBucketIntelligentTieringConfiguration(ctx, &s3.GetBucketIntelligentTieringConfigurationInput{Bucket: b, Id: id})
	notImplemented("GetBucketIntelligentTieringConfiguration", err)
	_, err = c.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: b})
	assert.NoError(t, err, "the empty bucket is still there")

	_, err = c.GetObjectTorrent(ctx, &s3.GetObjectTorrentInput{Bucket: aws.String("full"), Key: aws.String("kept")})
	notImplemented("GetObjectTorrent", err)
	creds, err := c.Options().Credentials.Retrieve(ctx)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPut, aws.ToString(c.Options().BaseEndpoint)+"/full/kept?torrent", nil)
	require.NoError(t, err)
	req.Header.Set("x-amz-content-sha256", "UNSIGNED-PAYLOAD")
	require.NoError(t, v4.NewSigner().SignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", time.Now()))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusNotImplemented, resp.StatusCode, "a PUT of an object's torrent")
	read, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("full"), Key: aws.String("kept")})
	require.NoError(t, err)
	body, err := io.ReadAll(read.Body)
	read.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, "the content", string(body), "the object is not written over")
}
