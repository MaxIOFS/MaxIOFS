package auth

import (
	"context"
	"slices"
	"strings"
)

// PolicySet is a user's complete permissions, resolved once. TenantID is the
// account the principal belongs to.
type PolicySet struct {
	UserID        string
	TenantID      string
	Documents     []string
	Actions       []string
	SessionPolicy *Policy
	// adminRole: the principal holds the admin role, which makes one of no
	// tenant a super administrator by itself.
	adminRole bool
}

// AccessRequest is one authorization question: a principal asking to perform an
// action on a resource owned by some tenant.
//
// ResourceTenant is required rather than optional because a tenant is an AWS
// account and an S3 ARN cannot express one: bucket names are global, so
// `arn:aws:s3:::backups` names a bucket called that in every tenant at once.
// AWS resolves the owning account before evaluating, and so does this. An empty
// ResourceTenant is not "unknown" — it names the shared namespace, the buckets
// that belong to no tenant.
type AccessRequest struct {
	Action   string
	Resource string
	Owner    ResourceOwner
	// BucketPolicy is the answer of the policy of the bucket the resource is
	// in, decided by the caller: this package cannot read buckets.
	BucketPolicy BucketPolicyDecision
	// Public reports whether the bucket grants the request to everyone, as a
	// request without credentials is decided; nil when it cannot. Called only
	// when the caller's own permissions refuse.
	Public func() bool
}

func (r AccessRequest) public() bool {
	return r.Public != nil && r.Public()
}

// BucketPolicyDecision is a bucket policy's answer to a request.
type BucketPolicyDecision int

const (
	// BucketPolicyNoMatch: no statement of the policy applies, or there is none.
	BucketPolicyNoMatch BucketPolicyDecision = iota
	// BucketPolicyAllow: a statement allows the request and none denies it.
	BucketPolicyAllow
	// BucketPolicyDeny: a statement denies the request.
	BucketPolicyDeny
)

// ResourceOwner names the account a resource belongs to.
//
// It is a type rather than a string because the two meanings a string would
// carry are not the same: an empty tenant is the shared namespace — the buckets
// that belong to no tenant, which every principal may be granted — while an
// unset field means nobody resolved the owner at all. Left as a string those
// two are identical, so forgetting to fill it in opened the boundary instead of
// closing it. The zero value here is "not stated", and it is refused.
type ResourceOwner struct {
	tenantID string
	stated   bool
}

// OwnedBy names the tenant a resource belongs to. An empty tenant is the shared
// namespace, stated deliberately.
func OwnedBy(tenantID string) ResourceOwner {
	return ResourceOwner{tenantID: tenantID, stated: true}
}

// Allows reports whether the set permits the request.
//
// The account boundary is enforced here rather than by each caller. It is not
// expressible in a policy document, so leaving it to the call sites meant every
// new one had to remember it, and the ones that forgot read across tenants.
//
// As in AWS, the bucket policy and the principal's policies decide together: a
// Deny in either refuses, an Allow in either grants. The account boundary and a
// session policy bound both.
func (p *PolicySet) Allows(req AccessRequest) bool {
	return p.Refusal(req) == ""
}

// Refusal is why the set refuses the request; empty when it permits it.
func (p *PolicySet) Refusal(req AccessRequest) string {
	if p == nil {
		return "the caller's permissions were not resolved"
	}
	// An owner nobody resolved is not a resource anybody may reach.
	if !req.Owner.stated {
		return "the tenant of the bucket is not known"
	}
	// Another account reaches only what the bucket grants everyone, and only
	// with a permission of its own, as AWS decides a request between accounts.
	crossing := p.accountRefusal(req)
	if crossing != "" && !req.public() {
		return crossing
	}
	if req.BucketPolicy == BucketPolicyDeny {
		return "the bucket policy denies it"
	}
	if !EvaluateSessionPolicy(p.SessionPolicy, req.Action, req.Resource) {
		return "the session policy does not allow it"
	}
	allowed, denied := evaluateIAMDocuments(p.Documents, req.Action, req.Resource)
	switch {
	case denied:
		return "a policy of the caller denies it"
	case allowed:
		return ""
	case crossing != "":
		return crossing + ", and no policy of the caller allows it"
	case req.BucketPolicy != BucketPolicyAllow && !req.public():
		return "no policy of the caller or of the bucket allows it"
	}
	return ""
}

