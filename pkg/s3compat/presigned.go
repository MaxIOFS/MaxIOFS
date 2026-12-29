package s3compat

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/acl"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bandwidth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/sirupsen/logrus"
)

// PresignedURLConfig holds configuration for presigned URL generation
type PresignedURLConfig struct {
	AccessKey  string
	SecretKey  string
	BucketName string
	ObjectKey  string
	Method     string
	Expiration time.Duration
	Headers    map[string]string
}

// GeneratePresignedURL generates a presigned URL for S3 operations
// Supports both V2 and V4 signature methods
func (h *Handler) GeneratePresignedURL(config PresignedURLConfig) (string, error) {
	if config.Expiration == 0 {
		config.Expiration = 15 * time.Minute // Default 15 minutes
	}

	if config.Expiration > 7*24*time.Hour {
		return "", fmt.Errorf("expiration cannot exceed 7 days")
	}

	if config.Method == "" {
		config.Method = "GET"
	}

	// Generate V4 presigned URL (modern method)
	return h.generatePresignedURLV4(config)
}

// generatePresignedURLV4 generates AWS Signature V4 presigned URL
func (h *Handler) generatePresignedURLV4(config PresignedURLConfig) (string, error) {
	now := time.Now().UTC()
	expiresAt := now.Add(config.Expiration)
	expiresInSeconds := int64(config.Expiration.Seconds())

	// Date strings for V4 signing
	dateStamp := now.Format("20060102")
	amzDate := now.Format("20060102T150405Z")

	// Construct the canonical request
	region := "us-east-1"
	service := "s3"

	// Build URL path
	path := s3URLEncode(fmt.Sprintf("/%s/%s", config.BucketName, config.ObjectKey))

	// Build query parameters for V4
	queryParams := url.Values{}
	queryParams.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	queryParams.Set("X-Amz-Credential", fmt.Sprintf("%s/%s/%s/%s/aws4_request",
		config.AccessKey, dateStamp, region, service))
	queryParams.Set("X-Amz-Date", amzDate)
	queryParams.Set("X-Amz-Expires", strconv.FormatInt(expiresInSeconds, 10))
	signedHeaders := signedHeadersV4(config.Headers)
	queryParams.Set("X-Amz-SignedHeaders", signedHeaders)

	// Extract host from public API URL (remove protocol)
	host := strings.TrimPrefix(h.publicAPIURL, "http://")
	host = strings.TrimPrefix(host, "https://")

	// Create canonical request
	canonicalQueryString := canonicalQueryStringV4(queryParams, true)
	canonicalHeaders := canonicalHeadersForPresignV4(host, config.Headers, signedHeaders)
	payloadHash := "UNSIGNED-PAYLOAD"

	canonicalRequest := fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n%s",
		config.Method,
		path,
		canonicalQueryString,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	)

	// Create string to sign
	credentialScope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	hashedCanonicalRequest := sha256Hash(canonicalRequest)
	stringToSign := fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%s",
		amzDate,
		credentialScope,
		hashedCanonicalRequest,
	)

	// Calculate signature
	signature := h.calculateSignatureV4(stringToSign, config.SecretKey, dateStamp, region, service)

	// Build final URL
	queryParams.Set("X-Amz-Signature", signature)
	finalURL := fmt.Sprintf("%s%s?%s", h.publicAPIURL, path, canonicalQueryStringV4(queryParams, false))

	logrus.Debugf("Generated presigned URL valid until %s", expiresAt.Format(time.RFC3339))

	return finalURL, nil
}

// generatePresignedURLV2 generates AWS Signature V2 presigned URL (legacy)
func (h *Handler) generatePresignedURLV2(config PresignedURLConfig) (string, error) {
	expiresAt := time.Now().UTC().Add(config.Expiration)
	expires := expiresAt.Unix()

	// Build string to sign for V2
	path := s3URLEncode(fmt.Sprintf("/%s/%s", config.BucketName, config.ObjectKey))
	stringToSign := fmt.Sprintf("%s\n\n\n%d\n%s", config.Method, expires, path)

	// Calculate signature
	signature := h.calculateSignatureV2(stringToSign, config.SecretKey)

	// Build query parameters
	queryParams := url.Values{}
	queryParams.Set("AWSAccessKeyId", config.AccessKey)
	queryParams.Set("Expires", strconv.FormatInt(expires, 10))
	queryParams.Set("Signature", signature)

	// Build final URL
	finalURL := fmt.Sprintf("%s%s?%s", h.publicAPIURL, path, queryParams.Encode())

	return finalURL, nil
}

// presignedValidationError carries an AWS-compatible error code alongside
// the human-readable message so that AuthenticatePresigned can return
// the correct HTTP status code and XML error code to the client.
type presignedValidationError struct {
	code    string // AWS S3 error code, e.g. "SignatureDoesNotMatch"
	message string
}

func (e *presignedValidationError) Error() string { return e.message }

// presignedV4 reports whether a presigned URL's query is signed with V4.
func presignedV4(query url.Values) bool {
	return query.Get("X-Amz-Algorithm") == "AWS4-HMAC-SHA256"
}

// presignedKey is the access key a presigned URL is signed with: the one its
// signature is checked against, and whose user its request is.
func presignedKey(query url.Values) string {
	if presignedV4(query) {
		key, _, _ := strings.Cut(query.Get("X-Amz-Credential"), "/")
		return key
	}
	return query.Get("AWSAccessKeyId")
}

// ValidatePresignedURL validates a presigned URL request
func (h *Handler) ValidatePresignedURL(w http.ResponseWriter, r *http.Request) error {
	// The router reads a parameter beside a ";" or a bad escape, which the
	// signature does not cover.
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return &presignedValidationError{"InvalidRequest", "The query is not valid"}
	}

	// Check if it's V4 or V2 presigned URL
	if presignedV4(query) {
		return h.validatePresignedURLV4(r)
	} else if query.Get("AWSAccessKeyId") != "" {
		return h.validatePresignedURLV2(r)
	}

	return fmt.Errorf("not a presigned URL request")
}

