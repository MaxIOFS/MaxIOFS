package object

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"strings"

	"github.com/maxiofs/maxiofs/internal/metadata"
)

// The checksum types of an object written in parts: of the checksums of its
// parts, or of all its bytes.
const (
	ChecksumComposite  = "COMPOSITE"
	ChecksumFullObject = "FULL_OBJECT"
)

// ErrInvalidChecksumRequest: checksum headers S3 does not take together.
var ErrInvalidChecksumRequest = errors.New("invalid checksum request")

// uploadChecksum is the checksum an upload is created to have, "" for none:
// CRC64NVME covers the whole object, SHA-1 and SHA-256 the parts' checksums,
// and CRC-32 and CRC-32C either, the parts' unless asked.
func uploadChecksum(headers http.Header) (algorithm, kind string, err error) {
	algorithm = strings.ToUpper(headers.Get("x-amz-checksum-algorithm"))
	kind = strings.ToUpper(headers.Get("x-amz-checksum-type"))
	if algorithm == "" {
		if kind != "" {
			return "", "", fmt.Errorf("%w: x-amz-checksum-type needs x-amz-checksum-algorithm", ErrInvalidChecksumRequest)
		}
		return "", "", nil
	}
	if NewChecksumHasher(algorithm) == nil {
		return "", "", fmt.Errorf("%w: %s", ErrUnknownChecksum, algorithm)
	}
	if kind == "" {
		kind = ChecksumComposite
		if algorithm == "CRC64NVME" {
			kind = ChecksumFullObject
		}
	}
	switch {
	case kind == ChecksumComposite && algorithm != "CRC64NVME":
	case kind == ChecksumFullObject && strings.HasPrefix(algorithm, "CRC"):
	default:
		return "", "", fmt.Errorf("%w: the %s checksum type cannot be used with %s", ErrInvalidChecksumRequest, kind, algorithm)
	}
	return algorithm, kind, nil
}

// partChecksum takes the checksum of a part as it is read.
type partChecksum struct {
	io.Reader
	algorithm string
	hash      hash.Hash
}

func (p *partChecksum) sum() (algorithm, value string) {
	return p.algorithm, base64.StdEncoding.EncodeToString(p.hash.Sum(nil))
}

// partChecksumOf takes the checksum of the part in data: the one it is sent
// with, checked already, or the one its upload was created to have. Nil when
// neither; a part sent with another than its upload's is refused.
func partChecksumOf(data io.Reader, algorithm string) (*partChecksum, error) {
	if sent, ok := data.(*digestCheckingReader); ok && sent.checksum != nil {
		if algorithm != "" && sent.algorithm != algorithm {
			return nil, fmt.Errorf("%w: Checksum Type mismatch occurred, expected checksum Type: %s, actual checksum Type: %s",
				ErrInvalidChecksumRequest, strings.ToLower(algorithm), strings.ToLower(sent.algorithm))
		}
		return &partChecksum{Reader: data, algorithm: sent.algorithm, hash: sent.checksum}, nil
	}
	if algorithm == "" {
		return nil, nil
	}
	h := NewChecksumHasher(algorithm)
	return &partChecksum{Reader: io.TeeReader(data, h), algorithm: algorithm, hash: h}, nil
}

func partFrom(row *metadata.PartMetadata) *Part {
	return &Part{PartNumber: row.PartNumber, ETag: row.ETag, Size: row.Size, LastModified: row.LastModified,
		ChecksumAlgorithm: row.ChecksumAlgorithm, ChecksumValue: row.ChecksumValue}
}

func partSizesOf(rows []*metadata.PartMetadata) []int64 {
	sizes := make([]int64, len(rows))
	for i, row := range rows {
		sizes[i] = row.Size
	}
	return sizes
}

type completionHeadersKey struct{}

