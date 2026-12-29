package bucket

import (
	"context"
	"errors"
	"maps"
	"net"
	"strings"

	"github.com/maxiofs/maxiofs/internal/auth"
)

// RequestFacts are what bucket policy conditions test about a request.
type RequestFacts struct {
	SourceIP        string
	SecureTransport bool
	// Keys are the request's other condition keys, by name in lower case (see
	// RequestConditionKeys); a key the request lacks is not there.
	Keys map[string][]string
	// VersionID is the version of the object the request names, "" for the latest.
	VersionID string
	// ObjectTags reads the tags of an object, for s3:ExistingObjectTag; none
	// for one that is not there.
	ObjectTags func(ctx context.Context, tenantID, bucketName, key, versionID string) (map[string]string, error)
}

type requestFactsKey struct{}

// WithRequestFacts carries the facts of a request on its context.
func WithRequestFacts(ctx context.Context, facts RequestFacts) context.Context {
	return context.WithValue(ctx, requestFactsKey{}, facts)
}

// RequestFactsFrom returns the facts of the request ctx belongs to.
func RequestFactsFrom(ctx context.Context) RequestFacts {
	facts, _ := ctx.Value(requestFactsKey{}).(RequestFacts)
	return facts
}

// PolicyPrincipals are the names a bucket policy can give a signed user: its
// ID, its user ARN and the account ARN of its tenant, named by tenantName.
func PolicyPrincipals(user *auth.User, tenantName string) []string {
	if user == nil {
		return nil
	}
	names := []string{user.ID}
	if user.Username != "" {
		names = append(names, auth.IAMUserARN(user.Username))
	}
	if tenantName != "" {
		names = append(names, auth.AccountARN(tenantName))
	}
	return names
}

// policyManagementActions are decided by the caller's own permissions: a
// policy that denies everything can still be read, replaced or removed.
var policyManagementActions = map[string]bool{
	auth.ActionGetBucketPolicy:    true,
	auth.ActionPutBucketPolicy:    true,
	auth.ActionDeleteBucketPolicy: true,
}

// DecideBucketPolicy answers a signed request with the policy of the bucket
// the resource is in.
func DecideBucketPolicy(ctx context.Context, m Manager, tenantID, action, resource string, principals []string) auth.BucketPolicyDecision {
	decision, _ := decideBucketPolicy(ctx, m, tenantID, action, resource, principals)
	return decision
}

// DecideAnonymousBucketPolicy answers a request without credentials. Only a
// statement naming everyone ("*") applies. RestrictPublicBuckets voids what a
// public policy grants.
func DecideAnonymousBucketPolicy(ctx context.Context, m Manager, tenantID, action, resource string) auth.BucketPolicyDecision {
	decision, policy := decideBucketPolicy(ctx, m, tenantID, action, resource, nil)
	if decision != auth.BucketPolicyAllow || !IsPublicPolicy(policy) {
		return decision
	}
	pab, err := publicAccessBlockOf(ctx, m, tenantID, bucketOfARN(resource))
	if err != nil {
		return auth.BucketPolicyDeny
	}
	if pab != nil && pab.RestrictPublicBuckets {
		return auth.BucketPolicyNoMatch
	}
	return decision
}

func decideBucketPolicy(ctx context.Context, m Manager, tenantID, action, resource string, principals []string) (auth.BucketPolicyDecision, *Policy) {
	if m == nil || policyManagementActions[action] {
		return auth.BucketPolicyNoMatch, nil
	}
	name := bucketOfARN(resource)
	if name == "" {
		return auth.BucketPolicyNoMatch, nil
	}
	policy, err := m.GetBucketPolicy(ctx, tenantID, name)
	switch {
	case errors.Is(err, ErrPolicyNotFound), errors.Is(err, ErrBucketNotFound):
		return auth.BucketPolicyNoMatch, nil
	case err != nil:
		// A policy that cannot be read may deny: refuse.
		return auth.BucketPolicyDeny, nil
	}

	facts := RequestFactsFrom(ctx)
	keys, err := withExistingTags(ctx, facts, policy, tenantID, action, resource)
	if err != nil {
		// Tags that cannot be read may be the denied ones: refuse.
		return auth.BucketPolicyDeny, nil
	}
	if len(principals) == 0 {
		// Without credentials only "*" matches.
		principals = []string{""}
	}
	decision := auth.BucketPolicyNoMatch
	for _, principal := range principals {
		switch EvaluatePolicy(ctx, policy, PolicyEvaluationRequest{
			Principal:       principal,
			Action:          action,
			Resource:        resource,
			Bucket:          name,
			SourceIP:        facts.SourceIP,
			SecureTransport: facts.SecureTransport,
			Keys:            keys,
		}) {
		case DecisionExplicitDeny:
			return auth.BucketPolicyDeny, policy
		case DecisionAllow:
			decision = auth.BucketPolicyAllow
		}
	}
	return decision, policy
}

