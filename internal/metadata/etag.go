package metadata

import "strings"

// IsMultipartETag reports the "<md5>-<parts>" shape S3 gives an object
// assembled from parts. Only a trailing "-<digits>" counts: an ETag may carry
// hyphens for other reasons.
func IsMultipartETag(etag string) bool {
	dash := strings.LastIndex(etag, "-")
	if dash <= 0 || dash == len(etag)-1 {
		return false
	}
	return strings.Trim(etag[dash+1:], "0123456789") == ""
}
