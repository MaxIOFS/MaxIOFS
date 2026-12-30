package acl

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

var (
	// ErrInvalidGrantHeader is an x-amz-grant-* header that cannot be read.
	ErrInvalidGrantHeader = errors.New("invalid x-amz-grant header")
	// ErrGrantByEmail is a grant to an email address: no account is known by it.
	ErrGrantByEmail = errors.New("the email address you provided does not match any account on record")
)

// maxGrants is how many grants an ACL can have, as in AWS.
const maxGrants = 100

type grantHeader struct {
	name       string
	permission Permission
}

var grantHeaders = []grantHeader{
	{"x-amz-grant-read", PermissionRead},
	{"x-amz-grant-write", PermissionWrite},
	{"x-amz-grant-read-acp", PermissionReadACP},
	{"x-amz-grant-write-acp", PermissionWriteACP},
	{"x-amz-grant-full-control", PermissionFullControl},
}

// HasHeaderGrants reports whether a request grants permissions by header.
func HasHeaderGrants(h http.Header) bool {
	return slices.ContainsFunc(grantHeaders, func(g grantHeader) bool { return strings.Join(h.Values(g.name), "") != "" })
}

// HeaderGrants are the grants of the x-amz-grant-* headers of a request, each
// a list of grantees: id="...", uri="...".
func HeaderGrants(h http.Header) ([]Grant, error) {
	var grants []Grant
	for _, header := range grantHeaders {
		for _, value := range h.Values(header.name) {
			for _, item := range strings.Split(value, ",") {
				grantee, err := headerGrantee(item)
				if err != nil {
					return nil, err
				}
				grants = append(grants, Grant{Grantee: grantee, Permission: header.permission})
			}
		}
	}
	if len(grants) > maxGrants {
		return nil, fmt.Errorf("%w: an ACL can have up to %d grants", ErrInvalidGrantHeader, maxGrants)
	}
	return grants, nil
}

func headerGrantee(item string) (Grantee, error) {
	kind, value, _ := strings.Cut(strings.TrimSpace(item), "=")
	value = strings.Trim(strings.TrimSpace(value), `"`)
	switch kind = strings.ToLower(strings.TrimSpace(kind)); {
	case value == "":
	case kind == "id":
		return Grantee{Type: GranteeTypeCanonicalUser, ID: value}, nil
	case kind == "emailaddress":
		return Grantee{}, ErrGrantByEmail
	case kind == "uri" && slices.Contains([]string{GroupAllUsers, GroupAuthenticatedUsers, GroupLogDelivery}, value):
		return Grantee{Type: GranteeTypeGroup, URI: value}, nil
	}
	return Grantee{}, fmt.Errorf("%w: %q is not a grantee", ErrInvalidGrantHeader, item)
}
