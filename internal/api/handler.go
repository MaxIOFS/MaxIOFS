package api

import (
	"context"
	"encoding/xml"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bandwidth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/inventory"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/metrics"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/maxiofs/maxiofs/pkg/s3compat"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/sirupsen/logrus"
)

// diskUsage returns partition usage stats for the given path.
func diskUsage(path string) (*disk.UsageStat, error) {
	if path == "" {
		return nil, fmt.Errorf("empty path")
	}
	return disk.Usage(path)
}

// Handler handles S3 API requests
type Handler struct {
	bucketManager    bucket.Manager
	objectManager    object.Manager
	authManager      auth.Manager
	metricsManager   metrics.Manager
	s3Handler        *s3compat.Handler
	publicAPIURL     string
	publicConsoleURL string
	consoleListen    string // e.g. ":8081" — used to redirect direct-access browsers to the console port
	dataDir          string
}

// NewHandler creates a new API handler
func NewHandler(
	bucketManager bucket.Manager,
	objectManager object.Manager,
	authManager auth.Manager,
	metricsManager metrics.Manager,
	metadataStore metadata.Store,
	shareManager interface {
		GetShareByObject(ctx context.Context, bucketName, objectKey, tenantID string) (interface{}, error)
	},
	publicAPIURL string,
	publicConsoleURL string,
	consoleListen string,
	dataDir string,
	clusterManager *cluster.Manager,
) *Handler {
	s3Handler := s3compat.NewHandler(bucketManager, objectManager)

	// Configure auth manager for permission checking
	s3Handler.SetAuthManager(authManager)

	// Configure metadata store for versioning support
	if metadataStore != nil {
		s3Handler.SetMetadataStore(metadataStore)
	}

	// Configure share manager for presigned URL validation
	if shareManager != nil {
		s3Handler.SetShareManager(shareManager)
	}

	// Configure public URLs for presigned URL generation
	s3Handler.SetPublicAPIURL(publicAPIURL)

	// Configure dataDir for SOSAPI capacity calculations
	s3Handler.SetDataDir(dataDir)

	s3Handler.SetBandwidthManager(bandwidth.NewManager())
	s3Handler.SetAuthRecorder(metricsManager)

	// Configure cluster manager for cluster mode detection
	if clusterManager != nil {
		s3Handler.SetClusterManager(clusterManager)
	}

	return &Handler{
		bucketManager:    bucketManager,
		objectManager:    objectManager,
		authManager:      authManager,
		metricsManager:   metricsManager,
		s3Handler:        s3Handler,
		publicAPIURL:     publicAPIURL,
		publicConsoleURL: publicConsoleURL,
		consoleListen:    consoleListen,
		dataDir:          dataDir,
	}
}

// SetBackgroundRunner wires S3 background jobs into the server lifecycle.
func (h *Handler) SetBackgroundRunner(ctxProvider func() context.Context, runner func(name string, fn func()) bool) {
	h.s3Handler.SetBackgroundRunner(ctxProvider, runner)
}