// AllowsOwnAccount answers for a resource that belongs to no tenant — the
// shared namespace, or a permission that names no bucket at all.
func (p *PolicySet) AllowsOwnAccount(action, resource string) bool {
	if p == nil {
		return false
	}
	return p.Allows(AccessRequest{Action: action, Resource: resource, Owner: OwnedBy(p.TenantID)})
}

// accountRefusal is why the principal may not touch the resource's account at
// all, before any policy is consulted; empty when it may.
//
// Same account: yes. The shared namespace belongs only to tenant-less
// principals. Otherwise only a super administrator, and only to read — the audit
// view of another tenant.
func (p *PolicySet) accountRefusal(req AccessRequest) string {
	owner := req.Owner.tenantID
	if p.TenantID == owner {
		return ""
	}
	if owner == "" {
		return "the bucket belongs to no tenant and the caller to tenant " + p.TenantID
	}
	// A principal that belongs to an account never leaves it, whatever its own
	// policies say. Reaching into another account is not something an identity
	// policy can grant itself — that is what makes the boundary a boundary.
	if p.TenantID != "" {
		return "the bucket belongs to tenant " + owner + " and the caller to tenant " + p.TenantID
	}
	if !p.adminRole && !namesOnEveryResource(p.Documents, ActionSuperAdmin) {
		return "the bucket belongs to tenant " + owner
	}
	if !ReadOnlyAuditAction(req.Action) {
		return "the bucket belongs to tenant " + owner + ": a global administrator only reads it"
	}
	return ""
}

// AllowsAnywhere reports whether the set permits an action on any resource.
// Each candidate resource is judged against the whole set, so a Deny in one
// document beats an Allow in another.
func (p *PolicySet) AllowsAnywhere(action string) bool {
	if p == nil {
		return false
	}

	if p.SessionPolicy == nil {
		for _, permitted := range p.Actions {
			if stsWildcardMatch(strings.ToLower(permitted), strings.ToLower(action)) {
				return true
			}
		}
	}

	var resources []string
	if p.SessionPolicy != nil {
		for _, statement := range p.SessionPolicy.Statement {
			if statement.Effect == EffectAllow && stsActionMatches(statement.Action, action) {
				resources = append(resources, policyStringValues(statement.Resource)...)
			}
		}
	}
	for _, doc := range p.Documents {
		resources = append(resources, allowedResourcesFor(doc, action)...)
	}
	seen := make(map[string]bool)
	for _, resource := range resources {
		probe := probeResource(resource)
		if seen[probe] {
			continue
		}
		seen[probe] = true

		if EvaluateSessionPolicy(p.SessionPolicy, action, probe) && EvaluateIAMDocuments(p.Documents, action, probe) {
			return true
		}
	}
	return false
}

// probeResource turns a resource pattern into a concrete ARN the evaluator can
// judge. A pattern is not a resource: "arn:aws:s3:::data/*" matches keys, so a
// key is what has to be tested against the Deny statements in the set.
func probeResource(resource string) string {
	if resource == "*" {
		return "arn:aws:s3:::probe/probe"
	}
	if strings.HasSuffix(resource, "*") {
		return strings.TrimSuffix(resource, "*") + "probe"
	}
	return resource
}

// allowedResourcesFor returns the resource patterns a document allows an action
// on, which is how "anywhere" is answered without knowing the bucket up front.
func allowedResourcesFor(document, action string) []string {
	policy, err := ParseIAMPolicy(document, IAMMaxManagedPolicyBytes)
	if err != nil {
		return nil
	}

	var resources []string
	for _, st := range policy.Statement {
		if st.Effect != EffectAllow || !stsActionMatches(st.Action, action) {
			continue
		}
		resources = append(resources, policyStringValues(st.Resource)...)
	}
	return resources
}

type policySetContextKey struct{}

// WithPolicySet carries a resolved set on the request context.
func WithPolicySet(ctx context.Context, set *PolicySet) context.Context {
	return context.WithValue(ctx, policySetContextKey{}, set)
}

