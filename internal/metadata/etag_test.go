package metadata

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsMultipartETag(t *testing.T) {
	for etag, multipart := range map[string]bool{
		"abc-5": true, "a-1": true, "deadbeef-100": true, "a-b-12": true, "abc-99999999999999999999": true,
		"abc": false, "abc-": false, "-5": false, "abc-foo": false, "abc-+5": false, "abc-5x": false, "": false,
	} {
		assert.Equal(t, multipart, IsMultipartETag(etag), "etag=%q", etag)
	}
}