// RegisterRoutes registers all S3 API routes
func (h *Handler) RegisterRoutes(router *mux.Router) {
	// Health check endpoint
	router.HandleFunc("/health", h.handleHealth).Methods("GET").Name("Health")
	router.HandleFunc("/ready", h.handleReady).Methods("GET").Name("Ready")

	router.HandleFunc("/", h.handleRoot).Methods("GET", "HEAD").Name("ListBuckets")

	// Bucket operations (support both with and without trailing slash)
	bucketRouter := router.PathPrefix("/{bucket}").Subrouter()
	bucketRouter.Use(h.s3Handler.RequireExpectedBucketOwner, h.s3Handler.AnswerMissingBucket)

	// The object routes come first: their paths never match a bucket's, and an
	// object request then skips the bucket routes.
	objectRouter := bucketRouter.PathPrefix("/{object:.+}").Subrouter()
	objectRouter.Use(h.s3Handler.RequireUTF8Key)

	// Gorilla Mux matches in registration order. The routes that need a query
	// parameter are grouped behind one check, so a request without a query skips
	// them without matching each one's expressions.
	subresources := objectRouter.MatcherFunc(hasQuery).Subrouter()
	subresources.HandleFunc("", h.s3Handler.CreateMultipartUpload).Methods("POST").Queries("uploads", "").Name("CreateMultipartUpload")
	subresources.HandleFunc("", h.s3Handler.ListMultipartUploads).Methods("GET").Queries("uploads", "").Name("ListMultipartUploads")
	subresources.HandleFunc("", h.s3Handler.UploadPart).Methods("PUT").Queries("partNumber", "{partNumber}", "uploadId", "{uploadId}").Name("UploadPart")
	subresources.HandleFunc("", h.s3Handler.ListParts).Methods("GET").Queries("uploadId", "{uploadId}").Name("ListParts")
	subresources.HandleFunc("", h.s3Handler.CompleteMultipartUpload).Methods("POST").Queries("uploadId", "{uploadId}").Name("CompleteMultipartUpload")
	subresources.HandleFunc("", h.s3Handler.AbortMultipartUpload).Methods("DELETE").Queries("uploadId", "{uploadId}").Name("AbortMultipartUpload")

	// Before the version delete: mux matches in order, and `?tagging&versionId=`
	// names a subresource of that version, not the version.
	subresources.HandleFunc("", h.s3Handler.DeleteObjectTagging).Methods("DELETE").Queries("tagging", "").Name("DeleteObjectTagging")

	// Object versioning (with query parameters)
	subresources.HandleFunc("", h.s3Handler.DeleteObjectVersion).Methods("DELETE").Queries("versionId", "{versionId}").Name("DeleteObjectVersion")

	// Restore object
	subresources.HandleFunc("", h.s3Handler.RestoreObject).Methods("POST").Queries("restore", "").Name("RestoreObject")

	// S3 Select
	subresources.HandleFunc("", h.s3Handler.SelectObjectContent).Methods("POST").Queries("select", "").Name("SelectObjectContent")

	// An object's torrent is not served, whatever the method: a PUT is not a write.
	subresources.HandleFunc("", h.s3Handler.NotImplemented).Queries("torrent", "").Name("NotImplemented")

	// Object Lock operations (with query parameters)
	subresources.HandleFunc("", h.s3Handler.GetObjectRetention).Methods("GET").Queries("retention", "").Name("GetObjectRetention")
	subresources.HandleFunc("", h.s3Handler.PutObjectRetention).Methods("PUT").Queries("retention", "").Name("PutObjectRetention")
	subresources.HandleFunc("", h.s3Handler.GetObjectLegalHold).Methods("GET").Queries("legal-hold", "").Name("GetObjectLegalHold")
	subresources.HandleFunc("", h.s3Handler.PutObjectLegalHold).Methods("PUT").Queries("legal-hold", "").Name("PutObjectLegalHold")

	// Object attributes (must be before generic GET)
	subresources.HandleFunc("", h.s3Handler.GetObjectAttributes).Methods("GET").Queries("attributes", "").Name("GetObjectAttributes")

	// Object metadata operations (with query parameters)
	subresources.HandleFunc("", h.s3Handler.GetObjectACL).Methods("GET").Queries("acl", "").Name("GetObjectAcl")
	subresources.HandleFunc("", h.s3Handler.PutObjectACL).Methods("PUT").Queries("acl", "").Name("PutObjectAcl")
	subresources.HandleFunc("", h.s3Handler.GetObjectTagging).Methods("GET").Queries("tagging", "").Name("GetObjectTagging")
	subresources.HandleFunc("", h.s3Handler.PutObjectTagging).Methods("PUT").Queries("tagging", "").Name("PutObjectTagging")

	// Presigned URL operations (must be before basic object operations)
	// V4 presigned URLs contain X-Amz-Algorithm query parameter
	presigned := objectRouter.MatcherFunc(hasQuery).Subrouter()
	presigned.HandleFunc("", h.s3Handler.HandlePresignedRequest).Methods("GET").Queries("X-Amz-Algorithm", "{algorithm}").Name("GetObject")
	presigned.HandleFunc("", h.s3Handler.HandlePresignedRequest).Methods("PUT").Queries("X-Amz-Algorithm", "{algorithm}").Name("PutObject")
	presigned.HandleFunc("", h.s3Handler.HandlePresignedRequest).Methods("DELETE").Queries("X-Amz-Algorithm", "{algorithm}").Name("DeleteObject")
	presigned.HandleFunc("", h.s3Handler.HandlePresignedRequest).Methods("HEAD").Queries("X-Amz-Algorithm", "{algorithm}").Name("HeadObject")
	// V2 presigned URLs contain AWSAccessKeyId query parameter
	presigned.HandleFunc("", h.s3Handler.HandlePresignedRequest).Methods("GET").Queries("AWSAccessKeyId", "{keyid}").Name("GetObject")
	presigned.HandleFunc("", h.s3Handler.HandlePresignedRequest).Methods("PUT").Queries("AWSAccessKeyId", "{keyid}").Name("PutObject")
	presigned.HandleFunc("", h.s3Handler.HandlePresignedRequest).Methods("DELETE").Queries("AWSAccessKeyId", "{keyid}").Name("DeleteObject")
	presigned.HandleFunc("", h.s3Handler.HandlePresignedRequest).Methods("HEAD").Queries("AWSAccessKeyId", "{keyid}").Name("HeadObject")

	// A copy, before PutObject and after the presigned PUT, which PutObject
	// copies too: a source that is not empty, as PutObject tells one.
	objectRouter.HandleFunc("", h.s3Handler.CopyObject).Methods("PUT").MatcherFunc(hasCopySource).Name("CopyObject")

	// Basic object operations (without query parameters - registered LAST)
	objectRouter.HandleFunc("", h.s3Handler.HeadObject).Methods("HEAD").Name("HeadObject")
	objectRouter.HandleFunc("", h.s3Handler.GetObject).Methods("GET").Name("GetObject")
	objectRouter.HandleFunc("", h.s3Handler.PutObject).Methods("PUT").Name("PutObject")
	objectRouter.HandleFunc("", h.s3Handler.DeleteObject).Methods("DELETE").Name("DeleteObject")

	for _, path := range []string{"", "/"} {
		bucketSubresources := bucketRouter.MatcherFunc(hasQuery).Subrouter()

		// Bucket configuration endpoints (with query parameters - must be registered first)
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketLocation).Methods("GET").Queries("location", "").Name("GetBucketLocation")
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketVersioning).Methods("GET").Queries("versioning", "").Name("GetBucketVersioning")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutBucketVersioning).Methods("PUT").Queries("versioning", "").Name("PutBucketVersioning")
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketPolicy).Methods("GET").Queries("policy", "").Name("GetBucketPolicy")
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketPolicyStatus).Methods("GET").Queries("policyStatus", "").Name("GetBucketPolicyStatus")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutBucketPolicy).Methods("PUT").Queries("policy", "").Name("PutBucketPolicy")
		bucketSubresources.HandleFunc(path, h.s3Handler.DeleteBucketPolicy).Methods("DELETE").Queries("policy", "").Name("DeleteBucketPolicy")

		// Object Lock configuration
		bucketSubresources.HandleFunc(path, h.s3Handler.GetObjectLockConfiguration).Methods("GET").Queries("object-lock", "").Name("GetObjectLockConfiguration")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutObjectLockConfiguration).Methods("PUT").Queries("object-lock", "").Name("PutObjectLockConfiguration")

		// Lifecycle configuration
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketLifecycle).Methods("GET").Queries("lifecycle", "").Name("GetBucketLifecycleConfiguration")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutBucketLifecycle).Methods("PUT").Queries("lifecycle", "").Name("PutBucketLifecycleConfiguration")
		bucketSubresources.HandleFunc(path, h.s3Handler.DeleteBucketLifecycle).Methods("DELETE").Queries("lifecycle", "").Name("DeleteBucketLifecycle")

		// CORS configuration
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketCORS).Methods("GET").Queries("cors", "").Name("GetBucketCors")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutBucketCORS).Methods("PUT").Queries("cors", "").Name("PutBucketCors")
		bucketSubresources.HandleFunc(path, h.s3Handler.DeleteBucketCORS).Methods("DELETE").Queries("cors", "").Name("DeleteBucketCors")

		// Bucket Tagging
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketTagging).Methods("GET").Queries("tagging", "").Name("GetBucketTagging")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutBucketTagging).Methods("PUT").Queries("tagging", "").Name("PutBucketTagging")
		bucketSubresources.HandleFunc(path, h.s3Handler.DeleteBucketTagging).Methods("DELETE").Queries("tagging", "").Name("DeleteBucketTagging")

		// Bucket ACL
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketACL).Methods("GET").Queries("acl", "").Name("GetBucketAcl")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutBucketACL).Methods("PUT").Queries("acl", "").Name("PutBucketAcl")

		// Versioning - list all object versions in bucket
		bucketSubresources.HandleFunc(path, h.s3Handler.ListBucketVersions).Methods("GET").Queries("versions", "").Name("ListObjectVersions")

		// ListObjectsV2 (list-type=2) - must be registered BEFORE generic ListObjects
		bucketSubresources.HandleFunc(path, h.s3Handler.ListObjectsV2).Methods("GET").Queries("list-type", "2").Name("ListObjectsV2")

		// Bucket notification
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketNotification).Methods("GET").Queries("notification", "").Name("GetBucketNotificationConfiguration")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutBucketNotification).Methods("PUT").Queries("notification", "").Name("PutBucketNotificationConfiguration")
		bucketSubresources.HandleFunc(path, h.s3Handler.DeleteBucketNotification).Methods("DELETE").Queries("notification", "").Name("DeleteBucketNotification")

		// Bucket website
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketWebsite).Methods("GET").Queries("website", "").Name("GetBucketWebsite")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutBucketWebsite).Methods("PUT").Queries("website", "").Name("PutBucketWebsite")
		bucketSubresources.HandleFunc(path, h.s3Handler.DeleteBucketWebsite).Methods("DELETE").Queries("website", "").Name("DeleteBucketWebsite")

		// Transfer acceleration
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketAccelerateConfiguration).Methods("GET").Queries("accelerate", "").Name("GetBucketAccelerateConfiguration")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutBucketAccelerateConfiguration).Methods("PUT").Queries("accelerate", "").Name("PutBucketAccelerateConfiguration")

		// Request payment
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketRequestPayment).Methods("GET").Queries("requestPayment", "").Name("GetBucketRequestPayment")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutBucketRequestPayment).Methods("PUT").Queries("requestPayment", "").Name("PutBucketRequestPayment")

		// Bucket encryption
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketEncryption).Methods("GET").Queries("encryption", "").Name("GetBucketEncryption")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutBucketEncryption).Methods("PUT").Queries("encryption", "").Name("PutBucketEncryption")
		bucketSubresources.HandleFunc(path, h.s3Handler.DeleteBucketEncryption).Methods("DELETE").Queries("encryption", "").Name("DeleteBucketEncryption")

		// Bucket replication
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketReplication).Methods("GET").Queries("replication", "").Name("GetBucketReplication")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutBucketReplication).Methods("PUT").Queries("replication", "").Name("PutBucketReplication")
		bucketSubresources.HandleFunc(path, h.s3Handler.DeleteBucketReplication).Methods("DELETE").Queries("replication", "").Name("DeleteBucketReplication")

		// Bucket logging
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketLogging).Methods("GET").Queries("logging", "").Name("GetBucketLogging")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutBucketLogging).Methods("PUT").Queries("logging", "").Name("PutBucketLogging")

		// Public access block
		bucketSubresources.HandleFunc(path, h.s3Handler.GetPublicAccessBlock).Methods("GET").Queries("publicAccessBlock", "").Name("GetPublicAccessBlock")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutPublicAccessBlock).Methods("PUT").Queries("publicAccessBlock", "").Name("PutPublicAccessBlock")
		bucketSubresources.HandleFunc(path, h.s3Handler.DeletePublicAccessBlock).Methods("DELETE").Queries("publicAccessBlock", "").Name("DeletePublicAccessBlock")

		// Ownership controls
		bucketSubresources.HandleFunc(path, h.s3Handler.GetOwnershipControls).Methods("GET").Queries("ownershipControls", "").Name("GetBucketOwnershipControls")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutOwnershipControls).Methods("PUT").Queries("ownershipControls", "").Name("PutBucketOwnershipControls")
		bucketSubresources.HandleFunc(path, h.s3Handler.DeleteOwnershipControls).Methods("DELETE").Queries("ownershipControls", "").Name("DeleteBucketOwnershipControls")

		// Inventory configuration (id-specific routes BEFORE list route)
		bucketSubresources.HandleFunc(path, h.s3Handler.GetBucketInventoryConfiguration).Methods("GET").Queries("inventory", "", "id", "{id}").Name("GetBucketInventoryConfiguration")
		bucketSubresources.HandleFunc(path, h.s3Handler.PutBucketInventoryConfiguration).Methods("PUT").Queries("inventory", "", "id", "{id}").Name("PutBucketInventoryConfiguration")
		bucketSubresources.HandleFunc(path, h.s3Handler.DeleteBucketInventoryConfiguration).Methods("DELETE").Queries("inventory", "", "id", "{id}").Name("DeleteBucketInventoryConfiguration")
		bucketSubresources.HandleFunc(path, h.s3Handler.ListBucketInventoryConfigurations).Methods("GET").Queries("inventory", "").Name("ListBucketInventoryConfigurations")

		// Configurations S3 has and MaxIOFS does not keep: never the bucket's own
		// PUT, GET or DELETE.
		for _, sub := range unsupportedBucketSubresources {
			bucketSubresources.HandleFunc(path, h.s3Handler.NotImplemented).Queries(sub, "").Name("NotImplemented")
		}

		// Multipart uploads list — must be before ListObjects (no query constraint) so
		// GET /{bucket}?uploads is not captured by the generic ListObjects route.
		bucketSubresources.HandleFunc(path, h.s3Handler.ListMultipartUploads).Methods("GET").Queries("uploads", "").Name("ListMultipartUploads")

		// Generic bucket operations (without query parameters - registered last)
		bucketRouter.HandleFunc(path, h.s3Handler.HeadBucket).Methods("HEAD").Name("HeadBucket")
		bucketRouter.HandleFunc(path, h.s3Handler.CreateBucket).Methods("PUT").Name("CreateBucket")
		bucketRouter.HandleFunc(path, h.s3Handler.DeleteBucket).Methods("DELETE").Name("DeleteBucket")
		bucketRouter.HandleFunc(path, h.s3Handler.ListObjects).Methods("GET").Name("ListObjects")
	}

	// Batch operations
	bucketRouter.HandleFunc("", h.s3Handler.DeleteObjects).Methods("POST").Queries("delete", "").Name("DeleteObjects")
	bucketRouter.HandleFunc("/", h.s3Handler.DeleteObjects).Methods("POST").Queries("delete", "").Name("DeleteObjects")

	// POST presigned form upload (must be after query-param routes so ?delete is matched first)
	bucketRouter.HandleFunc("", h.s3Handler.HandlePresignedPost).Methods("POST").Name("PostObject")
	bucketRouter.HandleFunc("/", h.s3Handler.HandlePresignedPost).Methods("POST").Name("PostObject")

	// OPTIONS for CORS preflight — BucketCORSMiddleware answers the one a rule
	// allows; what reaches these routes is refused, as AWS refuses it.
	for _, path := range []string{"", "/"} {
		bucketRouter.HandleFunc(path, refusePreflight).Methods("OPTIONS").Name("PreflightRequest")
	}
	objectRouter.HandleFunc("", refusePreflight).Methods("OPTIONS").Name("PreflightRequest")
}

