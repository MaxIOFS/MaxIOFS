package s3compat

import (
	"net/http"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tags of an object and of a bucket are listed by key, the same every time.
func TestTagsAreListedInOneOrder(t *testing.T) {
	env := setupPresignedPostEnv(t)
	defer env.cleanup()
	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/tags", nil, nil).Code)
	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/tags/a", []byte("a"), nil).Code)
	sent := []byte(formTagging("e", "1", "b", "2", "d", "3", "a", "4", "c", "5", "f", "6"))
	want := []string{"<Key>a", "<Key>b", "<Key>c", "<Key>d", "<Key>e", "<Key>f"}
	for _, path := range []string{"/tags/a?tagging", "/tags?tagging"} {
		require.Less(t, env.sendSigned("PUT", path, sent, nil).Code, 300, path)
		for range 5 {
			assert.Equal(t, want, regexp.MustCompile("<Key>.").FindAllString(env.sendSigned("GET", path, nil, nil).Body.String(), -1), path)
		}
	}
}
