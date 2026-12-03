package s3compat

import (
	"errors"
	"fmt"
	"syscall"
	"testing"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/stretchr/testify/assert"
)

// A completion that failed answers the S3 error of its cause, wrapped or not;
// one of another cause is an internal error.
func TestACompletionThatFailedAnswersItsCause(t *testing.T) {
	for cause, code := range map[error]string{
		object.ErrInvalidUploadID:        "NoSuchUpload",
		object.ErrUploadNotFound:         "NoSuchUpload",
		object.ErrInvalidPart:            "InvalidPart",
		object.ErrInvalidPartOrder:       "InvalidPartOrder",
		object.ErrPreconditionFailed:     "PreconditionFailed",
		object.ErrObjectNotFound:         "NoSuchKey",
		object.ErrBucketNotFound:         "NoSuchBucket",
		cluster.ErrClusterDegraded:       "ServiceUnavailable",
		object.ErrBucketQuotaExceeded:    "QuotaExceeded",
		auth.ErrStorageQuotaExceeded:     "QuotaExceeded",
		object.ErrDiskFull:               "InsufficientStorage",
		syscall.ENOSPC:                   "InsufficientStorage",
		errors.New("the disk went away"): "InternalError",
	} {
		assert.Equal(t, code, completionErrorCode(cause), "%v", cause)
		assert.Equal(t, code, completionErrorCode(fmt.Errorf("completing: %w", cause)), "%v, wrapped", cause)
	}
}