// hasQuery reports whether a request has a query: every route grouped behind
// it needs a query parameter.
// unsupportedBucketSubresources are the bucket configurations of S3 that
// MaxIOFS does not keep.
var unsupportedBucketSubresources = []string{"analytics", "metrics", "intelligent-tiering", "metadataTable", "metadataConfiguration"}

func hasQuery(r *http.Request, _ *mux.RouteMatch) bool {
	return r.URL.RawQuery != ""
}

func hasCopySource(r *http.Request, _ *mux.RouteMatch) bool {
	return r.Header.Get("x-amz-copy-source") != ""
}

// refusePreflight answers a preflight no CORS rule of the bucket allows, with
// AWS's codes: 400 when it names no origin or method, 403 otherwise.
func refusePreflight(w http.ResponseWriter, r *http.Request) {
	status, code, message := http.StatusForbidden, "AccessForbidden",
		"CORSResponse: This CORS request is not allowed. This is usually because the evalution of Origin, request method / Access-Control-Request-Method or Access-Control-Request-Headers are not whitelisted by the resource's CORS spec."
	if r.Header.Get("Origin") == "" || r.Header.Get("Access-Control-Request-Method") == "" {
		status, code, message = http.StatusBadRequest, "BadRequest", "Insufficient information. Origin request header needed."
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, "%s<Error><Code>%s</Code><Message>%s</Message></Error>", xml.Header, code, message)
}

