package bucket

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// requestObjectTagKey is s3:RequestObjectTag/<tag> before its tag.
const requestObjectTagKey = "s3:requestobjecttag/"

// aclKeyActions are the actions AWS gives s3:x-amz-acl and s3:x-amz-grant-*.
var aclKeyActions = []string{"s3:putobject", "s3:putobjectacl", "s3:putobjectversionacl", "s3:putbucketacl", "s3:createbucket"}

// conditionKeyActions are the condition keys a bucket policy may test, by
// name in lower case, each with the actions AWS gives it to (Service
// Authorization Reference); nil is every action. A request lacks a key on any
// other action.
var conditionKeyActions = map[string][]string{
	"aws:sourceip":                nil,
	"aws:securetransport":         nil,
	"aws:referer":                 nil,
	"s3:x-amz-acl":                aclKeyActions,
	"s3:x-amz-grant-full-control": aclKeyActions,
	"s3:x-amz-grant-read":         aclKeyActions,
	"s3:x-amz-grant-write":        aclKeyActions,
	"s3:x-amz-grant-read-acp":     aclKeyActions,
	"s3:x-amz-grant-write-acp":    aclKeyActions,
	"s3:prefix":                   {"s3:listbucket", "s3:listbucketversions"},
	requestObjectTagKey:           {"s3:putobject", "s3:putobjecttagging", "s3:putobjectversiontagging"},
}

// conditionKeyName is the entry of conditionKeyActions a key falls under, and
// whether it is one: s3:RequestObjectTag/<tag> under its prefix.
func conditionKeyName(key string) (string, bool) {
	key = strings.ToLower(key)
	if tag, ok := strings.CutPrefix(key, requestObjectTagKey); ok {
		return requestObjectTagKey, tag != ""
	}
	_, ok := conditionKeyActions[key]
	return key, ok
}

// conditionKeyApplies reports whether AWS gives key to action.
func conditionKeyApplies(key, action string) bool {
	name, ok := conditionKeyName(key)
	actions := conditionKeyActions[name]
	return ok && (actions == nil || slices.Contains(actions, strings.ToLower(action)))
}

// RequestObjectTagKey is the condition key of an object tag a request sets.
// A key's name is read whatever its case, as AWS reads it.
func RequestObjectTagKey(tag string) string {
	return requestObjectTagKey + strings.ToLower(tag)
}

// RequestConditionKeys are the condition keys of a request's headers and
// query: aws:Referer, s3:x-amz-acl, s3:x-amz-grant-*, s3:RequestObjectTag/<tag>
// of x-amz-tagging, and s3:prefix when the query names a prefix. Nil when it
// has none.
func RequestConditionKeys(header http.Header, query url.Values) map[string]string {
	var keys map[string]string
	set := func(key, value string) {
		if keys == nil {
			keys = map[string]string{}
		}
		keys[key] = value
	}
	if values := header.Values("Referer"); len(values) > 0 {
		set("aws:referer", values[0])
	}
	for key := range conditionKeyActions {
		if name, ok := strings.CutPrefix(key, "s3:x-amz-"); ok {
			if values := header.Values("x-amz-" + name); len(values) > 0 {
				set(key, values[0])
			}
		}
	}
	if tagging := header.Get("x-amz-tagging"); tagging != "" {
		tags, _ := url.ParseQuery(tagging)
		for tag, values := range tags {
			set(RequestObjectTagKey(tag), values[0])
		}
	}
	if query.Has("prefix") {
		set("s3:prefix", query.Get("prefix"))
	}
	return keys
}

// WithConditionKeys adds keys to those of the request ctx belongs to: what a
// handler reads from its body or its form.
func WithConditionKeys(ctx context.Context, keys map[string]string) context.Context {
	facts := RequestFactsFrom(ctx)
	merged := maps.Clone(facts.Keys)
	if merged == nil {
		merged = map[string]string{}
	}
	maps.Copy(merged, keys)
	facts.Keys = merged
	return WithRequestFacts(ctx, facts)
}
