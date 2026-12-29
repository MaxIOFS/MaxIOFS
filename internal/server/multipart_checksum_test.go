package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func b64Sum(h hash.Hash, chunks ...[]byte) string {
	for _, c := range chunks {
		h.Write(c)
	}
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func rawSum(h hash.Hash, data []byte) []byte {
	h.Write(data)
	return h.Sum(nil)
}

// checksumBucket is a bucket and the client of its owner.
func checksumBucket(t *testing.T) (*s3.Client, *string) {
	t.Helper()
	s := newClusterTestNode(t)
	ctx := context.Background()
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "tenant-acme", Name: "acme", Status: auth.TenantStatusActive}))
	client := userSDKClient(t, s, "acme-owner", "tenant-acme", auth.RoleTenantAdmin)
	name := aws.String("sums")
	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: name})
	require.NoError(t, err)
	return client, name
}

func errorCode(t *testing.T, err error) string {
	t.Helper()
	var apiErr interface{ ErrorCode() string }
	require.ErrorAs(t, err, &apiErr)
	return apiErr.ErrorCode()
}

// The checksum of an object written in parts is the one AWS documents, at
// every step: creation, parts, listing, completion, reads whole and by part,
// GetObjectAttributes and a copy.
func TestAMultipartUploadKeepsItsChecksum(t *testing.T) {
	client, name := checksumBucket(t)
	ctx := context.Background()
	chunks := [][]byte{bytes.Repeat([]byte("a"), 5<<20), []byte("the end")}
	whole := bytes.Join(chunks, nil)
	crc32c := func() hash.Hash { return crc32.New(crc32.MakeTable(crc32.Castagnoli)) }
	crc64 := func() hash.Hash { return object.NewChecksumHasher("CRC64NVME") }

	for _, c := range []struct {
		algorithm types.ChecksumAlgorithm
		asked     types.ChecksumType
		kind      types.ChecksumType
		hash      func() hash.Hash
		of        func(p types.CompletedPart) *string
		give      func(in *s3.CompleteMultipartUploadInput, v string)
		head      func(o *s3.HeadObjectOutput) *string
	}{
		{types.ChecksumAlgorithmSha256, "", types.ChecksumTypeComposite, sha256.New,
			func(p types.CompletedPart) *string { return p.ChecksumSHA256 },
			func(in *s3.CompleteMultipartUploadInput, v string) { in.ChecksumSHA256 = &v },
			func(o *s3.HeadObjectOutput) *string { return o.ChecksumSHA256 }},
		{types.ChecksumAlgorithmCrc32c, "", types.ChecksumTypeComposite, crc32c,
			func(p types.CompletedPart) *string { return p.ChecksumCRC32C },
			func(in *s3.CompleteMultipartUploadInput, v string) { in.ChecksumCRC32C = &v },
			func(o *s3.HeadObjectOutput) *string { return o.ChecksumCRC32C }},
		{types.ChecksumAlgorithmCrc32c, types.ChecksumTypeFullObject, types.ChecksumTypeFullObject, crc32c,
			func(p types.CompletedPart) *string { return p.ChecksumCRC32C },
			func(in *s3.CompleteMultipartUploadInput, v string) { in.ChecksumCRC32C = &v },
			func(o *s3.HeadObjectOutput) *string { return o.ChecksumCRC32C }},
		{types.ChecksumAlgorithmCrc64nvme, "", types.ChecksumTypeFullObject, crc64,
			func(p types.CompletedPart) *string { return p.ChecksumCRC64NVME },
			func(in *s3.CompleteMultipartUploadInput, v string) { in.ChecksumCRC64NVME = &v },
			func(o *s3.HeadObjectOutput) *string { return o.ChecksumCRC64NVME }},
	} {
		label := string(c.algorithm) + " " + string(c.kind)
		key := aws.String(strings.ReplaceAll(label, " ", "-"))
		want := b64Sum(c.hash(), whole)
		if c.kind == types.ChecksumTypeComposite {
			want = b64Sum(c.hash(), rawSum(c.hash(), chunks[0]), rawSum(c.hash(), chunks[1])) + "-2"
		}

		up, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: name, Key: key, ChecksumAlgorithm: c.algorithm, ChecksumType: c.asked})
		require.NoError(t, err, label)
		assert.Equal(t, c.algorithm, up.ChecksumAlgorithm, label)
		assert.Equal(t, c.kind, up.ChecksumType, label)

		var parts []types.CompletedPart
		for i, chunk := range chunks {
			n := aws.Int32(int32(i + 1))
			_, err := client.UploadPart(ctx, &s3.UploadPartInput{Bucket: name, Key: key, UploadId: up.UploadId, PartNumber: n,
				Body: bytes.NewReader(chunk), ChecksumAlgorithm: c.algorithm})
			require.NoError(t, err, label)
		}
		listed, err := client.ListParts(ctx, &s3.ListPartsInput{Bucket: name, Key: key, UploadId: up.UploadId})
		require.NoError(t, err)
		assert.Equal(t, c.algorithm, listed.ChecksumAlgorithm, label)
		assert.Equal(t, c.kind, listed.ChecksumType, label)
		require.Len(t, listed.Parts, 2)
		for i, p := range listed.Parts {
			done := types.CompletedPart{PartNumber: p.PartNumber, ETag: p.ETag, ChecksumCRC32C: p.ChecksumCRC32C, ChecksumCRC64NVME: p.ChecksumCRC64NVME, ChecksumSHA256: p.ChecksumSHA256}
			assert.Equal(t, b64Sum(c.hash(), chunks[i]), aws.ToString(c.of(done)), label)
			parts = append(parts, done)
		}

		complete := func(edit func(in *s3.CompleteMultipartUploadInput)) (*s3.CompleteMultipartUploadOutput, error) {
			in := &s3.CompleteMultipartUploadInput{Bucket: name, Key: key, UploadId: up.UploadId,
				MultipartUpload: &types.CompletedMultipartUpload{Parts: append([]types.CompletedPart(nil), parts...)}}
			edit(in)
			return client.CompleteMultipartUpload(ctx, in)
		}
		_, err = complete(func(in *s3.CompleteMultipartUploadInput) { c.give(in, b64Sum(c.hash(), []byte("other"))) })
		assert.Equal(t, "BadDigest", errorCode(t, err), label)
		_, err = complete(func(in *s3.CompleteMultipartUploadInput) { in.MpuObjectSize = aws.Int64(3) })
		assert.Equal(t, "InvalidRequest", errorCode(t, err), label)
		_, err = complete(func(in *s3.CompleteMultipartUploadInput) {
			in.ChecksumType = types.ChecksumTypeComposite
			if c.kind == types.ChecksumTypeComposite {
				in.ChecksumType = types.ChecksumTypeFullObject
			}
		})
		assert.Equal(t, "BadDigest", errorCode(t, err), label)
		_, err = complete(func(in *s3.CompleteMultipartUploadInput) {
			p := &in.MultipartUpload.Parts[0]
			p.ChecksumSHA256, p.ChecksumCRC32C, p.ChecksumCRC64NVME = parts[1].ChecksumSHA256, parts[1].ChecksumCRC32C, parts[1].ChecksumCRC64NVME
		})
		assert.Equal(t, "InvalidPart", errorCode(t, err), label)
		_, err = client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: name, Key: key})
		assert.Error(t, err, "no completion refused left an object: %s", label)

		for range 2 { // the second is a client whose first answer was lost
			out, err := complete(func(in *s3.CompleteMultipartUploadInput) {
				c.give(in, want)
				in.ChecksumType, in.MpuObjectSize = c.kind, aws.Int64(int64(len(whole)))
			})
			require.NoError(t, err, label)
			assert.Equal(t, c.kind, out.ChecksumType, label)
			assert.Equal(t, want, aws.ToString(c.head(&s3.HeadObjectOutput{ChecksumSHA256: out.ChecksumSHA256, ChecksumCRC32C: out.ChecksumCRC32C, ChecksumCRC64NVME: out.ChecksumCRC64NVME})), label)
		}

		head, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: name, Key: key, ChecksumMode: types.ChecksumModeEnabled})
		require.NoError(t, err)
		assert.Equal(t, want, aws.ToString(c.head(head)), label)
		assert.Equal(t, c.kind, head.ChecksumType, label)
		head, err = client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: name, Key: key, ChecksumMode: types.ChecksumModeEnabled, PartNumber: aws.Int32(2)})
		require.NoError(t, err)
		assert.Equal(t, b64Sum(c.hash(), chunks[1]), aws.ToString(c.head(head)), label)
		assert.Equal(t, int32(2), aws.ToInt32(head.PartsCount), label)
		got, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: name, Key: key, ChecksumMode: types.ChecksumModeEnabled})
		require.NoError(t, err)
		body, err := io.ReadAll(got.Body)
		require.NoError(t, err, "the SDK checks the body: %s", label)
		assert.True(t, bytes.Equal(whole, body), label)

		attributes, err := client.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{Bucket: name, Key: key, MaxParts: aws.Int32(1), PartNumberMarker: aws.String("1"),
			ObjectAttributes: []types.ObjectAttributes{types.ObjectAttributesChecksum, types.ObjectAttributesObjectParts}})
		require.NoError(t, err)
		assert.Equal(t, c.kind, attributes.Checksum.ChecksumType, label)
		assert.Equal(t, int32(2), aws.ToInt32(attributes.ObjectParts.TotalPartsCount), label)
		assert.False(t, aws.ToBool(attributes.ObjectParts.IsTruncated), label)
		require.Len(t, attributes.ObjectParts.Parts, 1, label)
		assert.Equal(t, int64(7), aws.ToInt64(attributes.ObjectParts.Parts[0].Size), label)
		first, err := client.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{Bucket: name, Key: key, MaxParts: aws.Int32(1),
			ObjectAttributes: []types.ObjectAttributes{types.ObjectAttributesObjectParts}})
		require.NoError(t, err)
		assert.True(t, aws.ToBool(first.ObjectParts.IsTruncated), label)
		assert.Equal(t, "1", aws.ToString(first.ObjectParts.NextPartNumberMarker), label)

		// A copy is written whole: its checksum is of all its bytes.
		copied, err := client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: name, Key: aws.String("copy"), CopySource: aws.String(*name + "/" + *key)})
		require.NoError(t, err)
		r := copied.CopyObjectResult
		assert.Equal(t, types.ChecksumTypeFullObject, r.ChecksumType, label)
		assert.Equal(t, b64Sum(c.hash(), whole), aws.ToString(c.head(&s3.HeadObjectOutput{ChecksumSHA256: r.ChecksumSHA256, ChecksumCRC32C: r.ChecksumCRC32C, ChecksumCRC64NVME: r.ChecksumCRC64NVME})), label)
	}
}