// validatePresignedURLV4 validates AWS Signature V4 presigned URL
func (h *Handler) validatePresignedURLV4(r *http.Request) error {
	query := r.URL.Query()

	// Extract query parameters
	algorithm := query.Get("X-Amz-Algorithm")
	credential := query.Get("X-Amz-Credential")
	date := query.Get("X-Amz-Date")
	expires := query.Get("X-Amz-Expires")
	signedHeaders := query.Get("X-Amz-SignedHeaders")
	providedSignature := query.Get("X-Amz-Signature")

	// Validate required parameters
	if algorithm != "AWS4-HMAC-SHA256" {
		return fmt.Errorf("invalid algorithm: %s", algorithm)
	}

	if credential == "" || date == "" || expires == "" || providedSignature == "" {
		return fmt.Errorf("missing required presigned URL parameters")
	}

	if err := presignedInTime(date, expires); err != nil {
		return err
	}

	// Extract access key and credential components
	credParts := strings.Split(credential, "/")
	if len(credParts) < 5 {
		return fmt.Errorf("invalid credential format")
	}
	accessKey := presignedKey(query)
	dateStamp := credParts[1]
	region := credParts[2]
	service := credParts[3]

	// Get the secret key for this access key. STS presigned URLs carry the
	// session token in the canonical query string; resolving the secret without
	// it rejects valid temporary credentials before IAM can evaluate them.
	secretKey, err := h.getSecretKeyForCredential(r.Context(), accessKey, query.Get("X-Amz-Security-Token"))
	if err != nil {
		return &presignedValidationError{"InvalidAccessKeyId", "The AWS Access Key Id you provided does not exist in our records."}
	}

	// Reconstruct the canonical request
	// Extract host from request
	host := r.Host
	if host == "" {
		host = r.URL.Host
	}

	// Build canonical query string (without signature)
	canonicalQuery := maps.Clone(query)
	canonicalQuery.Del("X-Amz-Signature")
	canonicalQueryString := canonicalQueryStringV4(canonicalQuery, false)

	if name := unsignedHeader(r, signedHeaders); name != "" {
		return &presignedValidationError{"AccessDenied", "There were headers present in the request which were not signed: " + strings.ToLower(name)}
	}

	// Build canonical headers from X-Amz-SignedHeaders and require every signed
	// non-host header to be present in the actual request.
	canonicalHeaders, err := canonicalHeadersFromRequestV4(r, signedHeaders, host)
	if err != nil {
		return &presignedValidationError{"SignatureDoesNotMatch", err.Error()}
	}

	// A bucket named in the host is not in the path its client signed.
	path := r.URL.Path
	if signed, ok := auth.OriginalSigV4PathFromContext(r.Context()); ok {
		path = signed
	}

	// Build canonical request
	payloadHash := "UNSIGNED-PAYLOAD"
	canonicalRequest := fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n%s",
		r.Method,
		s3URLEncode(path),
		canonicalQueryString,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	)

	// Create string to sign
	credentialScope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	hashedCanonicalRequest := sha256Hash(canonicalRequest)
	stringToSign := fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%s",
		date,
		credentialScope,
		hashedCanonicalRequest,
	)

	// Calculate expected signature
	expectedSignature := h.calculateSignatureV4(stringToSign, secretKey, dateStamp, region, service)

	// Compare signatures using constant-time comparison
	if !hmac.Equal([]byte(expectedSignature), []byte(providedSignature)) {
		logrus.Warnf("Presigned V4 signature mismatch for access key: %s", accessKey)
		return &presignedValidationError{"SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided."}
	}

	logrus.Debugf("Presigned URL V4 validation passed for access key: %s", accessKey)

	return nil
}

// presignedInTime refuses a V4 presigned URL that has expired, that is not
// valid yet, or that would last longer than one may.
func presignedInTime(date, expires string) error {
	expiresIn, err := strconv.ParseInt(expires, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid expires parameter: %v", err)
	}
	// As AWS: out of range is a malformed URL; 0 is one that has expired.
	if expiresIn < 0 {
		return &presignedValidationError{"AuthorizationQueryParametersError", "X-Amz-Expires must be non-negative"}
	}
	if expiresIn > int64((7 * 24 * time.Hour).Seconds()) {
		return &presignedValidationError{"AuthorizationQueryParametersError", "X-Amz-Expires must be less than a week (in seconds) that is; 604800"}
	}
	requestTime, err := time.Parse("20060102T150405Z", date)
	if err != nil {
		return fmt.Errorf("invalid date format: %v", err)
	}
	if time.Now().UTC().After(requestTime.Add(time.Duration(expiresIn) * time.Second)) {
		return &presignedValidationError{"RequestExpired", "Request has expired."}
	}
	// A date ahead of the clock would make the URL last longer than X-Amz-Expires.
	if requestTime.After(time.Now().UTC().Add(15 * time.Minute)) {
		return &presignedValidationError{"AccessDenied", "Request is not yet valid."}
	}
	return nil
}

// canonicalQueryStringV4 builds an AWS SigV4 canonical query string for url.Values.
func canonicalQueryStringV4(values url.Values, excludeSignature bool) string {
	type pair struct{ k, v string }
	pairs := make([]pair, 0, len(values))
	for k, vals := range values {
		if excludeSignature && k == "X-Amz-Signature" {
			continue
		}
		if len(vals) == 0 {
			pairs = append(pairs, pair{k: k, v: ""})
			continue
		}
		for _, v := range vals {
			pairs = append(pairs, pair{k: k, v: v})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k == pairs[j].k {
			return pairs[i].v < pairs[j].v
		}
		return pairs[i].k < pairs[j].k
	})

	out := make([]string, 0, len(pairs))
	for _, p := range pairs {
		out = append(out, awsQueryEscapeV4(p.k)+"="+awsQueryEscapeV4(p.v))
	}
	return strings.Join(out, "&")
}

func awsQueryEscapeV4(s string) string {
	escaped := url.QueryEscape(s)
	escaped = strings.ReplaceAll(escaped, "+", "%20")
	escaped = strings.ReplaceAll(escaped, "%7E", "~")
	return escaped
}

