package acl

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The x-amz-grant-* headers are read as AWS writes them, quotes optional.
func TestHeaderGrants(t *testing.T) {
	h := http.Header{}
	h.Set("x-amz-grant-read", `id="a", uri="`+GroupAllUsers+`"`)
	h.Set("x-amz-grant-write-acp", "id=b")
	grants, err := HeaderGrants(h)
	require.NoError(t, err)
	assert.Equal(t, []Grant{
		{Grantee: Grantee{Type: GranteeTypeCanonicalUser, ID: "a"}, Permission: PermissionRead},
		{Grantee: Grantee{Type: GranteeTypeGroup, URI: GroupAllUsers}, Permission: PermissionRead},
		{Grantee: Grantee{Type: GranteeTypeCanonicalUser, ID: "b"}, Permission: PermissionWriteACP},
	}, grants)
	assert.True(t, HasHeaderGrants(h))
	assert.False(t, HasHeaderGrants(http.Header{"X-Amz-Acl": {"private"}}))
	assert.True(t, HasHeaderGrants(http.Header{"X-Amz-Grant-Read": {"", "id=a"}}), "an empty one hides no other")

	for value, want := range map[string]error{
		"a":                                   ErrInvalidGrantHeader,
		"id=":                                 ErrInvalidGrantHeader,
		"id=a,":                               ErrInvalidGrantHeader,
		`uri="http://example.com/everyone"`:   ErrInvalidGrantHeader,
		`emailAddress="a@example.com"`:        ErrGrantByEmail,
		strings.Repeat("id=a,", 100) + "id=a": ErrInvalidGrantHeader,
	} {
		_, err := HeaderGrants(http.Header{"X-Amz-Grant-Read": {value}})
		assert.ErrorIs(t, err, want, value)
	}
}