// BucketRoutingMiddleware sends a request about a multipart upload to the node
// the upload was started on.
func (h *Handler) BucketRoutingMiddleware(next http.Handler) http.Handler {
	return h.s3Handler.BucketRoutingMiddleware(next)
}

// S3ClientMiddleware redirects non-S3 client requests to the web console.
// Applied in server.setupRoutes before S3 auth so Authorization: Bearer (console JWT)
// on the same host does not yield 401 before the redirect runs.
//
// AWS can answer XML at the root because its console is a different host; here
// both services are one server and usually one DNS name, so the shape of the
// request is the only way to tell a browser from an SDK.
func (h *Handler) S3ClientMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/health" || p == "/ready" {
			next.ServeHTTP(w, r)
			return
		}
		if !h.isS3Client(r) {
			loc := h.effectiveConsoleRedirectURL(r)
			if strings.TrimSpace(loc) == "" {
				logrus.Error("public_console_url is empty and console redirect URL could not be derived")
				http.Error(w, "console URL not configured", http.StatusServiceUnavailable)
				return
			}
			http.Redirect(w, r, loc, http.StatusTemporaryRedirect) //nolint:gosec // G710: the console URL from the config
			return
		}
		next.ServeHTTP(w, r)
	})
}

// effectiveConsoleRedirectURL returns where browser requests on the S3 API port
func (h *Handler) effectiveConsoleRedirectURL(r *http.Request) string {
	if raw := strings.TrimSpace(h.publicConsoleURL); raw != "" {
		return raw
	}

	// Only when no public console URL is configured, derive one from the request.
	return h.fallbackConsoleURLFromRequest(r)
}