// WithCompletionChecksum carries the checksum headers of a completion: its
// object is held to them.
func WithCompletionChecksum(ctx context.Context, headers http.Header) context.Context {
	return context.WithValue(ctx, completionHeadersKey{}, headers.Clone())
}

// completionChecksum is the checksum of the object an upload completes, the
// zero one for none. content takes it of the object's bytes as they are
// stored, when it is of them.
type completionChecksum struct {
	algorithm, value, kind string
	parts                  []byte
	content                hash.Hash
	asked                  string
}

// checksum is the checksum of the object the parts make, held to what the
// completion says of it. One of an upload created without any is not looked
// at, but for CRC64NVME, as in S3.
func (c *completion) checksum(rows []*metadata.PartMetadata, totalSize int64) (*completionChecksum, error) {
	headers, _ := c.ctx.Value(completionHeadersKey{}).(http.Header)
	if size := headers.Get("x-amz-mp-object-size"); size != "" && size != fmt.Sprint(totalSize) {
		return nil, fmt.Errorf("%w: x-amz-mp-object-size is %s and the parts have %d bytes", ErrInvalidChecksumRequest, size, totalSize)
	}
	sum := &completionChecksum{algorithm: c.upload.ChecksumAlgorithm, kind: c.upload.ChecksumType}
	if sum.algorithm == "" {
		sum.kind = ChecksumFullObject
		if headers.Get(ChecksumHeader("CRC64NVME")) != "" {
			sum.algorithm = "CRC64NVME"
		}
	}
	if kind := strings.ToUpper(headers.Get("x-amz-checksum-type")); kind != "" && kind != sum.kind {
		return nil, fmt.Errorf("%w: the upload's checksum type is %s, not %s", ErrBadDigest, sum.kind, kind)
	}
	if sum.algorithm == "" {
		return &completionChecksum{}, nil
	}
	sum.asked = headers.Get(ChecksumHeader(sum.algorithm))
	for _, row := range rows {
		raw, err := base64.StdEncoding.DecodeString(row.ChecksumValue)
		if err != nil || row.ChecksumAlgorithm != sum.algorithm {
			sum.parts = nil
			break
		}
		sum.parts = append(sum.parts, raw...)
	}
	if sum.kind == ChecksumFullObject {
		sum.content = NewChecksumHasher(sum.algorithm)
		return sum, nil
	}
	if sum.parts == nil {
		return nil, fmt.Errorf("a part of the upload has no %s checksum", sum.algorithm)
	}
	h := NewChecksumHasher(sum.algorithm)
	h.Write(sum.parts)
	sum.value = fmt.Sprintf("%s-%d", base64.StdEncoding.EncodeToString(h.Sum(nil)), len(rows))
	return sum, sum.check()
}

// settle ends a checksum taken of the object's bytes, now stored.
func (s *completionChecksum) settle() error {
	if s.content == nil {
		return nil
	}
	s.value = base64.StdEncoding.EncodeToString(s.content.Sum(nil))
	return s.check()
}

func (s *completionChecksum) check() error {
	whole, _, _ := strings.Cut(s.value, "-")
	if s.asked != "" && s.asked != s.value && s.asked != whole {
		return fmt.Errorf("%w: the %s you specified did not match the calculated checksum", ErrBadDigest, s.algorithm)
	}
	return nil
}

func (s *completionChecksum) describe(o *Object) {
	if s.algorithm != "" {
		o.ChecksumAlgorithm, o.ChecksumValue, o.ChecksumType, o.PartChecksums = s.algorithm, s.value, s.kind, s.parts
	}
}

// PartChecksum is the checksum of part n of an object written in parts, ""
// when it is not kept.
func (o *Object) PartChecksum(n int) string {
	h := NewChecksumHasher(o.ChecksumAlgorithm)
	if h == nil || n < 1 || n*h.Size() > len(o.PartChecksums) {
		return ""
	}
	return base64.StdEncoding.EncodeToString(o.PartChecksums[(n-1)*h.Size() : n*h.Size()])
}
