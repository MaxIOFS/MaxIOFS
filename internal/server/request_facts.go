package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"

	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/object"
)

// policyRequestFacts records what bucket policy conditions test about a
// request: the client address, as getClientIP gives it, whether the request
// came over TLS, or reached a trusted proxy over HTTPS, and the condition keys
// of its headers and query.
func (s *Server) policyRequestFacts(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		facts := bucket.RequestFacts{
			SourceIP: getClientIP(r, s.proxyTrust()),
			SecureTransport: r.TLS != nil || (fromTrustedProxy(r, s.proxyTrust()) &&
				strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")),
			Keys:       bucket.RequestConditionKeys(r.Header, r.URL.Query()),
			VersionID:  r.URL.Query().Get("versionId"),
			ObjectTags: s.objectTagsForPolicy,
		}
		next.ServeHTTP(w, r.WithContext(withRequestFacts(r.Context(), facts)))
	})
}

// objectTagsForPolicy are the tags of an object a bucket policy tests.
func (s *Server) objectTagsForPolicy(ctx context.Context, tenantID, bucketName, key, versionID string) (map[string]string, error) {
	path := bucketName
	if tenantID != "" {
		path = tenantID + "/" + bucketName
	}
	set, err := s.objectManager.GetObjectTagging(ctx, path, key, versionID)
	if errors.Is(err, object.ErrObjectNotFound) || errors.Is(err, metadata.ErrVersionNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	tags := make(map[string]string, len(set.Tags))
	for _, tag := range set.Tags {
		tags[tag.Key] = tag.Value
	}
	return tags, nil
}

// withRequestFacts keeps the facts of a request in ctx, and its client's
// address for what the audit log records of it.
func withRequestFacts(ctx context.Context, facts bucket.RequestFacts) context.Context {
	return audit.WithClientIP(bucket.WithRequestFacts(ctx, facts), facts.SourceIP)
}

// withForwardedFacts records, for a request another node forwarded and
// signed, what that node found of it: its client's address, and whether it
// came over HTTPS.
func withForwardedFacts(ctx context.Context, r *http.Request) context.Context {
	facts := bucket.RequestFactsFrom(ctx)
	if ip := net.ParseIP(r.Header.Get(cluster.ClientIPHeader)); ip != nil {
		facts.SourceIP = ip.String()
	}
	facts.SecureTransport = r.Header.Get(cluster.SecureTransportHeader) == "true"
	return withRequestFacts(ctx, facts)
}

// clientAddr is who sent r, for a log: the client a trusted proxy forwarded it
// for, or the peer itself with its port.
func clientAddr(r *http.Request, trust proxyTrust) string {
	if fromTrustedProxy(r, trust) && (r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Real-IP") != "") {
		return getClientIP(r, trust)
	}
	return r.RemoteAddr
}

// fromTrustedProxy reports whether the direct peer of the request is a proxy
// whose forwarding headers are honoured.
func fromTrustedProxy(r *http.Request, trust proxyTrust) bool {
	host := r.RemoteAddr
	if idx := strings.LastIndex(host, ":"); idx != -1 {
		host = host[:idx]
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && isIPTrusted(ip, trust)
}