// fallbackConsoleURLFromRequest builds a redirect URL for direct (non-proxy) access:
// same host as the incoming request, but on the console listen port, 8081
// when it names none.
func (h *Handler) fallbackConsoleURLFromRequest(r *http.Request) string {
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	port := (&url.URL{Host: h.consoleListen}).Port()
	if port == "" {
		port = "8081"
	}
	host := (&url.URL{Host: r.Host}).Hostname()
	return proto + "://" + net.JoinHostPort(host, port) + "/"
}

// isS3Client detects whether the request is from an S3 client (CLI, SDK, GUI) vs browser/curl.
func (h *Handler) isS3Client(r *http.Request) bool {
	q := r.URL.Query()
	if q.Has("X-Amz-Algorithm") || q.Has("AWSAccessKeyId") {
		return true
	}

	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "AWS4-HMAC-SHA256") ||
		strings.HasPrefix(auth, "AWS ") ||
		strings.HasPrefix(auth, "AWS4 ") {
		return true
	}

	for key := range r.Header {
		if strings.HasPrefix(strings.ToLower(key), "x-amz-") {
			return true
		}
	}

	// A script's cross-origin request, answered by the bucket's CORS rules: a
	// browser sends Origin there, never when the address is typed.
	if r.Header.Get("Origin") != "" {
		return true
	}

	// Allow GET/HEAD to /{bucket}/{object} so shared/public objects work in browsers.
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && isObjectPath(r.URL.Path) {
		return true
	}

	if r.Method == http.MethodPost && (r.URL.Path == "/" || r.URL.Path == "") &&
		strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		return true
	}

	// A browser's form upload to a bucket (a POST policy): its signature is in
	// the form, and a browser sends nothing else an S3 client does.
	if r.Method == http.MethodPost && !isObjectPath(r.URL.Path) &&
		strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data") {
		return true
	}

	ua := strings.ToLower(r.Header.Get("User-Agent"))
	clients := []string{
		"aws-cli", "aws-sdk", "boto", "boto3", "s3cmd", "s5cmd", "mc", "rclone",
		"cyberduck", "mountainduck", "s3 browser", "s3browser",
		"cloudberry", "msp360", "winscp", "transmit", "dragondisk", "dragon disk",
		"aws-sdk-java", "aws-sdk-go", "aws-sdk-php", "aws-sdk-ruby", "aws-sdk-net", "awssdk",
		"minio", "aws", "s3",
	}
	for _, c := range clients {
		if strings.Contains(ua, c) {
			return true
		}
	}

	return false
}