// WithVersion says which version of its object the request is decided for.
func WithVersion(ctx context.Context, versionID string) context.Context {
	facts := RequestFactsFrom(ctx)
	facts.VersionID = versionID
	return WithRequestFacts(ctx, facts)
}

// withExistingTags is the request's keys with the tags its object has, read
// only when the policy tests them on this action.
func withExistingTags(ctx context.Context, facts RequestFacts, policy *Policy, tenantID, action, resource string) (map[string][]string, error) {
	if !conditionKeyApplies(existingObjectTagKey+"tag", action) || !testsExistingTags(policy) {
		return facts.Keys, nil
	}
	if facts.ObjectTags == nil {
		return nil, errors.New("the tags of the object cannot be read")
	}
	name, key, _ := strings.Cut(strings.TrimPrefix(resource, "arn:aws:s3:::"), "/")
	tags, err := facts.ObjectTags(ctx, tenantID, name, key, facts.VersionID)
	if err != nil {
		return nil, err
	}
	keys := tagKeys(existingObjectTagKey, tags)
	maps.Copy(keys, facts.Keys)
	return keys, nil
}

func testsExistingTags(policy *Policy) bool {
	for _, st := range policy.Statement {
		for _, block := range st.Condition {
			keys, _ := block.(map[string]interface{})
			for key := range keys {
				if name, _ := conditionKeyName(key); name == existingObjectTagKey {
					return true
				}
			}
		}
	}
	return false
}

// bucketOfARN returns the bucket an S3 ARN names, or "".
func bucketOfARN(resource string) string {
	rest, ok := strings.CutPrefix(resource, "arn:aws:s3:::")
	if !ok {
		return ""
	}
	name, _, _ := strings.Cut(rest, "/")
	return name
}

// IsPublicPolicy reports whether a policy grants anything to everyone, as AWS
// S3 defines it: an Allow naming "*" that no aws:SourceIp condition limits to
// ranges of /8 or narrower (IPv4) or /32 or narrower (IPv6).
func IsPublicPolicy(policy *Policy) bool {
	if policy == nil {
		return false
	}
	for _, st := range policy.Statement {
		if st.Effect == "Allow" && namesEveryone(st.Principal) && !limitedToSourceIPs(st.Condition) {
			return true
		}
	}
	return false
}

func namesEveryone(principal interface{}) bool {
	switch p := principal.(type) {
	case string:
		return p == "*"
	case map[string]interface{}:
		for _, v := range p {
			for _, name := range toStringSlice(v) {
				if name == "*" {
					return true
				}
			}
		}
	}
	return false
}

func limitedToSourceIPs(condition map[string]interface{}) bool {
	for operator, block := range condition {
		if !strings.EqualFold(operator, "IpAddress") {
			continue
		}
		keys, ok := block.(map[string]interface{})
		if !ok {
			continue
		}
		for key, value := range keys {
			if !strings.EqualFold(key, "aws:SourceIp") {
				continue
			}
			ranges := toStringSlice(value)
			if len(ranges) == 0 {
				continue
			}
			narrow := true
			for _, r := range ranges {
				narrow = narrow && isNarrowRange(r)
			}
			if narrow {
				return true
			}
		}
	}
	return false
}

func isNarrowRange(value string) bool {
	if !strings.Contains(value, "/") {
		return net.ParseIP(value) != nil
	}
	_, network, err := net.ParseCIDR(value)
	if err != nil {
		return false
	}
	ones, bits := network.Mask.Size()
	if bits == 32 {
		return ones >= 8
	}
	return ones >= 32
}