// What S3 does not take together is refused, and a part copied takes the
// checksum of its upload.
func TestTheChecksumsAnUploadRefuses(t *testing.T) {
	client, name := checksumBucket(t)
	ctx := context.Background()
	key := aws.String("k")
	for _, c := range []struct {
		algorithm types.ChecksumAlgorithm
		kind      types.ChecksumType
	}{
		{types.ChecksumAlgorithmSha256, types.ChecksumTypeFullObject},
		{types.ChecksumAlgorithmSha1, types.ChecksumTypeFullObject},
		{types.ChecksumAlgorithmCrc64nvme, types.ChecksumTypeComposite},
		{types.ChecksumAlgorithmCrc32, "WHOLE"},
		{"CRC16", ""},
	} {
		_, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: name, Key: key, ChecksumAlgorithm: c.algorithm, ChecksumType: c.kind})
		assert.Equal(t, "InvalidRequest", errorCode(t, err), fmt.Sprint(c))
	}

	up, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: name, Key: key, ChecksumAlgorithm: types.ChecksumAlgorithmSha256})
	require.NoError(t, err)
	_, err = client.UploadPart(ctx, &s3.UploadPartInput{Bucket: name, Key: key, UploadId: up.UploadId, PartNumber: aws.Int32(1),
		Body: strings.NewReader("x"), ChecksumAlgorithm: types.ChecksumAlgorithmCrc32})
	assert.Equal(t, "InvalidRequest", errorCode(t, err), "another algorithm than the upload's")

	_, err = client.PutObject(ctx, &s3.PutObjectInput{Bucket: name, Key: aws.String("src"), Body: strings.NewReader("hello")})
	require.NoError(t, err)
	copied, err := client.UploadPartCopy(ctx, &s3.UploadPartCopyInput{Bucket: name, Key: key, UploadId: up.UploadId, PartNumber: aws.Int32(1), CopySource: aws.String("sums/src")})
	require.NoError(t, err)
	assert.Equal(t, b64Sum(sha256.New(), []byte("hello")), aws.ToString(copied.CopyPartResult.ChecksumSHA256))
}