// isObjectPath returns true if path is /{bucket}/{object...} (at least two segments).
func isObjectPath(path string) bool {
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return false
	}
	parts := strings.Split(trimmed, "/")
	return len(parts) >= 2
}

// BucketCORSMiddleware applies per-bucket CORS rules to S3 requests.
func (h *Handler) BucketCORSMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}

		// Extract bucket name from path: /{bucket} or /{bucket}/{object...}
		trimmed := strings.TrimPrefix(r.URL.Path, "/")
		bucketName := strings.SplitN(trimmed, "/", 2)[0]
		if bucketName == "" {
			next.ServeHTTP(w, r)
			return
		}

		// This runs before authentication, and a preflight carries no
		// credentials: the tenant is the bucket's.
		tenantID := h.s3Handler.BucketTenantID(r, bucketName)

		corsConfig, err := h.bucketManager.GetCORS(r.Context(), tenantID, bucketName)
		if err != nil || corsConfig == nil || len(corsConfig.CORSRules) == 0 {
			next.ServeHTTP(w, r)
			return
		}

		// A preflight names the method and the headers of the request it asks
		// about, and a rule must allow all of them, as in AWS.
		preflight := r.Method == http.MethodOptions
		requestMethod := r.Method
		var requestedHeaders []string
		if preflight {
			requestMethod = r.Header.Get("Access-Control-Request-Method")
			requestedHeaders = corsRequestedHeaders(r.Header.Get("Access-Control-Request-Headers"))
		}

		var matched *bucket.CORSRule
		for i := range corsConfig.CORSRules {
			rule := &corsConfig.CORSRules[i]
			if corsOriginMatches(origin, rule.AllowedOrigins) && corsMethodAllowed(requestMethod, rule.AllowedMethods) &&
				corsHeadersAllowed(requestedHeaders, rule.AllowedHeaders) {
				matched = rule
				break
			}
		}

		if matched == nil {
			next.ServeHTTP(w, r)
			return
		}

		// Apply matched rule headers.
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Add("Vary", "Origin")
		w.Header().Set("Access-Control-Allow-Methods", strings.Join(matched.AllowedMethods, ", "))
		if len(requestedHeaders) > 0 {
			w.Header().Set("Access-Control-Allow-Headers", strings.Join(requestedHeaders, ", "))
		}
		if len(matched.ExposeHeaders) > 0 {
			w.Header().Set("Access-Control-Expose-Headers", strings.Join(matched.ExposeHeaders, ", "))
		}
		if matched.MaxAgeSeconds != nil {
			w.Header().Set("Access-Control-Max-Age", strconv.Itoa(*matched.MaxAgeSeconds))
		}

		// Respond to preflight immediately — don't pass to S3ClientMiddleware.
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// corsOriginMatches reports whether origin matches any entry in the allowed list.
// An entry holds at most one "*", anywhere, as in AWS: "*", "https://*.example.com".
func corsOriginMatches(origin string, allowed []string) bool {
	for _, a := range allowed {
		if wildcardMatch(a, origin) {
			return true
		}
	}
	return false
}