func signedHeadersV4(headers map[string]string) string {
	set := map[string]bool{"host": true}
	for k := range headers {
		name := strings.ToLower(strings.TrimSpace(k))
		if name != "" {
			set[name] = true
		}
	}
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ";")
}

func canonicalHeadersForPresignV4(host string, headers map[string]string, signedHeaders string) string {
	values := make(map[string]string)
	values["host"] = strings.TrimSpace(host)
	for k, v := range headers {
		name := strings.ToLower(strings.TrimSpace(k))
		if name != "" {
			values[name] = normalizeHeaderValueV4(v)
		}
	}
	var b strings.Builder
	for _, name := range strings.Split(signedHeaders, ";") {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			continue
		}
		b.WriteString(name)
		b.WriteByte(':')
		b.WriteString(values[name])
		b.WriteByte('\n')
	}
	return b.String()
}

func canonicalHeadersFromRequestV4(r *http.Request, signedHeaders, host string) (string, error) {
	names := strings.Split(signedHeaders, ";")
	if len(names) == 0 {
		return "", fmt.Errorf("missing signed headers")
	}
	var b strings.Builder
	seenHost := false
	for _, rawName := range names {
		name := strings.ToLower(strings.TrimSpace(rawName))
		if name == "" {
			return "", fmt.Errorf("invalid signed header list")
		}
		var value string
		if name == "host" {
			seenHost = true
			value = strings.TrimSpace(host)
		} else {
			vals, ok := r.Header[http.CanonicalHeaderKey(name)]
			if !ok || len(vals) == 0 {
				return "", fmt.Errorf("signed header %q is missing from the request", name)
			}
			value = normalizeHeaderValueV4(strings.Join(vals, ","))
		}
		b.WriteString(name)
		b.WriteByte(':')
		b.WriteString(value)
		b.WriteByte('\n')
	}
	if !seenHost {
		return "", fmt.Errorf("host must be included in X-Amz-SignedHeaders")
	}
	return b.String(), nil
}

func normalizeHeaderValueV4(v string) string {
	return strings.Join(strings.Fields(v), " ")
}

// validatePresignedURLV2 validates AWS Signature V2 presigned URL
func (h *Handler) validatePresignedURLV2(r *http.Request) error {
	query := r.URL.Query()

	// Extract query parameters
	accessKey := presignedKey(query)
	expires := query.Get("Expires")
	providedSignature := query.Get("Signature")

	// Validate required parameters
	if accessKey == "" || expires == "" || providedSignature == "" {
		return fmt.Errorf("missing required presigned URL parameters")
	}

	// STS temporary credentials are SigV4-only, same as AWS.
	if auth.IsSTSAccessKey(accessKey) {
		return &presignedValidationError{"InvalidAccessKeyId", "The AWS Access Key Id you provided does not exist in our records."}
	}

	// Parse and validate expiration
	expiresAt, err := strconv.ParseInt(expires, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid expires parameter: %v", err)
	}

	// Check if URL has expired
	if time.Now().UTC().Unix() > expiresAt {
		return &presignedValidationError{"RequestExpired", "Request has expired."}
	}

	// Get the secret key for this access key
	secretKey, err := h.getSecretKeyForAccessKey(r.Context(), accessKey)
	if err != nil {
		return &presignedValidationError{"InvalidAccessKeyId", "The AWS Access Key Id you provided does not exist in our records."}
	}

	if name := unsignedParameterV2(r); name != "" {
		return &presignedValidationError{"AccessDenied", "The signature does not cover the query parameter " + name}
	}
	canonResource := auth.CanonicalizedResourceV2(s3URLEncode(r.URL.Path), query)
	stringToSign := fmt.Sprintf("%s\n\n\n%s\n%s%s", r.Method, expires,
		auth.CanonicalizedAmzHeadersV2(askingHeaders(r.Header)), canonResource)

	// Calculate expected signature
	expectedSignature := h.calculateSignatureV2(stringToSign, secretKey)

	// Compare signatures using constant-time comparison
	if !hmac.Equal([]byte(expectedSignature), []byte(providedSignature)) {
		logrus.Warnf("Presigned V2 signature mismatch for access key: %s", accessKey)
		return &presignedValidationError{"SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided."}
	}

	logrus.Debugf("Presigned URL V2 validation passed for access key: %s", accessKey)

	return nil
}