// PolicySetFromContext returns the set resolved for this request, if any.
func PolicySetFromContext(ctx context.Context) (*PolicySet, bool) {
	set, ok := ctx.Value(policySetContextKey{}).(*PolicySet)
	return set, ok && set != nil
}

// resolvePolicySet returns the user's permissions, preferring the set already
// resolved for this request.
func (am *authManager) resolvePolicySet(ctx context.Context, userID string, roles []string) (*PolicySet, error) {
	if set, ok := PolicySetFromContext(ctx); ok && set.UserID == userID {
		return set, nil
	}

	// No set on the context: a console handler, an internal caller, or a code
	// path that runs outside a request. Resolve it directly.
	if len(roles) == 0 {
		user, err := am.store.GetUserByID(userID)
		if err != nil {
			return nil, err
		}
		roles = user.Roles
	}

	return am.buildPolicySet(userID, roles)
}

// ResolvePolicySet resolves a user's complete permissions: a set of the
// caller's own, from the cache while the auth tables are as they were read.
func (am *authManager) ResolvePolicySet(ctx context.Context, user *User) (*PolicySet, error) {
	if user == nil {
		return nil, ErrUserNotFound
	}
	generation, cached := am.authGeneration(ctx)
	key := policySetKey(user)
	if cached {
		if set, ok := am.cache.set(generation, key); ok {
			return set.copy(), nil
		}
	}
	set, err := am.buildPolicySetFor(user.ID, user.Roles, user.TenantID)
	if err != nil {
		return nil, err
	}
	if cached {
		am.cache.keepSet(generation, key, set.copy())
	}
	return set, nil
}

// buildPolicySet resolves both views for a caller holding only an identifier,
// so the principal's account comes from the stored row.
func (am *authManager) buildPolicySet(userID string, roles []string) (*PolicySet, error) {
	tenantID := ""
	if user, err := am.store.GetUserByID(userID); err == nil && user != nil {
		tenantID = user.TenantID
		if len(roles) == 0 {
			roles = user.Roles
		}
	}
	return am.buildPolicySetFor(userID, roles, tenantID)
}

// buildPolicySetFor resolves both views, with the tenant given explicitly.
// An empty tenantID means "look it up", which is what a caller holding only an
// identifier can do.
func (am *authManager) buildPolicySetFor(userID string, roles []string, tenantID string) (*PolicySet, error) {
	documents, err := am.store.EffectivePolicyDocumentsInTenant(userID, roles, tenantID)
	if err != nil {
		return nil, err
	}
	actions := ActionsFromDocuments(documents)

	// tenantID is the principal's account, taken as given: a caller holding the
	// user knows it, and an empty value means the shared namespace rather than
	// "unresolved". Guessing it from the stored row would override a caller
	// that deliberately asks about a tenant-less identity.
	return &PolicySet{UserID: userID, TenantID: tenantID, Documents: documents, Actions: actions,
		adminRole: slices.Contains(roles, RoleAdmin)}, nil
}

// ReadOnlyAuditAction reports whether an action only observes. It is the set a
// super administrator may use across an account boundary.
func ReadOnlyAuditAction(action string) bool {
	switch action {
	case ActionListAllMyBuckets,
		ActionGetBucketQuota,
		ActionListBucket,
		ActionListBucketVersions,
		ActionListBucketMultipartUploads,
		ActionListMultipartUploadParts,
		ActionGetBucketLocation,
		ActionGetBucketVersioning,
		ActionGetBucketPolicy,
		ActionGetBucketPolicyStatus,
		ActionGetBucketLifecycle,
		ActionGetBucketCORS,
		ActionGetBucketTagging,
		ActionGetBucketAcl,
		ActionGetBucketObjectLockConfiguration,
		ActionGetBucketReplication,
		ActionGetBucketEncryption,
		ActionGetBucketLogging,
		ActionGetBucketWebsite,
		ActionGetBucketNotification,
		ActionGetBucketPublicAccess,
		ActionGetBucketOwnership,
		ActionGetBucketInventory,
		ActionGetAccelerate,
		ActionGetRequestPayment,
		ActionGetObject,
		ActionGetObjectVersion,
		ActionGetObjectAcl,
		ActionGetObjectTagging,
		ActionGetObjectRetention,
		ActionGetObjectLegalHold:
		return true
	}
	return false
}