// wildcardMatch reports whether s is pattern, or matches it with the one "*"
// pattern may hold anywhere.
func wildcardMatch(pattern, s string) bool {
	if pattern == s {
		return true
	}
	before, after, wildcard := strings.Cut(pattern, "*")
	return wildcard && !strings.Contains(after, "*") &&
		len(s) >= len(before)+len(after) &&
		strings.HasPrefix(s, before) && strings.HasSuffix(s, after)
}

// corsRequestedHeaders is the list of Access-Control-Request-Headers, lower case.
func corsRequestedHeaders(value string) []string {
	var headers []string
	for _, h := range strings.Split(value, ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			headers = append(headers, h)
		}
	}
	return headers
}

// corsHeadersAllowed reports whether every requested header is allowed by an
// entry of allowed, compared without case.
func corsHeadersAllowed(requested, allowed []string) bool {
	for _, h := range requested {
		ok := false
		for _, a := range allowed {
			if wildcardMatch(strings.ToLower(a), h) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// corsMethodAllowed reports whether method is in the allowed list.
func corsMethodAllowed(method string, allowed []string) bool {
	method = strings.ToUpper(method)
	for _, a := range allowed {
		if strings.ToUpper(a) == method {
			return true
		}
	}
	return false
}

// Health check handlers
func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)

	var capacityTotal, capacityUsed uint64
	if usage, err := diskUsage(h.dataDir); err == nil {
		capacityTotal = usage.Total
		capacityUsed = usage.Used
	}

	w.Write([]byte(fmt.Sprintf(
		`{"status":"healthy","service":"maxiofs","capacity_total":%d,"capacity_used":%d}`,
		capacityTotal, capacityUsed,
	)))
}

func (h *Handler) handleReady(w http.ResponseWriter, r *http.Request) {
	// Check if all components are ready
	if !h.bucketManager.IsReady() || !h.objectManager.IsReady() || !h.authManager.IsReady() {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"status": "not ready"}`))
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status": "ready", "service": "maxiofs"}`))
}