// AuthenticatePresigned makes the signer of a presigned URL the user of its
// request, whatever the request is, and refuses a URL that is not valid. The
// handlers evaluate that user's permissions: a signature alone grants nothing.
func (h *Handler) AuthenticatePresigned(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A request another node forwarded has its user already, and a
		// browser's preflight only carries the URL it asks about.
		if user, _ := auth.GetUserFromContext(r.Context()); user != nil || r.Method == http.MethodOptions || !auth.IsPresigned(r) {
			next.ServeHTTP(w, r)
			return
		}
		if err := h.ValidatePresignedURL(w, r); err != nil {
			code := presignedFailure(err)
			h.recordAuth("s3_presigned", code)
			h.writeError(w, code, err.Error(), r.URL.Path, r)
			return
		}
		signer, err := h.presignedSigner(r, presignedKey(r.URL.Query()), r.URL.Query().Get("X-Amz-Security-Token"))
		if err != nil {
			h.recordAuth("s3_presigned", "AccessDenied")
			h.writeError(w, "AccessDenied", "Access Denied.", r.URL.Path, r)
			return
		}
		h.recordAuth("s3_presigned", "")
		ctx := context.WithValue(r.Context(), "user", signer)
		if set := h.policySetFor(ctx, signer); set != nil {
			ctx = auth.WithPolicySet(ctx, set)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// incidentalHeaders are the x-amz- headers a client or a proxy puts on any
// request, which ask for nothing.
var incidentalHeaders = map[string]bool{
	"X-Amz-Cf-Id":          true,
	"X-Amz-Content-Sha256": true,
	"X-Amz-Date":           true,
	"X-Amz-User-Agent":     true,
}

// askingHeaders are the x-amz- headers that make a request what it is. A
// presigned URL's signature has to cover them: whoever holds the URL would
// otherwise add one, such as x-amz-copy-source, and act as its signer.
func askingHeaders(header http.Header) http.Header {
	asking := http.Header{}
	for name, values := range header {
		if strings.HasPrefix(strings.ToLower(name), "x-amz-") && !incidentalHeaders[name] {
			asking[name] = values
		}
	}
	return asking
}

// unsignedHeader is an x-amz- header of r its V4 signature leaves out, ""
// when it covers them all.
func unsignedHeader(r *http.Request, signedHeaders string) string {
	signed := strings.Split(strings.ToLower(signedHeaders), ";")
	for name := range askingHeaders(r.Header) {
		if !slices.Contains(signed, strings.ToLower(name)) {
			return name
		}
	}
	return ""
}

// unsignedParameterV2 is a query parameter that makes r the request it is and
// a V2 signature leaves out, "" when it covers them all.
func unsignedParameterV2(r *http.Request) string {
	route := mux.CurrentRoute(r)
	if route == nil {
		return ""
	}
	queries, _ := route.GetQueriesTemplates()
	for _, query := range queries {
		if name, _, _ := strings.Cut(query, "="); !auth.SignedByV2(name) {
			return name
		}
	}
	return ""
}

// presignedSigner resolves the credential that signed a presigned URL into the
// user it belongs to, for permanent keys and STS sessions alike.
func (h *Handler) presignedSigner(r *http.Request, accessKeyID, sessionToken string) (*auth.User, error) {
	if accessKeyID == "" || h.authManager == nil {
		return nil, fmt.Errorf("presigned URL carries no usable credential")
	}

	if auth.IsSTSAccessKey(accessKeyID) {
		user, err := h.authManager.AuthorizeSTSRequest(r.Context(), accessKeyID, sessionToken, r)
		if err != nil {
			return nil, err
		}
		if user == nil {
			return nil, fmt.Errorf("sts session resolved to no user")
		}
		return user, nil
	}

	accessKey, err := h.authManager.GetAccessKey(r.Context(), accessKeyID)
	if err != nil {
		return nil, err
	}
	user, err := h.authManager.GetUser(r.Context(), accessKey.UserID)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, fmt.Errorf("access key resolved to no user")
	}
	if !h.authManager.AccountActive(r.Context(), user) {
		return nil, auth.ErrAccessDenied
	}
	return user, nil
}

// calculateSignatureV4 calculates AWS Signature V4
func (h *Handler) calculateSignatureV4(stringToSign, secretKey, dateStamp, region, service string) string {
	// AWS Signature V4 calculation
	kDate := hmacSHA256([]byte("AWS4"+secretKey), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte(service))
	kSigning := hmacSHA256(kService, []byte("aws4_request"))
	signature := hmacSHA256(kSigning, []byte(stringToSign))

	return hex.EncodeToString(signature)
}

// calculateSignatureV2 calculates AWS Signature V2.
// AWS S3 V2 signatures use HMAC-SHA1 encoded as standard base64 (RFC 4648).
func (h *Handler) calculateSignatureV2(stringToSign, secretKey string) string {
	mac := hmac.New(sha1.New, []byte(secretKey))
	mac.Write([]byte(stringToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// Helper functions

// getSecretKeyForAccessKey retrieves the secret key for a given access key
func (h *Handler) getSecretKeyForAccessKey(ctx context.Context, accessKeyID string) (string, error) {
	return h.getSecretKeyForCredential(ctx, accessKeyID, "")
}

// getSecretKeyForCredential resolves the signing secret for either a permanent
// access key or an STS temporary credential. sessionToken is only consulted for
// temporary credentials, where it must match the stored session token.
func (h *Handler) getSecretKeyForCredential(ctx context.Context, accessKeyID, sessionToken string) (string, error) {
	if auth.IsSTSAccessKey(accessKeyID) {
		// Session expiry, token match and base-user status are all enforced here.
		_, secret, err := h.authManager.ResolveSTSSessionSecret(ctx, accessKeyID, sessionToken)
		if err != nil {
			return "", fmt.Errorf("sts session not usable: %w", err)
		}
		return secret, nil
	}

	// Get access key from auth manager
	accessKey, err := h.authManager.GetAccessKey(ctx, accessKeyID)
	if err != nil {
		return "", fmt.Errorf("access key not found: %w", err)
	}

	if accessKey.Status != "active" {
		return "", fmt.Errorf("access key is inactive")
	}
	user, err := h.authManager.GetUser(ctx, accessKey.UserID)
	if err != nil {
		return "", fmt.Errorf("access key user not found: %w", err)
	}
	if !h.authManager.AccountActive(ctx, user) {
		return "", auth.ErrAccessDenied
	}

	return accessKey.SecretAccessKey, nil
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func sha256Hash(data string) string {
	hash := sha256.Sum256([]byte(data))
	return hex.EncodeToString(hash[:])
}

// postPolicy represents the JSON policy document for POST presigned uploads.
type postPolicy struct {
	Expiration string            `json:"expiration"`
	Conditions []json.RawMessage `json:"conditions"`
}

// HandlePresignedPost handles browser-based HTML form uploads to a bucket.
// It validates the POST policy signature and stores the uploaded object.
// Compatible with both AWS Signature V4 (x-amz-*) and V2 (AWSAccessKeyId) forms.
func (h *Handler) HandlePresignedPost(w http.ResponseWriter, r *http.Request) {
	bucketName := mux.Vars(r)["bucket"]
	// The form carries the file and is read whole before it is checked: the
	// tenant's bandwidth cap paces the body, as it paces a PUT's.
	r.Body = struct {
		io.Reader
		io.Closer
	}{bandwidth.ThrottleReader(r.Context(), r.Body, h.tenantBandwidthLimiter(r.Context(), r, bucketName)), r.Body}
	form, err := h.readPostForm(r)
	defer form.close()
	if err != nil {
		h.writeError(w, "MalformedPOSTRequest", "Unable to parse multipart form: "+err.Error(), bucketName, r)
		return
	}
	// ${filename} in the key is the name of the file sent, as in AWS; the
	// policy is held to the key it makes.
	form.withFileName()
	// A form without a policy or credentials is anonymous, as in AWS: the
	// bucket's policy and ACL decide it as they decide a PUT without
	// credentials.
	anonymous := anonymousPostForm(form.Value)
	r, ok := h.postFormChecked(w, r, bucketName, form, anonymous)
	if !ok {
		return
	}
	objectKey := form.field("key")
	// Refused before anything is written: the caller is told the upload failed.
	redirect := form.field("success_action_redirect")
	if !redirectAllowed(redirect) {
		h.writeError(w, "InvalidArgument", "success_action_redirect must be an http or https URL", bucketName, r)
		return
	}
	headers := postFormHeaders(form, form.field("Content-Type"))
	// To a bucket policy the form's acl is what a PUT's x-amz-acl is; the
	// request's own x-amz-* headers set nothing on the object, and do not count.
	facts := bucket.RequestFactsFrom(r.Context())
	tested := headers.Clone()
	tested["Referer"], tested["X-Amz-Acl"] = r.Header["Referer"], form.Value["acl"]
	form.setSSECHeaders(tested)
	facts.Keys = bucket.RequestConditionKeys(tested, nil)
	tagErr := form.readTags(facts.Keys)
	r = r.WithContext(bucket.WithRequestFacts(r.Context(), facts))
	if !h.mayWritePostForm(r, anonymous, bucketName, objectKey) {
		h.writeError(w, "AccessDenied", "Access Denied", bucketName, r)
		return
	}
	if h.postFormTagsRefused(w, r, objectKey, form.tags, tagErr) || h.writeHeadersRefused(w, r, objectKey, headers, true) {
		return
	}
	cannedACL, ok := h.postFormACL(w, r, bucketName, objectKey, form.field("acl"))
	if !ok {
		return
	}
	etag, ok := h.putPostFormObject(w, r, bucketName, objectKey, form, headers, cannedACL)
	if !ok {
		return
	}
	h.answerPostForm(w, r, bucketName, objectKey, etag, redirect, form.field("success_action_status"))
}

// field is the value of a field of the form, "" when it has none.
func (f *postForm) field(name string) string {
	if vs := f.Value[strings.ToLower(name)]; len(vs) > 0 {
		return vs[0]
	}
	return ""
}

// readTags reads the form's tagging, the XML of PutObjectTagging, and adds its
// tags to the condition keys of the request.
func (f *postForm) readTags(keys map[string][]string) error {
	raw := f.field("tagging")
	if raw == "" {
		return nil
	}
	var tagging Tagging
	//nolint:gosec // G709: XML read into plain strings
	if err := xml.NewDecoder(strings.NewReader(raw)).Decode(&tagging); err != nil {
		return err
	}
	f.tags = tagging.objectTags()
	tags := make(map[string]string, len(f.tags.Tags))
	for _, tag := range f.tags.Tags {
		tags[tag.Key] = tag.Value
	}
	maps.Copy(keys, bucket.RequestTagKeys(tags))
	return nil
}

// postFormTagsRefused answers a form whose tagging is not XML or whose tags
// are not valid.
func (h *Handler) postFormTagsRefused(w http.ResponseWriter, r *http.Request, objectKey string, tags *object.TagSet, readErr error) bool {
	if readErr != nil {
		h.writeError(w, "MalformedXML", "The XML is not well-formed", objectKey, r)
		return true
	}
	if tags == nil {
		return false
	}
	if err := object.ValidateTags(tags.Tags); err != nil {
		h.writeError(w, "InvalidTag", err.Error(), objectKey, r)
		return true
	}
	return false
}

// withFileName puts the name of the file sent for ${filename} in the key.
func (f *postForm) withFileName() {
	if keys := f.Value["key"]; len(keys) > 0 && f.fileName != "" {
		keys[0] = strings.ReplaceAll(keys[0], "${filename}", f.fileName)
	}
}

// setSSECHeaders sets on header the SSE-C fields of the form, read as the
// headers of a PUT are.
func (f *postForm) setSSECHeaders(header http.Header) {
	for name, values := range f.Value {
		switch lower := strings.ToLower(name); lower {
		case sseCAlgorithmHeader, sseCKeyHeader, strings.ToLower(sseCKeyMD5Header):
			if len(values) > 0 {
				header.Set(lower, values[0])
			}
		}
	}
}

// redirectAllowed reports whether a form may ask to be redirected to
// redirect once its upload is done: none, or an http or https URL.
func redirectAllowed(redirect string) bool {
	return redirect == "" || strings.HasPrefix(redirect, "http://") || strings.HasPrefix(redirect, "https://")
}

// postFormChecked holds a form to its policy and checks its file. It gives r
// as of the signer; false when it answered the request.
func (h *Handler) postFormChecked(w http.ResponseWriter, r *http.Request, bucketName string, form *postForm, anonymous bool) (*http.Request, bool) {
	r, minLen, maxLen, ok := h.postFormPolicy(w, r, bucketName, form, form.field, anonymous)
	return r, ok && h.postFormFile(w, r, bucketName, form, minLen, maxLen)
}

// mayWritePostForm reports whether the form's object may be written: by its
// signer when it is signed, and as the bucket lets the signer, or anyone when
// it is anonymous, write.
func (h *Handler) mayWritePostForm(r *http.Request, anonymous bool, bucketName, objectKey string) bool {
	user, userExists := auth.GetUserFromContext(r.Context())
	userExists = userExists && user != nil
	if !anonymous && !userExists {
		return false
	}
	return h.validateBucketWritePermission(r, user, userExists, h.resolveBucketTenantID(r, bucketName), bucketName, objectKey)
}

// putPostFormObject writes the form's file as its object, with the customer
// key of its SSE-C fields, then its canned ACL and its tags. It gives the object's ETag;
// false when it answered the request.
func (h *Handler) putPostFormObject(w http.ResponseWriter, r *http.Request, bucketName, objectKey string, form *postForm,
	headers http.Header, cannedACL string) (string, bool) {
	form.setSSECHeaders(r.Header)
	customerKey, ok := h.writeCustomerKey(w, r, bucketName, objectKey)
	if !ok {
		return "", false
	}
	bucketPath := h.getBucketPath(r, bucketName)
	result, err := h.objectManager.PutObject(object.WithWriteKey(r.Context(), customerKey), bucketPath, objectKey, form.file, headers)
	if err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{"bucket": bucketName, "key": objectKey}).Error("POST presigned: PutObject failed")
		h.writeObjectWriteError(w, r, err, bucketName, objectKey)
		return "", false
	}
	h.setPutObjectResponseHeaders(w, result)
	setCustomerKeyHeaders(w.Header(), customerKey)
	if cannedACL != "" {
		h.applyHeaderACL(r.Context(), bucketPath, objectKey, http.Header{"X-Amz-Acl": {cannedACL}})
	}
	if form.tags != nil {
		if err := h.objectManager.SetObjectTagging(r.Context(), bucketPath, objectKey, form.tags); err != nil {
			h.writeError(w, "InternalError", err.Error(), objectKey, r)
			return "", false
		}
	}
	h.ObjectsChanged(r.Context(), h.resolveBucketTenantID(r, bucketName), bucketName,
		ObjectChange{Key: objectKey, Event: "s3:ObjectCreated:Post", ETag: result.ETag, Size: result.Size})
	return QuoteETag(result.ETag), true
}

// postFormPolicy checks a signed form's signature and holds its fields to its
// policy; an anonymous form has neither. It gives r as of the signer and the
// sizes the policy allows; false when it answered the request.
func (h *Handler) postFormPolicy(w http.ResponseWriter, r *http.Request, bucketName string, form *postForm,
	field func(string) string, anonymous bool) (*http.Request, int64, int64, bool) {
	if anonymous {
		return r, 0, 1<<63 - 1, true
	}
	r, conditions, ok := h.signedPostForm(w, r, bucketName, field)
	if !ok {
		return r, 0, 0, false
	}
	fields := make(map[string]string, len(form.Value))
	for name, values := range form.Value {
		if len(values) > 0 {
			fields[strings.ToLower(name)] = values[0]
		}
	}
	minLen, maxLen, err := checkPostPolicy(conditions, bucketName, fields)
	switch {
	case errors.Is(err, errPostPolicyMalformed):
		h.writeError(w, "InvalidPolicyDocument", err.Error(), bucketName, r)
		return r, 0, 0, false
	case err != nil:
		h.writeError(w, "AccessDenied", "Invalid according to Policy: "+err.Error(), bucketName, r)
		return r, 0, 0, false
	}
	return r, minLen, maxLen, true
}

// postFormFile checks the form has a file of a size its policy allows; it
// answers the request when not.
func (h *Handler) postFormFile(w http.ResponseWriter, r *http.Request, bucketName string, form *postForm, minLen, maxLen int64) bool {
	if form.file == nil {
		h.writeError(w, "MalformedPOSTRequest", "Missing file field in multipart form", bucketName, r)
		return false
	}
	if form.size < minLen || form.size > maxLen {
		h.writeError(w, "EntityTooSmall", fmt.Sprintf("File size %d is outside the allowed range [%d, %d]", form.size, minLen, maxLen), bucketName, r)
		return false
	}
	return true
}

// postFormHeaders are the headers the form's object is written with, as a
// PUT carries them: its content type and length, its x-amz-meta-* fields and
// the others AWS documents.
func postFormHeaders(form *postForm, contentType string) http.Header {
	headers := http.Header{}
	if contentType != "" {
		headers.Set("Content-Type", contentType)
	}
	headers.Set("Content-Length", strconv.FormatInt(form.size, 10))
	for k, vs := range form.Value {
		name := strings.ToLower(k)
		if len(vs) > 0 && (strings.HasPrefix(name, "x-amz-meta-") || strings.HasPrefix(name, "x-amz-checksum-") ||
			name == "x-amz-storage-class" || name == "x-amz-server-side-encryption" ||
			slices.ContainsFunc(object.StoredHeaders, func(h string) bool { return strings.EqualFold(h, name) })) {
			headers.Set(k, vs[0])
		}
	}
	return headers
}

// postFormACL is the form's acl, the x-amz-acl of a PUT: held to the bucket's
// Object Ownership and Block Public Access. It answers a refusal itself.
func (h *Handler) postFormACL(w http.ResponseWriter, r *http.Request, bucketName, objectKey, cannedACL string) (string, bool) {
	if cannedACL != "" && !acl.IsValidCannedACL(cannedACL) {
		h.writeError(w, "InvalidArgument", "Invalid canned ACL: "+cannedACL, objectKey, r)
		return "", false
	}
	maps.DeleteFunc(r.Header, func(name string, _ []string) bool {
		return name == "X-Amz-Acl" || strings.HasPrefix(name, "X-Amz-Grant-")
	})
	if cannedACL != "" {
		r.Header.Set("x-amz-acl", cannedACL)
	}
	return cannedACL, h.requireACLHeaderAllowed(w, r, bucketName, objectKey)
}

// answerPostForm answers a form written: a redirect when it asks for one,
// else success_action_status, 200, 201 with the S3 document, or 204.
func (h *Handler) answerPostForm(w http.ResponseWriter, r *http.Request, bucketName, objectKey, etag, redirect, status string) {
	if redirect != "" {
		sep := "?"
		if strings.Contains(redirect, "?") {
			sep = "&"
		}
		//nolint:gosec // G710: success_action_redirect, as in S3: http(s) only, after the write
		http.Redirect(w, r, fmt.Sprintf("%s%sbucket=%s&key=%s&etag=%s",
			redirect, sep, url.QueryEscape(bucketName), url.QueryEscape(objectKey), url.QueryEscape(etag)), http.StatusSeeOther)
		return
	}
	w.Header().Set("ETag", etag)
	switch status {
	case "200":
		w.WriteHeader(http.StatusOK)
	case "201":
		type postResponse struct {
			XMLName  xml.Name `xml:"PostResponse"`
			Location string   `xml:"Location"`
			Bucket   string   `xml:"Bucket"`
			Key      string   `xml:"Key"`
			ETag     string   `xml:"ETag"`
		}
		h.writeXMLResponse(w, http.StatusCreated, postResponse{
			Location: fmt.Sprintf("%s/%s/%s", h.publicAPIURL, bucketName, objectKey),
			Bucket:   bucketName,
			Key:      objectKey,
			ETag:     etag,
		})
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// postCredentialFields are the fields that make a form signed: a form with
// none of them is anonymous.
var postCredentialFields = []string{"policy", "signature", "awsaccesskeyid", "x-amz-signature", "x-amz-algorithm", "x-amz-credential"}

// anonymousPostForm reports a form without a policy or credentials.
func anonymousPostForm(fields map[string][]string) bool {
	for name := range fields {
		if slices.Contains(postCredentialFields, strings.ToLower(name)) {
			return false
		}
	}
	return true
}

// signedPostForm checks the policy of a signed form and its signature, as S3
// does. It gives r as of the signer and the policy's conditions; false when
// it answered the request.
func (h *Handler) signedPostForm(w http.ResponseWriter, r *http.Request, bucketName string, field func(string) string) (*http.Request, []json.RawMessage, bool) {
	isV4 := field("x-amz-algorithm") == "AWS4-HMAC-SHA256"
	if !isV4 && field("AWSAccessKeyId") == "" {
		h.writeError(w, "InvalidRequest", "Missing signature fields (x-amz-algorithm or AWSAccessKeyId)", bucketName, r)
		return r, nil, false
	}
	policyB64 := field("policy")
	policy, code, msg := readPostPolicy(policyB64)
	if code == "" {
		var accessKey string
		if accessKey, code, msg = h.verifyPostSignature(r, field, isV4, policyB64); code == "" {
			// Failing to resolve the signer must deny instead of falling through as anonymous.
			signer, err := h.presignedSigner(r, accessKey, field("x-amz-security-token"))
			if err == nil {
				h.recordAuth("s3_post_policy", "")
				return r.WithContext(context.WithValue(r.Context(), "user", signer)), policy.Conditions, true
			}
			h.recordAuth("s3_post_policy", "AccessDenied")
			code, msg = "AccessDenied", "Access Denied"
		}
	}
	h.writeError(w, code, msg, bucketName, r)
	return r, nil, false
}

// readPostPolicy is a form's policy, unexpired; else the S3 error and its
// message. Its keys are read as written, as AWS reads them. RFC 3339 takes an
// expiration with milliseconds too.
func readPostPolicy(policyB64 string) (policy postPolicy, code, msg string) {
	if policyB64 == "" {
		return policy, "InvalidPolicyDocument", "Missing policy field"
	}
	policyJSON, err := base64.StdEncoding.DecodeString(policyB64)
	if err != nil {
		return policy, "InvalidPolicyDocument", "policy is not valid base64"
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(policyJSON, &doc); err != nil {
		return policy, "InvalidPolicyDocument", "policy is not valid JSON: " + err.Error()
	}
	if json.Unmarshal(doc["expiration"], &policy.Expiration) != nil {
		return policy, "InvalidPolicyDocument", "Invalid Policy: Policy missing expiration."
	}
	if json.Unmarshal(doc["conditions"], &policy.Conditions) != nil {
		return policy, "InvalidPolicyDocument", "Invalid Policy: Policy missing conditions."
	}
	expiry, err := time.Parse(time.RFC3339, policy.Expiration)
	if err != nil {
		return policy, "InvalidPolicyDocument", "Invalid Policy: Invalid 'expiration' value: '" + policy.Expiration + "'"
	}
	if time.Now().UTC().After(expiry) {
		return policy, "AccessDenied", "Invalid according to Policy: Policy expired."
	}
	return policy, "", ""
}

// verifyPostSignature checks a form's signature over its policy, V4 or V2
// (HMAC-SHA1), and gives the access key that signed it; else the S3 error
// and its message.
func (h *Handler) verifyPostSignature(r *http.Request, field func(string) string, isV4 bool, policyB64 string) (accessKey, code, msg string) {
	signatureField := "signature"
	if isV4 {
		signatureField = "x-amz-signature"
	}
	if field(signatureField) == "" {
		return "", "InvalidArgument", "Bucket POST must contain a field named '" + signatureField + "'."
	}
	var secretKey, expected, given string
	var err error
	if isV4 {
		credential := field("x-amz-credential")
		if credential == "" {
			return "", "InvalidRequest", "Missing x-amz-credential"
		}
		parts := strings.Split(credential, "/")
		if len(parts) < 5 {
			return "", "InvalidRequest", "Malformed x-amz-credential"
		}
		accessKey = parts[0]
		if secretKey, err = h.getSecretKeyForCredential(r.Context(), accessKey, field("x-amz-security-token")); err == nil {
			expected, given = h.calculateSignatureV4(policyB64, secretKey, parts[1], parts[2], parts[3]), field("x-amz-signature")
		}
	} else {
		accessKey = field("AWSAccessKeyId")
		if secretKey, err = h.getSecretKeyForAccessKey(r.Context(), accessKey); err == nil {
			expected, given = h.calculateSignatureV2(policyB64, secretKey), field("signature")
		}
	}
	if err != nil {
		h.recordAuth("s3_post_policy", "InvalidAccessKeyId")
		return accessKey, "InvalidAccessKeyId", "The access key does not exist"
	}
	if !hmac.Equal([]byte(expected), []byte(given)) {
		h.recordAuth("s3_post_policy", "SignatureDoesNotMatch")
		return accessKey, "SignatureDoesNotMatch", "The request signature does not match"
	}
	return accessKey, "", ""
}

// postForm is a POST form as S3 reads it, in its order: the fields before the
// file, and the file. What follows the file is not read, as a submit button.
type postForm struct {
	Value    map[string][]string
	file     *os.File
	fileName string // the name the file was sent with
	size     int64
	tags     *object.TagSet // nil without a tagging field
}

// maxPostFields is the most the fields of a form other than its file take, as
// Go reads them; maxPostParts the most fields it has.
const (
	maxPostFields = 10 << 20
	maxPostParts  = 1000
)

// readPostForm reads the form of r. The file, the field named file or
// content, is copied to a temporary file of the storage root; close removes it.
func (h *Handler) readPostForm(r *http.Request) (*postForm, error) {
	form := &postForm{Value: map[string][]string{}}
	parts, err := r.MultipartReader()
	if err != nil {
		return form, err
	}
	room := int64(maxPostFields)
	for read := 0; ; read++ {
		if read == maxPostParts {
			return form, errors.New("the form has too many fields")
		}
		part, err := parts.NextPart()
		if errors.Is(err, io.EOF) {
			return form, nil
		}
		if err != nil {
			return form, err
		}
		// Field names in any case, as S3 takes them.
		name := strings.ToLower(part.FormName())
		switch name {
		case "":
			continue
		case "file", "content":
			form.fileName = part.FileName()
			if form.file, err = os.CreateTemp(h.dataDir, "maxiofs-upload-post-*"); err != nil {
				return form, err
			}
			if form.size, err = io.Copy(form.file, part); err != nil {
				return form, err
			}
			_, err = form.file.Seek(0, io.SeekStart)
			return form, err
		}
		value, err := io.ReadAll(io.LimitReader(part, room+1))
		if err != nil {
			return form, err
		}
		if room -= int64(len(value)); room < 0 {
			return form, errors.New("the fields of the form are too long")
		}
		form.Value[name] = append(form.Value[name], string(value))
	}
}

func (f *postForm) close() {
	if f.file != nil {
		_ = f.file.Close()
		_ = os.Remove(f.file.Name())
	}
}

// postFieldsOutsidePolicy are the form fields a POST policy need not name:
// the policy, its signature and what the signature is checked with.
var postFieldsOutsidePolicy = map[string]bool{
	"policy": true, "signature": true, "awsaccesskeyid": true,
	"x-amz-signature": true, "x-amz-algorithm": true, "x-amz-credential": true,
	"x-amz-date": true, "x-amz-security-token": true,
}

// errPostPolicyMalformed is a condition of a POST policy that S3 does not
// define: a bad request, not a form refused by its policy.
var errPostPolicyMalformed = errors.New("Invalid Policy")

// checkPostPolicy holds a POST form to the conditions its signer wrote, as S3
// does: every condition is met, and every field of the form is named by one,
// so the holder of the form adds nothing the signer did not allow. fields are
// the form's, by lower-case name. It returns the size the file may have.
func checkPostPolicy(conditions []json.RawMessage, bucketName string, fields map[string]string) (minLen, maxLen int64, err error) {
	policy := postConditions{bucketName: bucketName, fields: fields, covered: map[string]bool{}, maxLen: 1<<63 - 1}
	for _, raw := range conditions {
		if err := policy.hold(raw); err != nil {
			return 0, 0, err
		}
	}
	for name := range fields {
		if !policy.covered[name] && !postFieldsOutsidePolicy[name] && !strings.HasPrefix(name, "x-ignore-") {
			return 0, 0, fmt.Errorf("the policy does not allow the field %s", name)
		}
	}
	return policy.minLen, policy.maxLen, nil
}

// postConditions holds a form to the conditions of its policy, one at a time:
// the fields they name, and the sizes the file may have.
type postConditions struct {
	bucketName     string
	fields         map[string]string
	covered        map[string]bool
	minLen, maxLen int64
}

// hold refuses the form when it does not meet a condition: an object of
// fields and their values, or a list of an operator and its two operands.
func (p *postConditions) hold(raw json.RawMessage) error {
	var exact map[string]interface{}
	if json.Unmarshal(raw, &exact) == nil {
		if len(exact) != 1 {
			return fmt.Errorf("%w: a condition names one field", errPostPolicyMalformed)
		}
		for field, v := range exact {
			want, ok := v.(string)
			if err := p.require(field, func(got string) bool { return ok && got == want }); err != nil {
				return err
			}
		}
		return nil
	}

	var list []interface{}
	if json.Unmarshal(raw, &list) != nil || len(list) != 3 {
		return fmt.Errorf("%w: a condition is not one S3 defines", errPostPolicyMalformed)
	}
	op, _ := list[0].(string)
	switch strings.ToLower(op) {
	case "eq", "starts-with":
		return p.holdField(op, list[1], list[2])
	case "content-length-range":
		p.minLen, p.maxLen = int64(toFloat64(list[1])), int64(toFloat64(list[2]))
		return nil
	}
	return fmt.Errorf("%w: a condition is not one S3 defines", errPostPolicyMalformed)
}

// holdField refuses the form when its field is not value, or does not start
// with it.
func (p *postConditions) holdField(op string, field, value interface{}) error {
	name, isField := field.(string)
	want, isValue := value.(string)
	name, named := strings.CutPrefix(name, "$")
	if !isField || !isValue || !named {
		return fmt.Errorf("%w: a %s condition is malformed", errPostPolicyMalformed, op)
	}
	return p.require(name, func(got string) bool {
		return got == want || (!strings.EqualFold(op, "eq") && strings.HasPrefix(got, want))
	})
}

// require refuses the form when what it has in a field does not meet a
// condition. The field may be sent, as a condition names it.
func (p *postConditions) require(field string, met func(string) bool) error {
	name := strings.ToLower(field)
	got := p.fields[name]
	if name == "bucket" {
		got = p.bucketName
	}
	if !met(got) {
		return fmt.Errorf("the %s condition is not met", name)
	}
	p.covered[name] = true
	return nil
}

// toFloat64 converts json.Number / float64 / int values to float64.
func toFloat64(v interface{}) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case json.Number:
		f, _ := n.Float64()
		return f
	case int:
		return float64(n)
	case int64:
		return float64(n)
	}
	return 0
}

// buildCanonicalQueryString builds canonical query string for signing
func buildCanonicalQueryString(query url.Values) string {
	// Sort query parameters
	keys := make([]string, 0, len(query))
	for k := range query {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// Build canonical query string
	var parts []string
	for _, k := range keys {
		for _, v := range query[k] {
			parts = append(parts, fmt.Sprintf("%s=%s", url.QueryEscape(k), url.QueryEscape(v)))
		}
	}

	return strings.Join(parts, "&")
}
