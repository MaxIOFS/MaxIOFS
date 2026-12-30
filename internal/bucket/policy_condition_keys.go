package bucket

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// The tag condition keys before their tag, and the key that lists a write's tags.
const (
	requestObjectTagKey  = "s3:requestobjecttag/"
	existingObjectTagKey = "s3:existingobjecttag/"
	requestTagKeysKey    = "s3:requestobjecttagkeys"
)

// aclKeyActions are the actions AWS gives s3:x-amz-acl and s3:x-amz-grant-*.
var aclKeyActions = []string{"s3:putobject", "s3:putobjectacl", "s3:putobjectversionacl", "s3:putbucketacl", "s3:createbucket"}

var putObjectAction = []string{"s3:putobject"}

// writesTagsActions are the actions a request can give tags with.
var writesTagsActions = []string{"s3:putobject", "s3:putobjecttagging", "s3:putobjectversiontagging"}

// conditionKeyActions are the condition keys a bucket policy may test, by
// name in lower case, each with the actions AWS gives it to (Service
// Authorization Reference); nil is every action. A request lacks a key on any
// other action.
var conditionKeyActions = map[string][]string{
	"aws:sourceip":        nil,
	"aws:securetransport": nil,
	"aws:referer":         nil,
	// Set by AWS services only: no request here has them.
	"aws:sourcearn":                                      nil,
	"aws:sourceaccount":                                  nil,
	"s3:x-amz-acl":                                       aclKeyActions,
	"s3:x-amz-grant-full-control":                        aclKeyActions,
	"s3:x-amz-grant-read":                                aclKeyActions,
	"s3:x-amz-grant-write":                               aclKeyActions,
	"s3:x-amz-grant-read-acp":                            aclKeyActions,
	"s3:x-amz-grant-write-acp":                           aclKeyActions,
	"s3:prefix":                                          {"s3:listbucket", "s3:listbucketversions"},
	"s3:x-amz-copy-source":                               putObjectAction,
	"s3:x-amz-metadata-directive":                        putObjectAction,
	"s3:x-amz-server-side-encryption":                    putObjectAction,
	"s3:x-amz-server-side-encryption-customer-algorithm": putObjectAction,
	"s3:x-amz-storage-class":                             {"s3:putobject", "s3:putobjectacl", "s3:putobjectversionacl"},
	requestObjectTagKey:                                  writesTagsActions,
	requestTagKeysKey:                                    writesTagsActions,
	existingObjectTagKey: {
		"s3:getobject", "s3:getobjectversion", "s3:getobjectacl", "s3:getobjectversionacl",
		"s3:getobjectattributes", "s3:getobjectversionattributes", "s3:getobjecttagging", "s3:getobjectversiontagging",
		"s3:putobjectacl", "s3:putobjectversionacl", "s3:putobjecttagging", "s3:putobjectversiontagging",
		"s3:deleteobjecttagging", "s3:deleteobjectversiontagging",
	},
}

// conditionKeyName is the entry of conditionKeyActions a key falls under, and
// whether it is one: a tag's key under its prefix.
func conditionKeyName(key string) (string, bool) {
	key = strings.ToLower(key)
	for _, prefix := range []string{requestObjectTagKey, existingObjectTagKey} {
		if tag, ok := strings.CutPrefix(key, prefix); ok {
			return prefix, tag != ""
		}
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

// RequestTagKeys are the condition keys of the object tags a request sets:
// s3:RequestObjectTag/<tag> and s3:RequestObjectTagKeys. A key's name is read
// whatever its case, as AWS reads it.
func RequestTagKeys(tags map[string]string) map[string][]string {
	keys := tagKeys(requestObjectTagKey, tags)
	if len(tags) > 0 {
		keys[requestTagKeysKey] = slices.Sorted(maps.Keys(tags))
	}
	return keys
}

// tagKeys gives tags whose keys differ only in case one condition key, with every value.
func tagKeys(prefix string, tags map[string]string) map[string][]string {
	keys := make(map[string][]string, len(tags)+1)
	for _, tag := range slices.Sorted(maps.Keys(tags)) {
		key := prefix + strings.ToLower(tag)
		keys[key] = append(keys[key], tags[tag])
	}
	return keys
}

// copySourceValue is s3:x-amz-copy-source as a policy names it: the source's
// bucket and key, without the leading slash or the URL encoding.
func copySourceValue(header string) string {
	source := strings.TrimPrefix(header, "/")
	path, query, versioned := strings.Cut(source, "?")
	if decoded, err := url.PathUnescape(path); err == nil {
		path = decoded
	}
	if versioned {
		return path + "?" + query
	}
	return path
}

// RequestConditionKeys are the condition keys of a request's headers and
// query: aws:Referer, the s3:x-amz-* ones, those of the tags of x-amz-tagging,
// and s3:prefix when the query names a prefix.
func RequestConditionKeys(header http.Header, query url.Values) map[string][]string {
	keys := map[string][]string{}
	set := func(key, value string) { keys[key] = []string{value} }
	if values := header.Values("Referer"); len(values) > 0 {
		set("aws:referer", values[0])
	}
	for key := range conditionKeyActions {
		if name, ok := strings.CutPrefix(key, "s3:x-amz-"); ok {
			if values := header.Values("x-amz-" + name); len(values) > 0 {
				set(key, values[0])
				if strings.HasPrefix(name, "grant-") { // the ACL takes them all
					set(key, strings.Join(values, ","))
				}
			}
		}
	}
	if tagging := header.Get("x-amz-tagging"); tagging != "" {
		values, _ := url.ParseQuery(tagging)
		tags := make(map[string]string, len(values))
		for tag, v := range values {
			tags[tag] = v[0]
		}
		maps.Copy(keys, RequestTagKeys(tags))
	}
	if source := header.Get("x-amz-copy-source"); source != "" {
		set("s3:x-amz-copy-source", copySourceValue(source))
	}
	if query.Has("prefix") {
		set("s3:prefix", query.Get("prefix"))
	}
	return keys
}

// WithConditionKeys adds keys to those of the request ctx belongs to: what a
// handler reads from its body or its form.
func WithConditionKeys(ctx context.Context, keys map[string][]string) context.Context {
	facts := RequestFactsFrom(ctx)
	merged := maps.Clone(facts.Keys)
	if merged == nil {
		merged = map[string][]string{}
	}
	maps.Copy(merged, keys)
	facts.Keys = merged
	return WithRequestFacts(ctx, facts)
}