// SetInventoryManager wires the inventory manager into the S3-compatible handler.
func (h *Handler) SetInventoryManager(m *inventory.Manager) {
	h.s3Handler.SetInventoryManager(m)
}

// SetIAMSTSEndpointResolver wires what SOSAPI advertises as the IAM and STS
// endpoint. The resolver returns "" when the IAM surface is disabled.
func (h *Handler) SetIAMSTSEndpointResolver(resolve func() string) {
	h.s3Handler.SetIAMSTSEndpointResolver(resolve)
}

// SetTenantUsage wires how SOSAPI reads the storage a tenant uses on every node.
func (h *Handler) SetTenantUsage(usage func(ctx context.Context, tenant *auth.Tenant) int64) {
	h.s3Handler.SetTenantUsage(usage)
}

// SetClusterSpace wires how SOSAPI reads the room of a cluster whose nodes all
// hold every bucket.
func (h *Handler) SetClusterSpace(space func(ctx context.Context) (capacity, available int64, ok bool)) {
	h.s3Handler.SetClusterSpace(space)
}

// SetReplicationManager sets the replication manager for realtime object replication hooks
func (h *Handler) SetReplicationManager(rm interface {
	QueueRealtimeObject(ctx context.Context, tenantID, bucket, objectKey, action string) error
}) {
	h.s3Handler.SetReplicationManager(rm)
}

// SetUploadRouter sends a request about a multipart upload to the node it was
// started on.
func (h *Handler) SetUploadRouter(m *cluster.Manager) {
	h.s3Handler.SetUploadRouter(m)
}

// handleRoot handles GET / and HEAD /. Non-S3 clients are redirected by S3ClientMiddleware.
func (h *Handler) handleRoot(w http.ResponseWriter, r *http.Request) {
	h.s3Handler.ListBuckets(w, r)
}
