package s3compat

import (
	"context"
	"errors"
	"net/http"

	"github.com/maxiofs/maxiofs/internal/acl"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/sirupsen/logrus"
)

var errTwoHeaderACLs = errors.New("Specifying both Canned ACLs and Header Grants is not allowed") //nolint:staticcheck // AWS's message

// headerACL is the ACL the headers of a request ask for, owned by the caller:
// a canned one or the grants of x-amz-grant-*; nil when they ask for none.
func headerACL(ctx context.Context, header http.Header) (*acl.ACL, error) {
	canned, granted := header.Get("x-amz-acl"), acl.HasHeaderGrants(header)
	if canned == "" && !granted {
		return nil, nil
	}
	if canned != "" && granted {
		return nil, errTwoHeaderACLs
	}
	asked := &acl.ACL{Owner: acl.Owner{ID: "maxiofs", DisplayName: "MaxIOFS"}, CannedACL: canned}
	if user, ok := auth.GetUserFromContext(ctx); ok && user != nil {
		asked.Owner = acl.Owner{ID: user.ID, DisplayName: user.Username}
	}
	if granted {
		var err error
		asked.Grants, err = acl.HeaderGrants(header)
		return asked, err
	}
	if !acl.IsValidCannedACL(canned) {
		return nil, acl.ErrInvalidCannedACL
	}
	asked.Grants = acl.GetCannedACLGrants(canned, asked.Owner.ID, asked.Owner.DisplayName)
	return asked, nil
}

// onlyForOwner reports whether asked leaves everything to ownerID, the only
// ACL a bucket whose ACLs are off takes.
func onlyForOwner(asked *acl.ACL, ownerID string) bool {
	if asked.CannedACL != "" {
		return acl.OwnerOnlyCannedACL(asked.CannedACL)
	}
	for _, g := range asked.Grants {
		if g.Grantee.ID != ownerID || g.Permission != acl.PermissionFullControl {
			return false
		}
	}
	return true
}

// writeHeaderACLError answers an error of headerACL.
func (h *Handler) writeHeaderACLError(w http.ResponseWriter, r *http.Request, resource string, err error) {
	code, message := "InvalidArgument", err.Error()
	switch {
	case errors.Is(err, acl.ErrInvalidCannedACL):
		message = "Invalid canned ACL: " + r.Header.Get("x-amz-acl")
	case errors.Is(err, acl.ErrGrantByEmail):
		code = "UnresolvableGrantByEmailAddress"
	case errors.Is(err, errTwoHeaderACLs):
		code = "InvalidRequest"
	}
	h.writeError(w, code, message, resource, r)
}

// requireACLHeaderAllowed is requireACLAllowed and requirePublicACLAllowed for
// the ACL the headers of a write ask for.
func (h *Handler) requireACLHeaderAllowed(w http.ResponseWriter, r *http.Request, bucketName, objectKey string) bool {
	asked, err := headerACL(r.Context(), r.Header)
	switch {
	case errors.Is(err, acl.ErrInvalidCannedACL):
		return h.requireACLAllowed(w, r, bucketName, objectKey, false)
	case err != nil:
		h.writeHeaderACLError(w, r, objectKey, err)
		return false
	case asked == nil:
		return true
	}
	owner := h.bucketOwner(r.Context(), h.resolveBucketTenantID(r, bucketName), bucketName)
	return h.requireACLAllowed(w, r, bucketName, objectKey, onlyForOwner(asked, owner.ID)) &&
		h.requirePublicACLAllowed(w, r, bucketName, objectKey, asked.IsPublic())
}

// applyHeaderACL gives an object just written the ACL its headers ask for.
func (h *Handler) applyHeaderACL(ctx context.Context, bucketPath, objectKey string, header http.Header) {
	asked, err := headerACL(ctx, header)
	if err == nil && asked == nil {
		return
	}
	if err == nil {
		err = h.objectManager.SetObjectACL(ctx, bucketPath, objectKey, objectACLOf(asked))
	}
	if err != nil {
		logrus.WithFields(logrus.Fields{"bucketPath": bucketPath, "object": objectKey}).WithError(err).Warn("The ACL of a write was not applied")
	}
}

// objectACLOf is a as an object keeps it.
func objectACLOf(a *acl.ACL) *object.ACL {
	kept := &object.ACL{Owner: object.Owner{ID: a.Owner.ID, DisplayName: a.Owner.DisplayName}}
	for _, g := range a.Grants {
		kept.Grants = append(kept.Grants, object.Grant{
			Grantee: object.Grantee{
				Type:         string(g.Grantee.Type),
				ID:           g.Grantee.ID,
				DisplayName:  g.Grantee.DisplayName,
				EmailAddress: g.Grantee.EmailAddress,
				URI:          g.Grantee.URI,
			},
			Permission: string(g.Permission),
		})
	}
	return kept
}
