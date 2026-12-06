package s3compat

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/acl"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bandwidth"
	"github.com/maxiofs/maxiofs/internal/bgwork"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/inventory"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/maxiofs/maxiofs/internal/share"
	"github.com/maxiofs/maxiofs/internal/storageclass"
	"github.com/sirupsen/logrus"
	"golang.org/x/time/rate"
)

// getObjectKey extracts object key from mux vars (already decoded by Gorilla Mux)
func getObjectKey(r *http.Request) string {
	vars := mux.Vars(r)
	return vars["object"]
}

// s3URLEncode performs percent-encoding compatible with the S3 encoding-type=url
func s3URLEncode(s string) string {
	const unreservedAndSlash = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~/"
	var buf strings.Builder
	buf.Grow(len(s))
	for i := 0; i < len(s); i++ {
		b := s[i]
		if strings.IndexByte(unreservedAndSlash, b) >= 0 {
			buf.WriteByte(b)
		} else {
			fmt.Fprintf(&buf, "%%%02X", b)
		}
	}
	return buf.String()
}

// generateRequestID generates a SHORT request ID (like MaxIOFS does)
// MaxIOFS uses 16 character hex strings, not 32
func generateRequestID() string {
	b := make([]byte, 8) // 8 bytes = 16 hex chars
	rand.Read(b)
	return strings.ToUpper(hex.EncodeToString(b))
}

// generateAmzId2 generates a host ID for x-amz-id-2 (base64-encoded like AWS S3 and MinIO)
func generateAmzId2() string {
	b := make([]byte, 48) // 48 bytes → 64-char base64
	rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

// addS3CompatHeaders adds S3-compatible headers to all responses
// This ensures compatibility with Veeam and other S3 clients
func addS3CompatHeaders(w http.ResponseWriter) {
	// x-amz-request-id: SHORT request ID (16 chars like MaxIOFS)
	w.Header().Set("X-Amz-Request-Id", generateRequestID())

	// x-amz-id-2: LONG host ID hash (64 chars like MaxIOFS)
	w.Header().Set("X-Amz-Id-2", generateAmzId2())

	// Server header identifying as MaxIOFS
	w.Header().Set("Server", "MaxIOFS")

	// Accept ranges for partial content
	w.Header().Set("Accept-Ranges", "bytes")

	w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Xss-Protection", "1; mode=block")

	w.Header().Set("Vary", "Origin")
	w.Header().Add("Vary", "Accept-Encoding")
}

type Handler struct {
	bucketManager bucket.Manager
	objectManager object.Manager
	authManager   auth.Manager
	shareManager  interface {
		GetShareByObject(ctx context.Context, bucketName, objectKey, tenantID string) (interface{}, error)
	}
	inventoryManager interface {
		GetConfigByID(ctx context.Context, id, tenantID string) (*inventory.InventoryConfig, error)
		ListConfigsByBucket(ctx context.Context, bucketName, tenantID string) ([]*inventory.InventoryConfig, error)
		UpsertConfigByID(ctx context.Context, config *inventory.InventoryConfig) error
		DeleteConfigByID(ctx context.Context, id, tenantID string) error
	}
	metadataStore interface {
		ListObjectVersionsPage(ctx context.Context, bucket, prefix, delimiter, keyMarker, versionIDMarker string, maxKeys int) (*metadata.VersionsPage, error)
		GetObjectVersions(ctx context.Context, bucket, key string) ([]*metadata.ObjectVersion, error)
		GetBucketByName(ctx context.Context, name string) (*metadata.BucketMetadata, error)
		GetMultipartUpload(ctx context.Context, uploadID string) (*metadata.MultipartUploadMetadata, error)
		GetFinishedUpload(ctx context.Context, uploadID string) (*metadata.FinishedUpload, error)
	}
	clusterManager interface {
		IsClusterEnabled() bool
		GetLocalNodeID(ctx context.Context) (string, error)
		GetLocalNodeToken(ctx context.Context) (string, error)
		GetTLSConfig() *tls.Config
	}
	uploadRouter interface {
		UploadNode(ctx context.Context, uploadID string) (*cluster.Node, bool, error)
		PeerMultipartUploads(ctx context.Context, bucket string) ([]object.MultipartUpload, error)
	}
	replicationManager interface {
		QueueRealtimeObject(ctx context.Context, tenantID, bucket, objectKey, action string) error
	}
	backgroundContext func() context.Context
	backgroundRunner  func(name string, fn func()) bool
	localBackground   bgwork.Worker
	publicAPIURL      string
	iamSTSEndpoint    func() string
	tenantUsage       func(ctx context.Context, tenant *auth.Tenant) int64
	clusterSpace      func(ctx context.Context) (capacity, available int64, ok bool)
	dataDir           string       // For calculating disk capacity in SOSAPI
	notifHTTPClient   *http.Client // HTTP client for notification webhooks; defaults to SSRF-blocking client
	authRecorder      authRecorder
	bandwidthManager  *bandwidth.Manager // Per-tenant aggregate transfer throttling; nil = disabled
}

// NewHandler creates a new S3 compatibility handler
func NewHandler(bucketManager bucket.Manager, objectManager object.Manager) *Handler {
	return &Handler{
		bucketManager: bucketManager,
		objectManager: objectManager,
		shareManager:  nil, // Optional, will be set via SetShareManager
	}
}

// SetAuthManager sets the auth manager for permission checking
func (h *Handler) SetAuthManager(am auth.Manager) {
	h.authManager = am
}

// authRecorder counts the sign-ins the handler checks itself: presigned URLs
// and browser form uploads.
type authRecorder interface {
	RecordAuthAttempt(method string, success bool, reason string)
}

// SetAuthRecorder sets where presigned URL and form upload sign-ins are counted.
func (h *Handler) SetAuthRecorder(r authRecorder) {
	h.authRecorder = r
}

// recordAuth counts one sign-in; reason is empty on success.
func (h *Handler) recordAuth(method, reason string) {
	if h.authRecorder != nil {
		h.authRecorder.RecordAuthAttempt(method, reason == "", reason)
	}
}

// presignedFailure is the S3 error code a presigned URL was refused with.
func presignedFailure(err error) string {
	if pe, ok := err.(*presignedValidationError); ok {
		return pe.code
	}
	return "InvalidRequest"
}

// SetBandwidthManager sets the per-tenant bandwidth throttling manager.
func (h *Handler) SetBandwidthManager(m *bandwidth.Manager) {
	h.bandwidthManager = m
}

// tenantBandwidthLimiter returns the shared bandwidth limiter for the tenant that
// owns bucketName, or nil when there is no tenant, no configured cap, or no
// manager. Used to throttle object up/downloads to the tenant's aggregate budget.
func (h *Handler) tenantBandwidthLimiter(ctx context.Context, r *http.Request, bucketName string) *rate.Limiter {
	if h.bandwidthManager == nil || h.authManager == nil {
		return nil
	}
	tenantID := h.resolveBucketTenantID(r, bucketName)
	if tenantID == "" {
		return nil
	}
	tenant, err := h.authManager.GetTenant(ctx, tenantID)
	if err != nil || tenant == nil || tenant.MaxBandwidthBytesPerSec <= 0 {
		return nil
	}
	return h.bandwidthManager.Limiter(tenantID, tenant.MaxBandwidthBytesPerSec)
}

// SetShareManager sets the share manager for validating presigned URLs
func (h *Handler) SetShareManager(sm interface {
	GetShareByObject(ctx context.Context, bucketName, objectKey, tenantID string) (interface{}, error)
}) {
	h.shareManager = sm
}

// SetPublicAPIURL sets the public API URL for presigned URL generation
func (h *Handler) SetPublicAPIURL(url string) {
	h.publicAPIURL = url
}

// SetIAMSTSEndpointResolver wires the resolver SOSAPI uses to decide whether to
// advertise IAM and STS to Veeam, and at which URL.
func (h *Handler) SetIAMSTSEndpointResolver(resolve func() string) {
	h.iamSTSEndpoint = resolve
}

// SetTenantUsage sets how SOSAPI reads the storage a tenant uses on every node
// of the cluster.
func (h *Handler) SetTenantUsage(usage func(ctx context.Context, tenant *auth.Tenant) int64) {
	h.tenantUsage = usage
}

// SetClusterSpace sets how SOSAPI reads the room of a cluster whose nodes all
// hold every bucket; ok is false for any other node, which reports its disk.
func (h *Handler) SetClusterSpace(space func(ctx context.Context) (capacity, available int64, ok bool)) {
	h.clusterSpace = space
}

// SetDataDir sets the data directory for disk capacity calculations
func (h *Handler) SetDataDir(dataDir string) {
	h.dataDir = dataDir
}

// SetInventoryManager sets the inventory manager for S3 BucketInventory operations
func (h *Handler) SetInventoryManager(im interface {
	GetConfigByID(ctx context.Context, id, tenantID string) (*inventory.InventoryConfig, error)
	ListConfigsByBucket(ctx context.Context, bucketName, tenantID string) ([]*inventory.InventoryConfig, error)
	UpsertConfigByID(ctx context.Context, config *inventory.InventoryConfig) error
	DeleteConfigByID(ctx context.Context, id, tenantID string) error
}) {
	h.inventoryManager = im
}

// buildLocationURL constructs the absolute <Location> URL for CompleteMultipartUpload
func (h *Handler) buildLocationURL(r *http.Request, bucketName, objectKey string) string {
	// Determine scheme: use https unless we know the server is plain http.
	scheme := "https"
	if r.TLS == nil && !strings.HasPrefix(h.publicAPIURL, "https") {
		scheme = "http"
	}

	host := r.Host
	if host != "" {
		// Strip port for the prefix comparison only.
		hostname := host
		if h2, _, err := net.SplitHostPort(host); err == nil {
			hostname = h2
		}
		// Virtual-hosted-style: the Host header is "{bucket}.{anything}".
		if strings.HasPrefix(hostname, bucketName+".") {
			return fmt.Sprintf("%s://%s/%s", scheme, host, objectKey)
		}
		// Path-style: preserve the host as-is (including any port).
		return fmt.Sprintf("%s://%s/%s/%s", scheme, host, bucketName, objectKey)
	}

	// Fallback: use the configured publicAPIURL.
	if h.publicAPIURL != "" {
		base := strings.TrimRight(h.publicAPIURL, "/")
		return fmt.Sprintf("%s/%s/%s", base, bucketName, objectKey)
	}

	// Last resort: relative path (should never be reached in production).
	return "/" + bucketName + "/" + objectKey
}

// SetClusterManager sets the cluster manager for checking cluster status and read routing.
func (h *Handler) SetClusterManager(cm interface {
	IsClusterEnabled() bool
	GetLocalNodeID(ctx context.Context) (string, error)
	GetLocalNodeToken(ctx context.Context) (string, error)
	GetTLSConfig() *tls.Config
}) {
	h.clusterManager = cm
}

// SetUploadRouter makes a request about a multipart upload go to the node the
// upload was started on, and the listing of uploads cover every node.
func (h *Handler) SetUploadRouter(ur interface {
	UploadNode(ctx context.Context, uploadID string) (*cluster.Node, bool, error)
	PeerMultipartUploads(ctx context.Context, bucket string) ([]object.MultipartUpload, error)
}) {
	h.uploadRouter = ur
}

// SetReplicationManager sets the replication manager for realtime object replication
func (h *Handler) SetReplicationManager(rm interface {
	QueueRealtimeObject(ctx context.Context, tenantID, bucket, objectKey, action string) error
}) {
	h.replicationManager = rm
}

// SetBackgroundRunner connects S3 jobs that must survive client disconnects to
// the server lifecycle. The context provider supplies the shutdown context;
// request values are still taken from the HTTP request context.
func (h *Handler) SetBackgroundRunner(ctxProvider func() context.Context, runner func(name string, fn func()) bool) {
	h.backgroundContext = ctxProvider
	h.backgroundRunner = runner
}

// StopBackgroundJobs stops jobs owned by a standalone Handler. The server sets
// its own runner, so production shutdown waits through Server.goWorker instead.
func (h *Handler) StopBackgroundJobs() {
	h.localBackground.Stop()
}

func (h *Handler) runBackground(name string, fn func()) bool {
	if h.backgroundRunner != nil {
		return h.backgroundRunner(name, fn)
	}
	return h.localBackground.Spawn(fn)
}

func (h *Handler) backgroundJobContext(reqCtx context.Context) context.Context {
	values := context.WithoutCancel(reqCtx)
	if h.backgroundContext == nil {
		return values
	}
	bgCtx := h.backgroundContext()
	if bgCtx == nil {
		return values
	}
	return requestValuesShutdownContext{values: values, shutdown: bgCtx}
}

type requestValuesShutdownContext struct {
	values   context.Context
	shutdown context.Context
}

func (c requestValuesShutdownContext) Deadline() (time.Time, bool) {
	return c.shutdown.Deadline()
}

func (c requestValuesShutdownContext) Done() <-chan struct{} {
	return c.shutdown.Done()
}

func (c requestValuesShutdownContext) Err() error {
	return c.shutdown.Err()
}

func (c requestValuesShutdownContext) Value(key interface{}) interface{} {
	return c.values.Value(key)
}

// BucketRoutingMiddleware sends a request about a multipart upload to the node
// the upload was started on.
func (h *Handler) BucketRoutingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.proxyUploadRequest(w, r) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// writeDataUnavailable answers a read whose data no node holding it served:
// the object is there and the client retries. It reports whether err was that.
func (h *Handler) writeDataUnavailable(w http.ResponseWriter, r *http.Request, key string, err error) bool {
	if !errors.Is(err, object.ErrDataUnavailable) {
		return false
	}
	w.Header().Set("Retry-After", "1")
	h.writeError(w, "ServiceUnavailable", "No node that holds the object's data answered; retry the request", key, r)
	return true
}

// partBounds are the bytes of part n of obj and how many parts it has, 0 for
// an object written whole, or before part sizes were kept, which is read as
// its only part; ok is false when obj has no part n.
func partBounds(obj *object.Object, n int) (start, end int64, count int, ok bool) {
	if len(obj.Parts) == 0 {
		return 0, obj.Size - 1, 0, n == 1
	}
	for _, run := range obj.Parts {
		count += run.Count
	}
	before := n - 1
	for _, run := range obj.Parts {
		if before < run.Count {
			start += int64(before) * run.Size
			return start, start + run.Size - 1, count, true
		}
		start += int64(run.Count) * run.Size
		before -= run.Count
	}
	return 0, 0, 0, false
}

// readPart decides a read of the part its partNumber names: the part's bytes
// and how many parts obj has, or that the read was answered with an error.
func (h *Handler) readPart(w http.ResponseWriter, r *http.Request, obj *object.Object, key string) (start, end int64, count int, refused bool) {
	if r.Header.Get("Range") != "" {
		h.writeError(w, "InvalidRequest", "Cannot specify both Range header and partNumber query parameter", key, r)
		return 0, 0, 0, true
	}
	n, err := strconv.Atoi(r.URL.Query().Get("partNumber"))
	if err != nil || n < 1 || n > 10000 {
		h.writeError(w, "InvalidArgument", "Part number must be an integer between 1 and 10000, inclusive", key, r)
		return 0, 0, 0, true
	}
	start, end, count, ok := partBounds(obj, n)
	if !ok {
		h.writeError(w, "InvalidPartNumber", "The requested partnumber is not satisfiable", key, r)
		return 0, 0, 0, true
	}
	return start, end, count, false
}

// responseOverrides are the headers a read asks to be sent in its response-*
// parameters, by header name.
func responseOverrides(query url.Values) map[string]string {
	overrides := make(map[string]string)
	for _, name := range append([]string{"Content-Type"}, object.StoredHeaders...) {
		if v := query.Get("response-" + strings.ToLower(name)); v != "" {
			overrides[name] = v
		}
	}
	return overrides
}

// maxUserMetadataSize is the most user metadata a write can give.
const maxUserMetadataSize = 2048

// userMetadataSize is the size S3 limits of the user metadata in headers: the
// bytes of each name, without x-amz-meta-, and of each value.
func userMetadataSize(headers http.Header) int {
	size := 0
	for name, values := range headers {
		if lower := strings.ToLower(name); strings.HasPrefix(lower, "x-amz-meta-") {
			size += len(lower) - len("x-amz-meta-")
			for _, v := range values {
				size += len(v)
			}
		}
	}
	return size
}

// writeHeadersRefused answers a write whose headers S3 refuses: a storage
// class an object cannot be in or, when they give the object's user
// metadata, more of it than 2 KB.
func (h *Handler) writeHeadersRefused(w http.ResponseWriter, r *http.Request, key string, headers http.Header, givesMetadata bool) bool {
	if class := headers.Get("x-amz-storage-class"); class != "" && !storageclass.Known(class) {
		h.writeError(w, "InvalidStorageClass", "The storage class you specified is not valid", key, r)
		return true
	}
	if givesMetadata && userMetadataSize(headers) > maxUserMetadataSize {
		h.writeError(w, "MetadataTooLarge", "Your metadata headers exceed the maximum allowed metadata size", key, r)
		return true
	}
	return false
}

// RequireExpectedBucketOwner refuses a request whose x-amz-expected-bucket-owner
// names another owner than the bucket's, as AWS does (403). The account AWS
// names there is the tenant the bucket is in, or the user that owns it.
func (h *Handler) RequireExpectedBucketOwner(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expected := r.Header.Get("x-amz-expected-bucket-owner")
		bucketName := mux.Vars(r)["bucket"]
		if expected == "" || bucketName == "" || h.metadataStore == nil {
			next.ServeHTTP(w, r)
			return
		}
		meta, err := h.metadataStore.GetBucketByName(r.Context(), bucketName)
		switch {
		case errors.Is(err, metadata.ErrBucketNotFound):
			// The handler answers NoSuchBucket.
		case err != nil:
			h.writeError(w, "InternalError", err.Error(), bucketName, r)
			return
		case expected != meta.OwnerID && (meta.TenantID == "" || expected != meta.TenantID):
			h.writeError(w, "AccessDenied", "Access Denied", bucketName, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// AnswerMissingBucket answers a request without credentials about a bucket that
// exists in no tenant with NoSuchBucket, as AWS does; it lets nothing through.
// Creating a bucket, and a preflight, are left to be refused as they are.
func (h *Handler) AnswerMissingBucket(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vars := mux.Vars(r)
		bucketName := vars["bucket"]
		_, signed := auth.GetUserFromContext(r.Context())
		creating := r.Method == http.MethodPut && vars["object"] == "" && r.URL.RawQuery == ""
		if signed || bucketName == "" || h.metadataStore == nil || creating || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		if _, err := h.metadataStore.GetBucketByName(r.Context(), bucketName); errors.Is(err, metadata.ErrBucketNotFound) {
			h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireUTF8Key refuses a request whose key is not UTF-8, as AWS refuses it:
// no object can have it.
func (h *Handler) RequireUTF8Key(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key := mux.Vars(r)["object"]; !utf8.ValidString(key) {
			h.writeError(w, "InvalidURI", "Couldn't parse the specified URI.", key, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// writeObjectNameError answers a request for a key no object can have.
func (h *Handler) writeObjectNameError(w http.ResponseWriter, r *http.Request, key string, err error) bool {
	switch {
	case errors.Is(err, object.ErrKeyTooLong):
		h.writeError(w, "KeyTooLongError", "Your key is too long", key, r)
	case errors.Is(err, object.ErrInvalidObjectName):
		h.writeError(w, "InvalidArgument", "The object key is not valid: it is empty", key, r)
	default:
		return false
	}
	return true
}

// errNoClusterIdentity: this node cannot sign a request to another node.
var errNoClusterIdentity = errors.New("no cluster identity to forward the request")

// forwardToNode sends the request to node's S3 API as this node, with the
// caller's identity, and returns the node's answer.
func (h *Handler) forwardToNode(r *http.Request, node *cluster.Node) (*http.Response, error) {
	nodeID, err := h.clusterManager.GetLocalNodeID(r.Context())
	if err != nil {
		return nil, fmt.Errorf("%w: local node ID: %v", errNoClusterIdentity, err)
	}
	clusterToken, err := h.clusterManager.GetLocalNodeToken(r.Context())
	if err != nil {
		return nil, fmt.Errorf("%w: cluster token: %v", errNoClusterIdentity, err)
	}
	var userID, tenantID, roles string
	if user, _ := auth.GetUserFromContext(r.Context()); user != nil {
		userID = user.ID
		tenantID = user.TenantID
		roles = strings.Join(user.Roles, ",")
	}
	setForwardedFacts(r)
	return cluster.NewProxyClient(h.clusterManager.GetTLSConfig()).
		ProxyToNodeAPIURL(r.Context(), node, r, nodeID, clusterToken, userID, tenantID, roles)
}

// setForwardedFacts gives r, forwarded to another node, what this node found
// of it: its client's address, and whether it came over HTTPS. The node it
// reaches evaluates it so (aws:SourceIp, aws:SecureTransport, SSE-C).
func setForwardedFacts(r *http.Request) {
	facts := bucket.RequestFactsFrom(r.Context())
	r.Header.Del(cluster.SecureTransportHeader)
	r.Header.Del(cluster.ClientIPHeader)
	if facts.SecureTransport {
		r.Header.Set(cluster.SecureTransportHeader, "true")
	}
	if facts.SourceIP != "" {
		r.Header.Set(cluster.ClientIPHeader, facts.SourceIP)
	}
}

// proxyUploadRequest sends a request about a multipart upload to the node the
// upload was started on, which holds its parts. A node that does not answer is
// answered 503, as the upload is still there; one no longer in the cluster
// took its uploads with it.
func (h *Handler) proxyUploadRequest(w http.ResponseWriter, r *http.Request) bool {
	uploadID := r.URL.Query().Get("uploadId")
	if uploadID == "" || h.uploadRouter == nil || h.clusterManager == nil || r.Header.Get("X-MaxIOFS-Proxied") == "true" {
		return false
	}
	node, local, err := h.uploadRouter.UploadNode(r.Context(), uploadID)
	if local {
		return false
	}
	if errors.Is(err, cluster.ErrNodeNotFound) {
		h.writeError(w, "NoSuchUpload", "The specified multipart upload does not exist", uploadID, r)
		return true
	}
	if err == nil {
		var resp *http.Response
		if resp, err = h.forwardToNode(r, node); err == nil {
			defer resp.Body.Close()
			cluster.NewProxyClient(nil).CopyResponseToWriter(w, resp) //nolint:errcheck
			return true
		}
	}
	logrus.WithError(err).WithField("upload_id", uploadID).Warn("The node of a multipart upload could not be reached")
	w.Header().Set("Retry-After", "1")
	h.writeError(w, "ServiceUnavailable", "The node that holds this multipart upload could not be reached", uploadID, r)
	return true
}

// tenantBucketCount is the number of buckets a tenant has. Every node of a
// cluster holds every bucket.
func (h *Handler) tenantBucketCount(ctx context.Context, tenantID string) (int64, error) {
	buckets, err := h.bucketManager.ListBuckets(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	return int64(len(buckets)), nil
}

// SetMetadataStore sets the metadata store for accessing object versions
func (h *Handler) SetMetadataStore(ms interface {
	ListObjectVersionsPage(ctx context.Context, bucket, prefix, delimiter, keyMarker, versionIDMarker string, maxKeys int) (*metadata.VersionsPage, error)
	GetObjectVersions(ctx context.Context, bucket, key string) ([]*metadata.ObjectVersion, error)
	GetBucketByName(ctx context.Context, name string) (*metadata.BucketMetadata, error)
	GetMultipartUpload(ctx context.Context, uploadID string) (*metadata.MultipartUploadMetadata, error)
	GetFinishedUpload(ctx context.Context, uploadID string) (*metadata.FinishedUpload, error)
}) {
	h.metadataStore = ms
}

// S3 XML response structures
type ListAllMyBucketsResult struct {
	XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListAllMyBucketsResult"`
	Owner   Owner    `xml:"Owner"`
	Buckets Buckets  `xml:"Buckets"`
}

type Owner struct {
	ID          string `xml:"ID"`
	DisplayName string `xml:"DisplayName,omitempty"`
}

type Buckets struct {
	Bucket []BucketInfo `xml:"Bucket"`
}

type BucketInfo struct {
	Name         string `xml:"Name"`
	CreationDate s3Time `xml:"CreationDate"`
	// BucketRegion: AWS includes this in ListBuckets; some clients (e.g. VEEAM) may use it
	// to detect region-aware backends and adjust behavior (e.g. multi-bucket option).
	BucketRegion string `xml:"BucketRegion,omitempty"`
}

type ListBucketResult struct {
	XMLName        xml.Name       `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
	Name           string         `xml:"Name"`
	Prefix         string         `xml:"Prefix"`
	Marker         string         `xml:"Marker"`
	MaxKeys        int            `xml:"MaxKeys"`
	Delimiter      string         `xml:"Delimiter,omitempty"`
	IsTruncated    bool           `xml:"IsTruncated"`
	NextMarker     string         `xml:"NextMarker,omitempty"`
	EncodingType   string         `xml:"EncodingType,omitempty"`
	Contents       []ObjectInfo   `xml:"Contents"`
	CommonPrefixes []CommonPrefix `xml:"CommonPrefixes"`
}

// ListBucketResultV2 is the response struct for ListObjectsV2 (list-type=2).
// The root element is still <ListBucketResult> per the AWS S3 spec.
type ListBucketResultV2 struct {
	XMLName               xml.Name       `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
	Name                  string         `xml:"Name"`
	Prefix                string         `xml:"Prefix"`
	Delimiter             string         `xml:"Delimiter,omitempty"`
	MaxKeys               int            `xml:"MaxKeys"`
	KeyCount              int            `xml:"KeyCount"`
	IsTruncated           bool           `xml:"IsTruncated"`
	ContinuationToken     string         `xml:"ContinuationToken,omitempty"`
	NextContinuationToken string         `xml:"NextContinuationToken,omitempty"`
	StartAfter            string         `xml:"StartAfter,omitempty"`
	EncodingType          string         `xml:"EncodingType,omitempty"`
	Contents              []ObjectInfo   `xml:"Contents"`
	CommonPrefixes        []CommonPrefix `xml:"CommonPrefixes"`
}

// s3TimeLayout is how AWS writes a time in an S3 document: UTC, to the
// millisecond.
const s3TimeLayout = "2006-01-02T15:04:05.000Z"

// s3Time is a time of an S3 document, written in s3TimeLayout.
type s3Time time.Time

func (t s3Time) MarshalText() ([]byte, error) {
	return []byte(time.Time(t).UTC().Format(s3TimeLayout)), nil
}

// UnmarshalText reads a time as time.Time does.
func (t *s3Time) UnmarshalText(text []byte) error {
	var parsed time.Time
	err := parsed.UnmarshalText(text)
	*t = s3Time(parsed)
	return err
}

type ObjectInfo struct {
	Key          string `xml:"Key"`
	LastModified s3Time `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
	StorageClass string `xml:"StorageClass"`
	Owner        *Owner `xml:"Owner,omitempty"`
}

type CommonPrefix struct {
	Prefix string `xml:"Prefix"`
}

// LocationConstraintResponse is the XML response for GetBucketLocation.
// AWS S3 returns <LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">region</LocationConstraint>.
type LocationConstraintResponse struct {
	XMLName  xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ LocationConstraint"`
	Location string   `xml:",chardata"`
}

type Error struct {
	XMLName xml.Name `xml:"Error"`
	Code    string   `xml:"Code"`
	Message string   `xml:"Message"`

	// Resource-specific context fields (only one is set per error)
	Key        string `xml:"Key,omitempty"`        // object errors: NoSuchKey, etc.
	BucketName string `xml:"BucketName,omitempty"` // bucket errors: NoSuchBucket, etc.
	Resource   string `xml:"Resource,omitempty"`   // generic fallback

	// Auth error context — populated by AWS for credential/signature errors
	AWSAccessKeyId string `xml:"AWSAccessKeyId,omitempty"` // InvalidAccessKeyId, SignatureDoesNotMatch

	// An expired presigned URL: AWS names its X-Amz-Expires, when it expired
	// and the server's time.
	XAmzExpires string `xml:"X-Amz-Expires,omitempty"`
	ExpiresDate string `xml:"Expires,omitempty"`    // ISO-8601 expiration time
	ServerTime  string `xml:"ServerTime,omitempty"` // ISO-8601 server time at rejection

	RequestId string `xml:"RequestId"`
	HostId    string `xml:"HostId"`
}

// Service operations
func (h *Handler) ListBuckets(w http.ResponseWriter, r *http.Request) {
	// Log every ListBuckets request at Info so the "first" probe (e.g. VEEAM wizard screen 2) is visible.
	// If this never appears when adding the repo, the request is not reaching the S3 API (check URL/port).
	logrus.WithFields(logrus.Fields{
		"method": r.Method,
		"path":   r.URL.Path,
		"host":   r.Host,
		"remote": r.RemoteAddr,
		"ua":     r.Header.Get("User-Agent"),
	}).Debug("S3 API: ListBuckets request")

	// Add S3-compatible headers FIRST
	addS3CompatHeaders(w)

	// Get tenant ID from authenticated user
	// Empty string for global admins (who can see all tenants)
	tenantID := h.getTenantIDFromRequest(r)

	// Filter buckets by tenant ownership and user permissions
	user, userExists := auth.GetUserFromContext(r.Context())
	if !userExists {
		h.writeError(w, "AccessDenied", "Access Denied.", "", r)
		return
	}

	// Every node of a cluster holds every bucket.
	buckets, err := h.bucketManager.ListBuckets(r.Context(), tenantID)
	if err != nil {
		h.writeError(w, "InternalError", err.Error(), "", r)
		return
	}

	if !h.userCanPerformS3ActionAnywhere(r.Context(), user, auth.ActionListAllMyBuckets) {
		h.writeError(w, "AccessDenied", "Access Denied", "", r)
		return
	}

	var filteredBuckets []bucket.Bucket
	for _, b := range buckets {
		bucketTenantID := b.TenantID
		if b.OwnerType == "tenant" && bucketTenantID == "" {
			bucketTenantID = b.OwnerID
		}
		if h.userCanPerformS3ActionInTenant(r.Context(), user, bucketTenantID,
			auth.ActionListBucket, bucketARN(b.Name)) {
			filteredBuckets = append(filteredBuckets, b)
		}
	}

	result := ListAllMyBucketsResult{
		Owner: Owner{ID: user.ID},
		Buckets: Buckets{
			Bucket: make([]BucketInfo, len(filteredBuckets)),
		},
	}

	for i, bucket := range filteredBuckets {
		result.Buckets.Bucket[i] = BucketInfo{
			Name:         bucket.Name,
			CreationDate: s3Time(bucket.CreatedAt),
			BucketRegion: "us-east-1",
		}
	}

	h.writeXMLResponse(w, http.StatusOK, result)
}

// Bucket operations
func (h *Handler) CreateBucket(w http.ResponseWriter, r *http.Request) {
	bucketName := mux.Vars(r)["bucket"]
	addS3CompatHeaders(w)
	userAgent := r.Header.Get("User-Agent")
	isVeeam := isVeeamClient(userAgent)
	if isVeeam && isVeeamTestBucket(bucketName) {
		writeVeeamTestBucketRefusal(w, bucketName, userAgent)
		return
	}
	logrus.WithFields(logrus.Fields{
		"bucket":     bucketName,
		"user_agent": userAgent,
		"is_veeam":   isVeeam,
	}).Debug("S3 API: CreateBucket")
	if isVeeam {
		logrus.WithFields(logrus.Fields{
			"bucket": bucketName,
		}).Debug("Veeam normal bucket creation - allowing")
	}

	user, userExists := auth.GetUserFromContext(r.Context())
	if !userExists {
		logrus.WithFields(logrus.Fields{
			"bucket": bucketName,
			"method": "CreateBucket",
		}).Warn("Unauthenticated bucket creation attempt")
		h.writeError(w, "AccessDenied", "Authentication required to create buckets", bucketName, r)
		return
	}
	ownership, createACL, ok := h.createBucketRequest(w, r, user, bucketName)
	if !ok {
		return
	}
	tenantID := user.TenantID
	if !h.tenantHasRoomForABucket(w, r, tenantID, bucketName) {
		return
	}
	if err := h.bucketManager.CreateBucket(r.Context(), tenantID, bucketName, user.ID); err != nil {
		h.writeCreateBucketError(w, r, user, bucketName, createACL, err)
		return
	}
	if !h.settleNewBucket(w, r, tenantID, bucketName, ownership, createACL) {
		return
	}
	// AWS S3 requires a Location header on successful bucket creation.
	// Value is always "/{bucketName}" regardless of addressing style.
	w.Header().Set("Location", "/"+bucketName)
	w.WriteHeader(http.StatusOK)
}

// isVeeamTestBucket reports whether a bucket is one of those Veeam creates to
// probe for auto-provisioning.
func isVeeamTestBucket(bucketName string) bool {
	return strings.HasPrefix(bucketName, "veeamtest-") || strings.HasPrefix(bucketName, "veeam-test-bucket")
}

// writeVeeamTestBucketRefusal refuses Veeam the test buckets it creates to
// probe for auto-provisioning, with the headers that make it turn that off.
func writeVeeamTestBucketRefusal(w http.ResponseWriter, bucketName, userAgent string) {
	errorBody := `<?xml version="1.0" encoding="UTF-8"?>
<Error>
  <Code>MethodNotAllowed</Code>
  <Message>Bucket creation not supported</Message>
  <Resource>/` + html.EscapeString(bucketName) + `</Resource>
  <RequestId>veeam-disable-autoprov</RequestId>
</Error>`
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Content-Length", strconv.Itoa(len(errorBody)))
	w.Header().Set("x-amz-request-id", "veeam-disable-autoprov")
	w.Header().Set("x-amz-id-2", "localserver")
	w.Header().Set("Date", time.Now().UTC().Format(http.TimeFormat))
	w.Header().Set("Connection", "close")
	w.Header().Set("Server", "S3Compatible")
	w.WriteHeader(http.StatusMethodNotAllowed)
	w.Write([]byte(errorBody)) //nolint:errcheck,gosec // G705: the name is escaped
	logrus.WithFields(logrus.Fields{
		"bucket":     bucketName,
		"user_agent": userAgent,
	}).Warn("Blocked Veeam test bucket — returned 405 with headers to disable auto-provisioning")
}

// createBucketRequest checks what a bucket is asked to be created with, as
// AWS does: the permission to create it, and that of each setting asked,
// Object Lock, an ownership, an ACL. It gives the ownership, BucketOwnerEnforced
// unless asked otherwise, and the ACL; false when it answered the request.
func (h *Handler) createBucketRequest(w http.ResponseWriter, r *http.Request, user *auth.User, bucketName string) (string, *acl.ACL, bool) {
	allowed := func(action string) bool {
		return h.userCanPerformS3ActionInTenant(r.Context(), user, user.TenantID, action, bucketARN(bucketName))
	}
	if !allowed(auth.ActionCreateBucket) {
		h.writeError(w, "AccessDenied", "You do not have permission to create buckets", bucketName, r)
		return "", nil, false
	}
	if strings.EqualFold(r.Header.Get("x-amz-bucket-object-lock-enabled"), "true") &&
		(!allowed(auth.ActionPutBucketObjectLockConfiguration) || !allowed(auth.ActionPutBucketVersioning)) {
		h.writeError(w, "AccessDenied", "Access Denied", bucketName, r)
		return "", nil, false
	}
	ownership := r.Header.Get("x-amz-object-ownership")
	switch {
	case ownership == "":
		ownership = bucket.ObjectOwnershipBucketOwnerEnforced
	case !bucket.ValidObjectOwnership(ownership):
		h.writeError(w, "InvalidArgument", "Invalid x-amz-object-ownership header: "+ownership, bucketName, r)
		return "", nil, false
	case !allowed(auth.ActionPutBucketOwnership):
		h.writeError(w, "AccessDenied", "Access Denied", bucketName, r)
		return "", nil, false
	}
	cannedACL := r.Header.Get("x-amz-acl")
	if cannedACL == "" {
		return ownership, nil, true
	}
	createACL := cannedBucketACL(r, cannedACL)
	switch {
	case createACL == nil:
		h.writeError(w, "InvalidArgument", "Invalid canned ACL: "+cannedACL, bucketName, r)
	case ownership == bucket.ObjectOwnershipBucketOwnerEnforced && !acl.OwnerOnlyCannedACL(cannedACL):
		h.writeError(w, "InvalidBucketAclWithObjectOwnership",
			"Bucket cannot have ACLs set with ObjectOwnership's BucketOwnerEnforced setting", bucketName, r)
	case !allowed(auth.ActionPutBucketAcl):
		h.writeError(w, "AccessDenied", "Access Denied", bucketName, r)
	default:
		return ownership, createACL, true
	}
	return "", nil, false
}

// tenantHasRoomForABucket reports whether the tenant may have one bucket
// more; it answers the request when not.
func (h *Handler) tenantHasRoomForABucket(w http.ResponseWriter, r *http.Request, tenantID, bucketName string) bool {
	if tenantID == "" {
		return true
	}
	tenant, err := h.authManager.GetTenant(r.Context(), tenantID)
	if err != nil {
		logrus.WithError(err).WithField("tenantID", tenantID).Error("Failed to get tenant for quota check")
		h.writeError(w, "InternalError", "Failed to verify tenant quota", bucketName, r)
		return false
	}
	if tenant.MaxBuckets <= 0 {
		return true
	}
	count, err := h.tenantBucketCount(r.Context(), tenantID)
	if err != nil {
		logrus.WithError(err).WithField("tenantID", tenantID).Error("Failed to count the tenant's buckets")
		h.writeError(w, "InternalError", "Failed to verify tenant quota", bucketName, r)
		return false
	}
	if count < int64(tenant.MaxBuckets) {
		return true
	}
	logrus.WithFields(logrus.Fields{
		"bucket":         bucketName,
		"tenantID":       tenantID,
		"currentBuckets": count,
		"maxBuckets":     tenant.MaxBuckets,
	}).Warn("Tenant bucket quota exceeded")
	h.writeError(w, "QuotaExceeded",
		fmt.Sprintf("Tenant bucket quota exceeded (%d/%d). Cannot create more buckets.", count, tenant.MaxBuckets), bucketName, r)
	return false
}

// writeCreateBucketError answers a bucket that could not be created. One the
// caller already owns is created again, as AWS does in us-east-1.
func (h *Handler) writeCreateBucketError(w http.ResponseWriter, r *http.Request, user *auth.User, bucketName string, createACL *acl.ACL, err error) {
	tenantID := user.TenantID
	switch {
	case errors.Is(err, bucket.ErrBucketAlreadyExists):
		// The bucket manager stores user.ID as OwnerID regardless of tenantID.
		if existing, infoErr := h.bucketManager.GetBucketInfo(r.Context(), tenantID, bucketName); infoErr == nil && existing.OwnerID == user.ID {
			h.recreateOwnBucket(w, r, tenantID, bucketName, createACL)
			return
		}
		h.writeError(w, "BucketAlreadyExists", "The requested bucket name is not available", bucketName, r)
	case errors.Is(err, bucket.ErrInvalidBucketName):
		h.writeError(w, "InvalidBucketName", "The specified bucket is not valid: "+err.Error(), bucketName, r)
	default:
		h.writeError(w, "InternalError", err.Error(), bucketName, r)
	}
}

// settleNewBucket gives a bucket just created what it was asked with: Object
// Lock, its ownership, its ACL. A bucket that cannot have them is removed, not
// left behind; false when it answered the request.
func (h *Handler) settleNewBucket(w http.ResponseWriter, r *http.Request, tenantID, bucketName, ownership string, createACL *acl.ACL) bool {
	undo := func() { _ = h.bucketManager.DeleteBucket(r.Context(), tenantID, bucketName) }
	// AWS S3: Object Lock asked with x-amz-bucket-object-lock-enabled is on from the start.
	if strings.EqualFold(r.Header.Get("x-amz-bucket-object-lock-enabled"), "true") {
		if err := h.bucketManager.SetObjectLockConfig(r.Context(), tenantID, bucketName, &bucket.ObjectLockConfig{
			ObjectLockEnabled: true,
		}); err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{
				"bucket":   bucketName,
				"tenantID": tenantID,
			}).Error("CreateBucket: failed to enable Object Lock")
			undo()
			h.writeError(w, "InternalError", "Failed to enable Object Lock on bucket", bucketName, r)
			return false
		}
		logrus.WithFields(logrus.Fields{
			"bucket":   bucketName,
			"tenantID": tenantID,
		}).Info("CreateBucket: Object Lock enabled via x-amz-bucket-object-lock-enabled header")
	}
	if err := h.bucketManager.SetOwnershipControls(r.Context(), tenantID, bucketName,
		&bucket.OwnershipControlsConfig{ObjectOwnership: ownership}); err != nil {
		undo()
		h.writeError(w, "InternalError", err.Error(), bucketName, r)
		return false
	}
	if createACL == nil {
		return true
	}
	if !h.requirePublicACLAllowed(w, r, bucketName, bucketName, createACL.IsPublic()) {
		undo()
		return false
	}
	if err := h.bucketManager.SetBucketACL(r.Context(), tenantID, bucketName, createACL); err != nil {
		undo()
		h.writeError(w, "InternalError", err.Error(), bucketName, r)
		return false
	}
	return true
}

// recreateOwnBucket answers the creation of a bucket its requester already
// owns as AWS answers it in us-east-1, the region MaxIOFS answers as: 200 OK,
// the bucket's ACL reset to the one asked for, private if none.
func (h *Handler) recreateOwnBucket(w http.ResponseWriter, r *http.Request, tenantID, bucketName string, asked *acl.ACL) {
	if asked == nil {
		asked = cannedBucketACL(r, acl.CannedACLPrivate)
	}
	if !h.requireACLAllowed(w, r, bucketName, bucketName, asked.OwnerOnly()) ||
		!h.requirePublicACLAllowed(w, r, bucketName, bucketName, asked.IsPublic()) {
		return
	}
	if err := h.bucketManager.SetBucketACL(r.Context(), tenantID, bucketName, asked); err != nil {
		h.writeError(w, "InternalError", err.Error(), bucketName, r)
		return
	}
	w.Header().Set("Location", "/"+bucketName)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) DeleteBucket(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]

	logrus.WithField("bucket", bucketName).Debug("S3 API: DeleteBucket")

	tenantID := h.resolveBucketTenantID(r, bucketName)
	if _, err := h.bucketManager.GetBucketInfo(r.Context(), tenantID, bucketName); err != nil {
		if err == bucket.ErrBucketNotFound {
			if h.authManager != nil && !auth.CheckCapabilityInContext(r.Context(), h.authManager, auth.CapBucketDelete) {
				h.writeError(w, "AccessDenied", "Access Denied", bucketName, r)
				return
			}
			h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), bucketName, r)
		return
	}

	if !h.requireBucketS3Action(w, r, bucketName, auth.ActionDeleteBucket) {
		return
	}

	if err := h.bucketManager.DeleteBucket(r.Context(), tenantID, bucketName); err != nil {
		if err == bucket.ErrBucketNotFound {
			h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
			return
		}
		if err == bucket.ErrBucketNotEmpty {
			h.writeError(w, "BucketNotEmpty", "The bucket you tried to delete is not empty", bucketName, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), bucketName, r)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) HeadBucket(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]

	// Add S3-compatible headers (CRITICAL for Veeam recognition)
	addS3CompatHeaders(w)

	logrus.WithField("bucket", bucketName).Debug("S3 API: HeadBucket")

	tenantID := h.resolveBucketTenantID(r, bucketName)

	user, userExists := auth.GetUserFromContext(r.Context())

	if userExists {
		if !h.userCanPerformS3ActionInTenant(r.Context(), user, tenantID, auth.ActionListBucket, bucketARN(bucketName)) {
			logrus.WithFields(logrus.Fields{
				"bucket":       bucketName,
				"userID":       user.ID,
				"userTenantID": user.TenantID,
				"bucketTenant": tenantID,
			}).Warn("Permission denied for HeadBucket")
			h.writeError(w, "AccessDenied", "Access Denied", bucketName, r)
			return
		}
	} else {
		hasPublicAccess := h.anonymousAllowed(r.Context(), tenantID, auth.ActionListBucket, bucketARN(bucketName), func() bool {
			return h.checkPublicBucketAccess(r.Context(), tenantID, bucketName, acl.PermissionRead)
		})

		if !hasPublicAccess {
			logrus.WithFields(logrus.Fields{
				"bucket": bucketName,
			}).Warn("Public access denied for HeadBucket - bucket not publicly readable")
			h.writeError(w, "AccessDenied", "Access Denied", bucketName, r)
			return
		}
	}

	bkt, err := h.bucketManager.GetBucketInfo(r.Context(), tenantID, bucketName)
	if err != nil {
		h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
		return
	}

	w.Header().Set("x-amz-bucket-region", "us-east-1")

	if bkt.ObjectLock != nil && bkt.ObjectLock.ObjectLockEnabled {
		w.Header().Set("x-amz-bucket-object-lock-enabled", "true")
	}

	w.WriteHeader(http.StatusOK)
}

func (h *Handler) ListObjects(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]

	logrus.WithField("bucket", bucketName).Debug("S3 API: ListObjects")

	user, userExists := auth.GetUserFromContext(r.Context())
	tenantID := h.resolveBucketTenantID(r, bucketName)

	if userExists {
		if !h.userCanPerformS3ActionInTenant(r.Context(), user, tenantID, auth.ActionListBucket, bucketARN(bucketName)) {
			logrus.WithFields(logrus.Fields{
				"bucket": bucketName,
				"userID": user.ID,
			}).Warn("Permission denied for ListObjects")
			h.writeError(w, "AccessDenied", "Access Denied", bucketName, r)
			return
		}
	} else {
		hasPublicAccess := h.anonymousAllowed(r.Context(), tenantID, auth.ActionListBucket, bucketARN(bucketName), func() bool {
			return h.checkPublicBucketAccess(r.Context(), tenantID, bucketName, acl.PermissionRead)
		})

		if !hasPublicAccess {
			logrus.WithFields(logrus.Fields{
				"bucket": bucketName,
			}).Warn("Public access denied for ListObjects - bucket not publicly readable")
			h.writeError(w, "AccessDenied", "Access Denied", bucketName, r)
			return
		}
	}

	prefix := r.URL.Query().Get("prefix")
	delimiter := r.URL.Query().Get("delimiter")
	marker := r.URL.Query().Get("marker")
	maxKeys := 1000

	if maxKeysStr := r.URL.Query().Get("max-keys"); maxKeysStr != "" {
		parsed, err := strconv.Atoi(maxKeysStr)
		if err != nil || parsed < 0 {
			h.writeError(w, "InvalidArgument", "The specified value for max-keys is not valid. It must be between 0 and 1000.", bucketName, r)
			return
		}
		maxKeys = parsed
	}

	if maxKeys > 1000 {
		maxKeys = 1000
	}

	encodingType := r.URL.Query().Get("encoding-type")
	if encodingType != "" && encodingType != "url" {
		h.writeError(w, "InvalidArgument", "Invalid Encoding Method specified in Request", bucketName, r)
		return
	}

	if maxKeys == 0 {
		bucketPath := h.getBucketPath(r, bucketName)
		if _, err := h.objectManager.ListObjects(r.Context(), bucketPath, prefix, delimiter, marker, 1); err != nil {
			if err == object.ErrBucketNotFound {
				h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
				return
			}
			h.writeError(w, "InternalError", err.Error(), bucketName, r)
			return
		}

		encodeStr := func(s string) string {
			if encodingType == "url" {
				return s3URLEncode(s)
			}
			return s
		}
		result := ListBucketResult{
			Name:         bucketName,
			Prefix:       encodeStr(prefix),
			Marker:       encodeStr(marker),
			MaxKeys:      0,
			Delimiter:    encodeStr(delimiter),
			IsTruncated:  false,
			EncodingType: encodingType,
		}
		h.writeXMLResponse(w, http.StatusOK, result)
		return
	}

	bucketPath := h.getBucketPath(r, bucketName)
	listResult, err := h.objectManager.ListObjects(r.Context(), bucketPath, prefix, delimiter, marker, maxKeys)
	if err != nil {
		if err == object.ErrBucketNotFound {
			h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), bucketName, r)
		return
	}

	encodeStr := func(s string) string {
		if encodingType == "url" {
			return s3URLEncode(s)
		}
		return s
	}

	var commonPrefixes []CommonPrefix
	for _, cp := range listResult.CommonPrefixes {
		commonPrefixes = append(commonPrefixes, CommonPrefix{Prefix: encodeStr(cp.Prefix)})
	}

	result := ListBucketResult{
		Name:           bucketName,
		Prefix:         encodeStr(prefix),
		Marker:         encodeStr(marker),
		MaxKeys:        maxKeys,
		Delimiter:      encodeStr(delimiter),
		IsTruncated:    listResult.IsTruncated,
		NextMarker:     encodeStr(listResult.NextMarker),
		EncodingType:   encodingType,
		CommonPrefixes: commonPrefixes,
		Contents:       make([]ObjectInfo, len(listResult.Objects)),
	}

	owner := h.bucketOwner(r.Context(), tenantID, bucketName)
	for i, obj := range listResult.Objects {
		result.Contents[i] = ObjectInfo{
			Key:          encodeStr(obj.Key),
			LastModified: s3Time(obj.LastModified),
			ETag:         QuoteETag(obj.ETag),
			Size:         obj.Size,
			StorageClass: storageClassOrStandard(obj.StorageClass),
			Owner:        &owner,
		}
	}

	h.writeXMLResponse(w, http.StatusOK, result)
}

// ListObjectsV2 handles GET /{bucket}?list-type=2 per the AWS S3 ListObjectsV2 API.
func (h *Handler) ListObjectsV2(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]

	logrus.WithField("bucket", bucketName).Debug("S3 API: ListObjectsV2")

	user, userExists := auth.GetUserFromContext(r.Context())
	tenantID := h.resolveBucketTenantID(r, bucketName)

	if userExists {
		if !h.userCanPerformS3ActionInTenant(r.Context(), user, tenantID, auth.ActionListBucket, bucketARN(bucketName)) {
			logrus.WithFields(logrus.Fields{
				"bucket": bucketName,
				"userID": user.ID,
			}).Warn("Permission denied for ListObjectsV2")
			h.writeError(w, "AccessDenied", "Access Denied", bucketName, r)
			return
		}
	} else {
		if !h.anonymousAllowed(r.Context(), tenantID, auth.ActionListBucket, bucketARN(bucketName), func() bool {
			return h.checkPublicBucketAccess(r.Context(), tenantID, bucketName, acl.PermissionRead)
		}) {
			logrus.WithField("bucket", bucketName).Warn("Public access denied for ListObjectsV2")
			h.writeError(w, "AccessDenied", "Access Denied", bucketName, r)
			return
		}
	}

	q := r.URL.Query()

	continuationToken := q.Get("continuation-token")
	startAfter := q.Get("start-after")
	fetchOwner := strings.EqualFold(q.Get("fetch-owner"), "true")

	// Shared parameters
	prefix := q.Get("prefix")
	delimiter := q.Get("delimiter")
	maxKeys := 1000

	if s := q.Get("max-keys"); s != "" {
		parsed, err := strconv.Atoi(s)
		if err != nil || parsed < 0 {
			h.writeError(w, "InvalidArgument", "The specified value for max-keys is not valid. It must be between 0 and 1000.", bucketName, r)
			return
		}
		maxKeys = parsed
	}
	if maxKeys > 1000 {
		maxKeys = 1000
	}

	// Parse encoding-type — only "url" is valid per the S3 spec.
	encodingTypeV2 := q.Get("encoding-type")
	if encodingTypeV2 != "" && encodingTypeV2 != "url" {
		h.writeError(w, "InvalidArgument", "Invalid Encoding Method specified in Request", bucketName, r)
		return
	}

	// Resolve the internal pagination marker.
	// continuation-token takes precedence over start-after.
	marker := startAfter
	if continuationToken != "" {
		decoded, err := base64.StdEncoding.DecodeString(continuationToken)
		if err != nil {
			h.writeError(w, "InvalidArgument", "The continuation token provided is invalid.", bucketName, r)
			return
		}
		marker = string(decoded)
	}

	if maxKeys == 0 {
		bucketPath := h.getBucketPath(r, bucketName)
		if _, err := h.objectManager.ListObjects(r.Context(), bucketPath, prefix, delimiter, marker, 1); err != nil {
			if err == object.ErrBucketNotFound {
				h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
				return
			}
			h.writeError(w, "InternalError", err.Error(), bucketName, r)
			return
		}

		encodeStrV2 := func(s string) string {
			if encodingTypeV2 == "url" {
				return s3URLEncode(s)
			}
			return s
		}
		result := ListBucketResultV2{
			Name:              bucketName,
			Prefix:            encodeStrV2(prefix),
			Delimiter:         encodeStrV2(delimiter),
			MaxKeys:           0,
			KeyCount:          0,
			IsTruncated:       false,
			ContinuationToken: continuationToken,
			StartAfter:        encodeStrV2(startAfter),
			EncodingType:      encodingTypeV2,
		}
		h.writeXMLResponse(w, http.StatusOK, result)
		return
	}

	bucketPath := h.getBucketPath(r, bucketName)
	listResult, err := h.objectManager.ListObjects(r.Context(), bucketPath, prefix, delimiter, marker, maxKeys)
	if err != nil {
		if err == object.ErrBucketNotFound {
			h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), bucketName, r)
		return
	}

	// Apply URL encoding to string fields when requested.
	encodeStrV2 := func(s string) string {
		if encodingTypeV2 == "url" {
			return s3URLEncode(s)
		}
		return s
	}

	var commonPrefixes []CommonPrefix
	for _, cp := range listResult.CommonPrefixes {
		commonPrefixes = append(commonPrefixes, CommonPrefix{Prefix: encodeStrV2(cp.Prefix)})
	}

	result := ListBucketResultV2{
		Name:              bucketName,
		Prefix:            encodeStrV2(prefix),
		Delimiter:         encodeStrV2(delimiter),
		MaxKeys:           maxKeys,
		KeyCount:          len(listResult.Objects) + len(commonPrefixes),
		IsTruncated:       listResult.IsTruncated,
		ContinuationToken: continuationToken,
		StartAfter:        encodeStrV2(startAfter),
		EncodingType:      encodingTypeV2,
		CommonPrefixes:    commonPrefixes,
		Contents:          make([]ObjectInfo, len(listResult.Objects)),
	}

	// NextContinuationToken is a base64-encoded opaque marker for the next page.
	if listResult.IsTruncated && listResult.NextMarker != "" {
		result.NextContinuationToken = base64.StdEncoding.EncodeToString([]byte(listResult.NextMarker))
	}

	// Owner is only included when explicitly requested via fetch-owner=true
	var owner *Owner
	if fetchOwner {
		bucketOwner := h.bucketOwner(r.Context(), tenantID, bucketName)
		owner = &bucketOwner
	}
	for i, obj := range listResult.Objects {
		info := ObjectInfo{
			Key:          encodeStrV2(obj.Key),
			LastModified: s3Time(obj.LastModified),
			ETag:         QuoteETag(obj.ETag),
			Size:         obj.Size,
			StorageClass: storageClassOrStandard(obj.StorageClass),
			Owner:        owner,
		}
		result.Contents[i] = info
	}

	h.writeXMLResponse(w, http.StatusOK, result)
}

// Object operations
func (h *Handler) GetObject(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := getObjectKey(r)

	// Add S3-compatible headers (CRITICAL for Veeam recognition)
	addS3CompatHeaders(w)

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"object": objectKey,
	}).Debug("S3 API: GetObject")

	// Check if user is authenticated
	user, userExists := auth.GetUserFromContext(r.Context())
	if h.answeredSOSAPIObject(w, r, objectKey, userExists) {
		return
	}

	logrus.WithFields(logrus.Fields{
		"bucket":     bucketName,
		"object":     objectKey,
		"userExists": userExists,
		"userID":     userIDOrNil(user),
		"hasAuth":    r.Header.Get("Authorization") != "",
	}).Debug("GetObject: User authentication status")

	target, ok := h.readableObject(w, r, user, userExists, bucketName, objectKey)
	if !ok {
		return
	}
	customerKey, ok := h.customerKey(w, r, objectKeyHeaders, target.key)
	if !ok {
		return
	}
	versionID := r.URL.Query().Get("versionId")
	obj, reader, err := h.objectManager.GetObject(object.WithReadKey(r.Context(), customerKey), target.path, target.key, versionID)
	if err != nil {
		h.writeGetObjectError(w, r, target.path, target.bucket, target.key, versionID, err)
		return
	}
	defer reader.Close()
	if h.writeCustomerKeyError(w, r, target.key, object.CheckCustomerKey(obj, customerKey)) {
		return
	}
	setCustomerKeyHeaders(w.Header(), customerKey)
	h.serveObject(w, r, obj, reader, target)
}

// answeredSOSAPIObject answers a GET of a Veeam SOSAPI object, which only an
// authenticated user reads. False when objectKey is not one, or the stored
// object answers it.
func (h *Handler) answeredSOSAPIObject(w http.ResponseWriter, r *http.Request, objectKey string, userExists bool) bool {
	if !isVeeamSOSAPIObject(objectKey) {
		return false
	}
	if !userExists {
		h.writeError(w, "AccessDenied", "Authentication required", objectKey, r)
		return true
	}
	return h.handleVeeamSOSAPIObject(w, r, objectKey)
}

// objectRead is the object a GET reads: its bucket and key, those of the
// share when a share allows it, and the bucket's path.
type objectRead struct {
	bucket, key, path string
}

// readableObject is the object the request reads, once it may: a presigned
// URL arrives with its signer as the user, set by HandlePresignedRequest, so
// a signature alone grants nothing. An anonymous request is allowed by an
// active share of the object; without one, the bucket's public access
// decides. False when it answered the request.
func (h *Handler) readableObject(w http.ResponseWriter, r *http.Request, user *auth.User, userExists bool, bucketName, objectKey string) (objectRead, bool) {
	// Extract actual bucket tenant ID for permission checking. Global buckets
	// keep an empty tenant even when the requester is tenant-scoped.
	tenantID := h.resolveBucketTenantID(r, bucketName)
	var shareTenantID string
	allowedByShare := false
	if !userExists {
		bucketName, objectKey, shareTenantID, allowedByShare = h.sharedObject(r, bucketName, objectKey)
	}
	bucketPath := h.resolveBucketPath(r, bucketName, shareTenantID)

	logrus.WithFields(logrus.Fields{
		"bucket":        bucketName,
		"object":        objectKey,
		"bucketPath":    bucketPath,
		"shareTenantID": shareTenantID,
		"tenantID":      tenantID,
	}).Debug("GetObject: Using bucketPath")

	if !h.validateBucketReadPermission(w, r, user, userExists, allowedByShare, tenantID, bucketName, objectKey) {
		return objectRead{}, false
	}
	if len(responseOverrides(r.URL.Query())) > 0 && !userExists {
		h.writeError(w, "InvalidRequest", "Request specific response headers cannot be used for anonymous GET requests.", objectKey, r)
		return objectRead{}, false
	}
	return objectRead{bucket: bucketName, key: objectKey, path: bucketPath}, true
}

// serveObject answers a GET of obj, read from reader: the part or the range
// asked, or all of it, when its conditions hold.
func (h *Handler) serveObject(w http.ResponseWriter, r *http.Request, obj *object.Object, reader io.ReadCloser, target objectRead) {
	if !h.validateConditionalHeaders(w, r, obj.ETag, obj.LastModified) {
		return
	}

	// A part asked for is read as the range it is.
	partsCount := 0
	var partStart, partEnd int64
	if r.URL.Query().Has("partNumber") {
		var refused bool
		if partStart, partEnd, partsCount, refused = h.readPart(w, r, obj, target.key); refused {
			return
		}
	}

	rangeStart, rangeEnd, isRangeRequest, ok := h.readRange(w, r, obj, target.bucket, target.key, partStart, partEnd, partsCount)
	if !ok {
		return
	}
	h.setObjectHeaders(w, r, obj, isRangeRequest)
	if partsCount > 0 {
		w.Header().Set("x-amz-mp-parts-count", strconv.Itoa(partsCount))
		if rangeEnd < rangeStart {
			// An empty part: no range names it.
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
	}

	// A send that fails has nothing left to answer: the response has begun.
	dlLimiter := h.tenantBandwidthLimiter(r.Context(), r, target.bucket)
	if isRangeRequest {
		_ = h.sendRangeResponse(r.Context(), w, reader, rangeStart, rangeEnd, obj.Size, dlLimiter)
		return
	}
	_ = h.sendFullResponse(r.Context(), w, reader, obj.Size, dlLimiter)
}

// userIDOrNil is the ID of user, "nil" when there is none, for a log line.
func userIDOrNil(user *auth.User) string {
	if user == nil {
		return "nil"
	}
	return user.ID
}

// sharedObject is the object an active share of bucketName/objectKey lets a
// request without credentials read: its real bucket and key, and its tenant,
// "" for a global bucket. ok is false when no share allows it.
func (h *Handler) sharedObject(r *http.Request, bucketName, objectKey string) (string, string, string, bool) {
	if h.shareManager == nil {
		return bucketName, objectKey, "", false
	}
	realBucket, realObject, tenantID, err := h.validateShareAccess(r, bucketName, objectKey)
	if err != nil {
		return bucketName, objectKey, "", false
	}
	return realBucket, realObject, tenantID, true
}

// writeGetObjectError answers an object that could not be read: a version
// or key that is not there, a bucket that is not, a customer key, data or
// name refused, or an internal error.
func (h *Handler) writeGetObjectError(w http.ResponseWriter, r *http.Request, bucketPath, bucketName, objectKey, versionID string, err error) {
	switch {
	case errors.Is(err, object.ErrObjectNotFound):
		switch {
		case h.handleVersionedObjectNotFound(w, r, bucketPath, objectKey, versionID):
		case h.bucketMissing(r.Context(), bucketPath):
			h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
		default:
			h.writeError(w, "NoSuchKey", "The specified key does not exist", objectKey, r)
		}
	case h.writeCustomerKeyError(w, r, objectKey, err) || h.writeDataUnavailable(w, r, objectKey, err) || h.writeObjectNameError(w, r, objectKey, err):
	default:
		h.writeError(w, "InternalError", err.Error(), objectKey, r)
	}
}

// readRange is the range of obj a GET sends: the Range header's, the part
// asked for, or all of it. It answers a range it cannot send itself.
func (h *Handler) readRange(w http.ResponseWriter, r *http.Request, obj *object.Object, bucketName, objectKey string,
	partStart, partEnd int64, partsCount int) (start, end int64, isRange, ok bool) {
	rangeHeader := r.Header.Get("Range")
	switch {
	case rangeHeader != "":
		start, end, err := parseRangeHeader(rangeHeader, obj.Size)
		if err != nil {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", obj.Size))
			h.writeError(w, "InvalidRange", err.Error(), objectKey, r)
			return 0, 0, false, false
		}
		logrus.WithFields(logrus.Fields{
			"bucket":     bucketName,
			"object":     objectKey,
			"rangeStart": start,
			"rangeEnd":   end,
			"totalSize":  obj.Size,
		}).Debug("GetObject: Range request detected")
		return start, end, true, true
	case partsCount > 0:
		return partStart, partEnd, true, true
	}
	return 0, obj.Size - 1, false, true
}

func (h *Handler) PutObject(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := getObjectKey(r)

	if copySource := r.Header.Get("x-amz-copy-source"); copySource != "" {
		logrus.WithFields(logrus.Fields{
			"bucket":      bucketName,
			"object":      objectKey,
			"copy-source": copySource,
		}).Debug("S3 API: PutObject detected copy-source header, dispatching to CopyObject")
		h.CopyObject(w, r)
		return
	}

	contentEncoding := r.Header.Get("Content-Encoding")
	decodedContentLength := r.Header.Get("X-Amz-Decoded-Content-Length")

	logrus.WithFields(logrus.Fields{
		"bucket":                 bucketName,
		"object":                 objectKey,
		"content-length":         r.ContentLength,
		"transfer-encoding":      r.Header.Get("Transfer-Encoding"),
		"content-encoding":       contentEncoding,
		"decoded-content-length": decodedContentLength,
		"content-type":           r.Header.Get("Content-Type"),
	}).Debug("S3 API: PutObject - Request headers")

	user, userExists := auth.GetUserFromContext(r.Context())
	tenantID := h.resolveBucketTenantID(r, bucketName)

	if err := h.validateTenantQuota(r, user, userExists, bucketName, objectKey, decodedContentLength); err != nil {
		h.writeError(w, "QuotaExceeded", err.Error(), objectKey, r)
		return
	}

	if !h.validateBucketWritePermission(r, user, userExists, tenantID, bucketName, objectKey) {
		logrus.WithFields(logrus.Fields{
			"bucket":        bucketName,
			"object":        objectKey,
			"userID":        getUserIDOrAnonymous(user),
			"authenticated": userExists,
			"userTenantID": func() string {
				if user != nil {
					return user.TenantID
				}
				return ""
			}(),
			"bucketTenant": tenantID,
		}).Warn("ACL permission denied for PutObject - cross-tenant access")
		h.writeError(w, "AccessDenied", "Access Denied", objectKey, r)
		return
	}
	if h.writeHeadersRefused(w, r, objectKey, r.Header, true) {
		return
	}
	if !h.requireObjectLockHeaderActions(w, r, bucketName, objectKey) {
		return
	}
	if !h.requireACLHeaderAllowed(w, r, bucketName, objectKey) {
		return
	}

	_, err := h.bucketManager.GetBucketInfo(r.Context(), tenantID, bucketName)
	if err != nil {
		logrus.WithFields(logrus.Fields{
			"bucket":   bucketName,
			"tenantID": tenantID,
			"error":    err,
		}).Warn("PutObject failed: bucket does not exist")
		h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
		return
	}

	bucketPath := h.getBucketPath(r, bucketName)

	if r.Header.Get("If-None-Match") == "*" {
		if existing, err := h.objectManager.GetObjectMetadata(r.Context(), bucketPath, objectKey); err == nil && existing != nil {
			h.writeError(w, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold", objectKey, r)
			return
		}
	}

	customerKey, ok := h.writeCustomerKey(w, r, bucketName, objectKey)
	if !ok {
		return
	}

	bodyReader := h.detectAndDecodeAwsChunked(r, bucketName, objectKey, contentEncoding, decodedContentLength)

	bodyReader = bandwidth.ThrottleReader(r.Context(), bodyReader, h.tenantBandwidthLimiter(r.Context(), r, bucketName))

	requestTags, tagErr := parseS3TaggingHeader(r.Header.Get("x-amz-tagging"))
	if tagErr != nil {
		h.writeError(w, "InvalidTag", tagErr.Error(), objectKey, r)
		return
	}

	logrus.WithFields(logrus.Fields{
		"bucket":     bucketName,
		"object":     objectKey,
		"bucketPath": bucketPath,
	}).Info("PutObject: Using bucketPath")

	obj, err := h.objectManager.PutObject(object.WithWriteKey(r.Context(), customerKey), bucketPath, objectKey, bodyReader, r.Header)
	if err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{
			"bucket": bucketName,
			"object": objectKey,
		}).Error("PutObject failed")

		h.writeObjectWriteError(w, r, err, bucketName, objectKey)
		return
	}

	if cannedACL := r.Header.Get("x-amz-acl"); cannedACL != "" {
		h.applyObjectCannedACLHeader(r.Context(), bucketPath, objectKey, cannedACL)
	}

	if requestTags != nil {
		if err := h.objectManager.SetObjectTagging(r.Context(), bucketPath, objectKey, requestTags); err != nil {
			h.writeError(w, "InternalError", err.Error(), objectKey, r)
			return
		}
	}

	h.setPutObjectResponseHeaders(w, obj)
	setCustomerKeyHeaders(w.Header(), customerKey)
	w.WriteHeader(http.StatusOK)

	h.fireNotifications(r.Context(), bucketName, tenantID, objectKey, "s3:ObjectCreated:Put", obj.ETag, obj.Size)

	if h.replicationManager != nil {
		ctx := h.backgroundJobContext(r.Context())
		if !h.runBackground("S3 realtime replication PUT", func() {
			if err := h.replicationManager.QueueRealtimeObject(ctx, tenantID, bucketName, objectKey, "PUT"); err != nil {
				logrus.WithError(err).WithFields(logrus.Fields{
					"bucket": bucketName,
					"object": objectKey,
				}).Debug("Replication queue skipped (no matching rules or error)")
			}
		}) {
			logrus.WithFields(logrus.Fields{
				"bucket": bucketName,
				"object": objectKey,
			}).Debug("Replication queue skipped because server is shutting down")
		}
	}
}

func (h *Handler) DeleteObject(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := getObjectKey(r)

	versionID := r.URL.Query().Get("versionId")

	bypassGovernance := r.Header.Get("x-amz-bypass-governance-retention") == "true"

	logrus.WithFields(logrus.Fields{
		"bucket":           bucketName,
		"object":           objectKey,
		"versionId":        versionID,
		"bypassGovernance": bypassGovernance,
	}).Debug("S3 API: DeleteObject")

	user, userExists := auth.GetUserFromContext(r.Context())
	tenantID := h.resolveBucketTenantID(r, bucketName)
	bucketPath := h.getBucketPath(r, bucketName)

	hasPermission := h.checkDeleteObjectPermission(r.Context(), user, userExists, tenantID, bucketName, bucketPath, objectKey, versionID)
	if !hasPermission {
		logrus.WithFields(logrus.Fields{
			"bucket":        bucketName,
			"object":        objectKey,
			"userID":        getUserIDOrAnonymous(user),
			"authenticated": userExists,
		}).Warn("ACL permission denied for DeleteObject")
		h.writeError(w, "AccessDenied", "Access Denied", objectKey, r)
		return
	}

	if bypassGovernance {
		if err := h.validateBypassGovernance(r.Context(), user, userExists, tenantID, bucketName, objectKey); err != nil {
			h.writeError(w, "AccessDenied", err.Error(), objectKey, r)
			return
		}
	}

	deletedVersionWasDeleteMarker := false
	if versionID != "" {
		if version, found := h.findExactObjectVersion(r.Context(), bucketPath, objectKey, versionID); found {
			deletedVersionWasDeleteMarker = isS3DeleteMarkerVersion(version)
		}
	}

	deleteMarkerVersionID, err := h.objectManager.DeleteObject(r.Context(), bucketPath, objectKey, bypassGovernance, versionID)
	if h.handleDeleteObjectErrors(w, r, err, bucketName, objectKey, versionID) {
		return
	}

	h.setDeleteResponseHeaders(w, deleteMarkerVersionID, versionID, deletedVersionWasDeleteMarker)
	w.WriteHeader(http.StatusNoContent)

	eventName := "s3:ObjectRemoved:Delete"
	if deleteMarkerVersionID != "" && versionID == "" {
		eventName = "s3:ObjectRemoved:DeleteMarkerCreated"
	}
	h.fireNotifications(r.Context(), bucketName, tenantID, objectKey, eventName, "", 0)

	if h.replicationManager != nil {
		ctx := h.backgroundJobContext(r.Context())
		if !h.runBackground("S3 realtime replication DELETE", func() {
			if err := h.replicationManager.QueueRealtimeObject(ctx, tenantID, bucketName, objectKey, "DELETE"); err != nil {
				logrus.WithError(err).WithFields(logrus.Fields{
					"bucket": bucketName,
					"object": objectKey,
				}).Debug("Replication delete queue skipped (no matching rules or error)")
			}
		}) {
			logrus.WithFields(logrus.Fields{
				"bucket": bucketName,
				"object": objectKey,
			}).Debug("Replication delete queue skipped because server is shutting down")
		}
	}
}

func (h *Handler) HeadObject(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := getObjectKey(r)

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"object": objectKey,
	}).Debug("S3 API: HeadObject")

	user, userExists := auth.GetUserFromContext(r.Context())
	tenantID := h.resolveBucketTenantID(r, bucketName)
	bucketPath := h.getBucketPath(r, bucketName)

	if isVeeamSOSAPIObject(objectKey) {
		if !userExists {
			h.writeError(w, "AccessDenied", "Authentication required", objectKey, r)
			return
		}
		if !h.userCanPerformS3ActionInTenant(r.Context(), user, tenantID, auth.ActionGetObject, objectARN(bucketName, objectKey)) {
			h.writeError(w, "AccessDenied", "Access denied", objectKey, r)
			return
		}

		logrus.WithFields(logrus.Fields{
			"bucket": bucketName,
			"object": objectKey,
		}).Debug("HeadObject for VEEAM SOSAPI virtual object")

		data, contentType, err := h.getSOSAPIVirtualObject(r.Context(), bucketName, tenantID, objectKey)
		if err != nil {
			h.writeError(w, "InternalError", err.Error(), objectKey, r)
			return
		}

		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("ETag", `"sosapi-virtual-object"`)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)
		return
	}

	// Verify BUCKET permissions only (object may not exist)
	if !h.validateHeadBucketReadPermission(w, r, user, userExists, tenantID, bucketName, objectKey) {
		return
	}

	customerKey, ok := h.customerKey(w, r, objectKeyHeaders, objectKey)
	if !ok {
		return
	}
	// Try to get object metadata - may return NoSuchKey if doesn't exist
	// If versionId is specified, use GetObject which supports version lookup
	versionID := r.URL.Query().Get("versionId")
	var obj *object.Object
	var err error
	obj, err = h.objectManager.GetObjectMetadata(r.Context(), bucketPath, objectKey, versionID)
	if err != nil {
		if err == object.ErrObjectNotFound {
			if h.handleVersionedObjectNotFound(w, r, bucketPath, objectKey, versionID) {
				return
			}
			// Object doesn't exist - return 404 (VEEAM uses this to detect missing files)
			h.writeError(w, "NoSuchKey", "The specified key does not exist", objectKey, r)
			return
		}
		if h.writeObjectNameError(w, r, objectKey, err) {
			return
		}
		h.writeError(w, "InternalError", err.Error(), objectKey, r)
		return
	}
	if h.writeCustomerKeyError(w, r, objectKey, object.CheckCustomerKey(obj, customerKey)) {
		return
	}
	setCustomerKeyHeaders(w.Header(), customerKey)

	// Handle conditional requests (If-Match, If-None-Match, If-Modified-Since, If-Unmodified-Since)
	if !h.validateConditionalHeaders(w, r, obj.ETag, obj.LastModified) {
		return
	}

	partsCount := 0
	var partStart, partEnd int64
	if r.URL.Query().Has("partNumber") {
		var refused bool
		if partStart, partEnd, partsCount, refused = h.readPart(w, r, obj, objectKey); refused {
			return
		}
	}

	h.setObjectHeaders(w, r, obj, partsCount > 0)
	w.Header().Set("Content-Length", strconv.FormatInt(obj.Size, 10))
	if partsCount > 0 {
		w.Header().Set("x-amz-mp-parts-count", strconv.Itoa(partsCount))
		w.Header().Set("Content-Length", strconv.FormatInt(partEnd-partStart+1, 10))
		if partEnd >= partStart {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", partStart, partEnd, obj.Size))
			w.WriteHeader(http.StatusPartialContent)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// Placeholder implementations for other S3 operations
func (h *Handler) GetBucketLocation(w http.ResponseWriter, r *http.Request) {
	// Add S3-compatible headers (CRITICAL for Veeam recognition)
	addS3CompatHeaders(w)

	// Detect Veeam and log
	vars := mux.Vars(r)
	bucketName := vars["bucket"]

	if !h.requireBucketS3Action(w, r, bucketName, auth.ActionGetBucketLocation) || !h.requireBucketExists(w, r, bucketName) {
		return
	}
	// x-amz-bucket-region: Veeam reads this header from both HeadBucket and
	// GetBucketLocation to determine the bucket region and decide multi-bucket mode.
	w.Header().Set("x-amz-bucket-region", "us-east-1")

	// AWS S3 spec: buckets in the default region return an empty LocationConstraint.
	h.writeXMLResponse(w, http.StatusOK, LocationConstraintResponse{Location: ""})
}

func (h *Handler) GetBucketVersioning(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]

	if !h.requireBucketS3Action(w, r, bucketName, auth.ActionGetBucketVersioning) {
		return
	}
	tenantID := h.resolveBucketTenantID(r, bucketName)

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"tenant": tenantID,
	}).Debug("S3 API: GetBucketVersioning")

	// Get bucket info
	bkt, err := h.bucketManager.GetBucketInfo(r.Context(), tenantID, bucketName)
	if err != nil {
		if err == bucket.ErrBucketNotFound {
			h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), bucketName, r)
		return
	}

	versioningStatus := ""
	if bkt.Versioning != nil {
		versioningStatus = bkt.Versioning.Status
	}
	if (versioningStatus == "" || versioningStatus == "Suspended") && bkt.ObjectLock != nil && bkt.ObjectLock.ObjectLockEnabled {
		versioningStatus = "Enabled"
	}

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"status": versioningStatus,
	}).Debug("GetBucketVersioning - returning status")

	var statusXML string
	if versioningStatus == "" {
		statusXML = `<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></VersioningConfiguration>`
	} else {
		statusXML = fmt.Sprintf(`<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>%s</Status></VersioningConfiguration>`, versioningStatus)
	}

	h.writeXMLResponse(w, http.StatusOK, statusXML)
}

func (h *Handler) PutBucketVersioning(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]

	if !h.requireBucketS3Action(w, r, bucketName, auth.ActionPutBucketVersioning) {
		return
	}
	tenantID := h.resolveBucketTenantID(r, bucketName)

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"tenant": tenantID,
	}).Debug("S3 API: PutBucketVersioning")

	// Parse versioning configuration from request body
	type VersioningConfiguration struct {
		XMLName xml.Name `xml:"VersioningConfiguration"`
		Status  string   `xml:"Status"`
	}

	var versioningConfig VersioningConfiguration
	if err := decodeS3ControlXML(w, r, &versioningConfig); err != nil {
		h.writeError(w, "MalformedXML", "The XML you provided was not well-formed", bucketName, r)
		return
	}

	// Validate status
	if versioningConfig.Status != "Enabled" && versioningConfig.Status != "Suspended" {
		h.writeError(w, "IllegalVersioningConfigurationException", "Invalid versioning status", bucketName, r)
		return
	}

	// Object Lock buckets require versioning to be permanently Enabled.
	// AWS S3 does not allow suspending versioning on an Object Lock bucket.
	if versioningConfig.Status == "Suspended" {
		bkt, err := h.bucketManager.GetBucketInfo(r.Context(), tenantID, bucketName)
		if err == nil && bkt.ObjectLock != nil && bkt.ObjectLock.ObjectLockEnabled {
			h.writeError(w, "InvalidBucketState",
				"Object Lock is enabled on this bucket. Versioning cannot be suspended on a bucket with Object Lock enabled.", bucketName, r)
			return
		}
	}

	// Set versioning configuration
	config := &bucket.VersioningConfig{
		Status: versioningConfig.Status,
	}

	if err := h.bucketManager.SetVersioning(r.Context(), tenantID, bucketName, config); err != nil {
		if err == bucket.ErrBucketNotFound {
			h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), bucketName, r)
		return
	}

	w.WriteHeader(http.StatusOK)
}

// Additional placeholder methods for object lock, policies, etc.
func (h *Handler) GetObjectLockConfiguration(w http.ResponseWriter, r *http.Request) {
	defer h.answerPanic(w, r, "GetObjectLockConfiguration")

	vars := mux.Vars(r)
	bucketName := vars["bucket"]

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
	}).Debug("S3 API: GetObjectLockConfiguration - START")

	if !h.requireBucketS3Action(w, r, bucketName, auth.ActionGetBucketObjectLockConfiguration) {
		return
	}

	// The tenant that owns the bucket, not the caller's: reading the caller's
	// back made every tenant comparison compare a value with itself.
	tenantID := h.resolveBucketTenantID(r, bucketName)

	logrus.Debug("GetObjectLockConfiguration - About to call GetBucketInfo")

	bkt, err := h.bucketManager.GetBucketInfo(r.Context(), tenantID, bucketName)

	logrus.WithFields(logrus.Fields{
		"bucket":   bucketName,
		"tenantID": tenantID,
		"err":      err,
		"bkt_nil":  bkt == nil,
	}).Debug("GetObjectLockConfiguration - Called GetBucketInfo")

	if err != nil {
		if err == bucket.ErrBucketNotFound {
			logrus.Debug("GetObjectLockConfiguration - Bucket not found")
			h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
			return
		}
		logrus.WithFields(logrus.Fields{
			"bucket":   bucketName,
			"tenantID": tenantID,
			"error":    err.Error(),
		}).Error("Failed to get bucket info for ObjectLock configuration")
		h.writeError(w, "InternalError", err.Error(), bucketName, r)
		return
	}

	logrus.WithFields(logrus.Fields{
		"bucket":         bucketName,
		"objectlock_nil": bkt.ObjectLock == nil,
		"objectlock_enabled": func() bool {
			if bkt.ObjectLock != nil {
				return bkt.ObjectLock.ObjectLockEnabled
			} else {
				return false
			}
		}(),
	}).Debug("GetObjectLockConfiguration - Checking ObjectLock status")

	if bkt.ObjectLock == nil || !bkt.ObjectLock.ObjectLockEnabled {
		h.writeError(w, "ObjectLockConfigurationNotFoundError",
			"Object Lock configuration does not exist for this bucket", bucketName, r)
		return
	}

	config := ObjectLockConfiguration{
		ObjectLockEnabled: "Enabled",
	}

	if bkt.ObjectLock.Rule != nil && bkt.ObjectLock.Rule.DefaultRetention != nil {
		config.Rule = &ObjectLockRule{
			DefaultRetention: &DefaultRetention{
				Mode: bkt.ObjectLock.Rule.DefaultRetention.Mode,
			},
		}

		if bkt.ObjectLock.Rule.DefaultRetention.Days != nil {
			config.Rule.DefaultRetention.Days = *bkt.ObjectLock.Rule.DefaultRetention.Days
		}
		if bkt.ObjectLock.Rule.DefaultRetention.Years != nil {
			config.Rule.DefaultRetention.Years = *bkt.ObjectLock.Rule.DefaultRetention.Years
		}
	}

	logrus.WithFields(logrus.Fields{
		"bucket":  bucketName,
		"enabled": config.ObjectLockEnabled,
		"hasRule": config.Rule != nil,
	}).Debug("Returning Object Lock configuration")

	h.writeXMLResponse(w, http.StatusOK, config)
}

func (h *Handler) PutObjectLockConfiguration(w http.ResponseWriter, r *http.Request) {
	defer h.answerPanic(w, r, "PutObjectLockConfiguration")

	bucketName := mux.Vars(r)["bucket"]
	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
	}).Debug("S3 API: PutObjectLockConfiguration - START")

	if !h.requireBucketS3Action(w, r, bucketName, auth.ActionPutBucketObjectLockConfiguration) {
		return
	}

	// The tenant that owns the bucket, not the caller's.
	tenantID := h.resolveBucketTenantID(r, bucketName)
	logrus.WithFields(logrus.Fields{
		"tenantID": tenantID,
		"bucket":   bucketName,
	}).Debug("PutObjectLockConfiguration - Got tenantID")

	bucketInfo, ok := h.objectLockBucket(w, r, tenantID, bucketName)
	if !ok {
		return
	}
	newConfig, ok := h.parseObjectLockConfigXML(w, r, bucketName)
	if !ok {
		return
	}
	// Refused before anything changes: Object Lock is not turned on for a
	// configuration that is not taken.
	if refusal := objectLockRuleRefusal(newConfig); refusal != "" {
		h.writeError(w, "MalformedXML", refusal, bucketName, r)
		return
	}
	if bucketInfo, ok = h.withObjectLockOn(w, r, tenantID, bucketName, bucketInfo, newConfig); !ok {
		return
	}
	applyObjectLockRule(bucketName, bucketInfo, newConfig)

	if err := h.bucketManager.UpdateBucket(r.Context(), tenantID, bucketName, bucketInfo); err != nil {
		logrus.WithError(err).Error("PutObjectLockConfiguration - Failed to update bucket")
		h.writeError(w, "InternalError", "Failed to update Object Lock configuration", bucketName, r)
		return
	}

	logrus.WithField("bucket", bucketName).Info("PutObjectLockConfiguration - Configuration saved successfully")

	w.WriteHeader(http.StatusOK)
}

// isBucketNotFound reports whether err says a bucket is not there, as any of
// the layers says it.
func isBucketNotFound(err error) bool {
	return errors.Is(err, bucket.ErrBucketNotFound) || errors.Is(err, metadata.ErrBucketNotFound) ||
		errors.Is(err, object.ErrBucketNotFound)
}

// answerPanic answers a request whose handler panicked with an internal
// error, and logs the panic.
func (h *Handler) answerPanic(w http.ResponseWriter, r *http.Request, operation string) {
	if rec := recover(); rec != nil {
		logrus.WithFields(logrus.Fields{
			"panic": rec,
		}).Error("PANIC in " + operation)
		h.writeError(w, "InternalError", "Internal server error", "", r)
	}
}

// objectLockBucket is the bucket whose Object Lock configuration is set; it
// answers a bucket that is not there, or cannot be read, itself.
func (h *Handler) objectLockBucket(w http.ResponseWriter, r *http.Request, tenantID, bucketName string) (*bucket.Bucket, bool) {
	bucketInfo, err := h.bucketManager.GetBucketInfo(r.Context(), tenantID, bucketName)
	switch {
	case err == nil:
		return bucketInfo, true
	case isBucketNotFound(err):
		logrus.Debug("PutObjectLockConfiguration - Bucket not found")
		h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
	default:
		logrus.WithError(err).Error("PutObjectLockConfiguration - Failed to get bucket info")
		h.writeError(w, "InternalError", "Failed to retrieve bucket info", bucketName, r)
	}
	return nil, false
}

// objectLockRuleRefusal is why a configuration's rule is refused, "" when it
// has none or its default retention is valid.
func objectLockRuleRefusal(cfg *ObjectLockConfiguration) string {
	if cfg.Rule == nil {
		return ""
	}
	retention := cfg.Rule.DefaultRetention
	switch {
	case retention == nil:
		return "Object Lock Rule element must include DefaultRetention"
	case bucket.ValidateDefaultRetention(retention.Mode, retention.Days, retention.Years) != nil:
		return "The XML you provided was not well-formed or did not validate against our published schema"
	}
	return ""
}

// withObjectLockOn is the bucket with Object Lock on. It is turned on for a
// bucket that exists as AWS allows: the configuration must enable it and the
// bucket's versioning be Enabled; it is never turned off again. It answers a
// refusal itself.
func (h *Handler) withObjectLockOn(w http.ResponseWriter, r *http.Request, tenantID, bucketName string,
	bucketInfo *bucket.Bucket, cfg *ObjectLockConfiguration) (*bucket.Bucket, bool) {
	if bucketInfo.ObjectLock != nil && bucketInfo.ObjectLock.ObjectLockEnabled {
		return bucketInfo, true
	}
	if cfg.ObjectLockEnabled != "Enabled" {
		h.writeError(w, "MalformedXML",
			"The XML you provided was not well-formed or did not validate against our published schema", bucketName, r)
		return nil, false
	}
	if bucketInfo.Versioning == nil || bucketInfo.Versioning.Status != "Enabled" {
		h.writeError(w, "InvalidBucketState",
			"Versioning must be 'Enabled' on the bucket to apply a Object Lock configuration", bucketName, r)
		return nil, false
	}
	if err := h.bucketManager.SetObjectLockConfig(r.Context(), tenantID, bucketName, &bucket.ObjectLockConfig{ObjectLockEnabled: true}); err != nil {
		h.writeError(w, "InternalError", "Failed to enable Object Lock", bucketName, r)
		return nil, false
	}
	logrus.WithField("bucket", bucketName).Info("PutObjectLockConfiguration - Object Lock enabled on an existing bucket")
	updated, err := h.bucketManager.GetBucketInfo(r.Context(), tenantID, bucketName)
	if err != nil {
		h.writeError(w, "InternalError", "Failed to retrieve bucket info", bucketName, r)
		return nil, false
	}
	return updated, true
}

// applyObjectLockRule gives the bucket the configuration's default retention,
// or clears it when the configuration has no rule.
func applyObjectLockRule(bucketName string, bucketInfo *bucket.Bucket, cfg *ObjectLockConfiguration) {
	if cfg.Rule == nil {
		bucketInfo.ObjectLock.Rule = nil
		logrus.WithField("bucket", bucketName).Info("PutObjectLockConfiguration - Cleared default retention rule")
		return
	}
	updateBucketRetentionConfig(bucketInfo, cfg)
	logrus.WithFields(logrus.Fields{
		"bucket":  bucketName,
		"newDays": calculateRetentionDays(cfg.Rule.DefaultRetention.Years, cfg.Rule.DefaultRetention.Days),
		"mode":    cfg.Rule.DefaultRetention.Mode,
	}).Info("PutObjectLockConfiguration - Updated default retention rule")
}

// Utility methods
func (h *Handler) writeXMLResponse(w http.ResponseWriter, statusCode int, data interface{}) {
	var buf bytes.Buffer

	if str, ok := data.(string); ok {
		// Prepend XML declaration only if the string doesn't already carry one.
		if !strings.HasPrefix(strings.TrimSpace(str), "<?xml") {
			buf.WriteString(xml.Header)
		}
		buf.WriteString(str)
	} else {
		// Write XML declaration before the encoded struct (AWS S3 always includes it).
		buf.WriteString(xml.Header)
		if err := xml.NewEncoder(&buf).Encode(data); err != nil {
			logrus.WithError(err).Error("Failed to encode XML response")
		}
	}

	body := buf.Bytes()
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Date", time.Now().UTC().Format(http.TimeFormat))
	w.WriteHeader(statusCode)
	w.Write(body)
}

// getTenantIDFromRequest extracts the tenant ID from the authenticated user in the request context
// Returns empty string for global admin users (who have no tenant) or if user not found
func (h *Handler) getTenantIDFromRequest(r *http.Request) string {
	user, exists := auth.GetUserFromContext(r.Context())
	if !exists {
		return ""
	}

	// Global admins have no tenant ID and can see all buckets
	// Tenant-scoped users/admins have a tenant ID
	return user.TenantID
}

// resolveBucketTenantID returns the tenant that actually owns the bucket.
// Authenticated tenant users may access global buckets through ACLs; in that
// case the bucket path must remain unprefixed instead of using user.TenantID.
func (h *Handler) resolveBucketTenantID(r *http.Request, bucketName string) string {
	if h.metadataStore != nil {
		bucketMeta, err := h.metadataStore.GetBucketByName(r.Context(), bucketName)
		if err == nil && bucketMeta != nil {
			return bucketMeta.TenantID
		}
	}

	return h.getTenantIDFromRequest(r)
}

// BucketTenantID is the tenant a bucket is in, found by its name, which is
// unique in the installation; for a request made before authentication too.
func (h *Handler) BucketTenantID(r *http.Request, bucketName string) string {
	return h.resolveBucketTenantID(r, bucketName)
}

// getBucketPath constructs the full bucket path with tenant prefix for object manager
// Format: "tenantID/bucketName" for tenant buckets, or "bucketName" for global buckets
// This is transparent to S3 clients - they only see "bucketName"
func (h *Handler) getBucketPath(r *http.Request, bucketName string) string {
	tenantID := h.resolveBucketTenantID(r, bucketName)

	if tenantID == "" {
		return bucketName // Global bucket
	}
	return tenantID + "/" + bucketName // Tenant-scoped bucket path
}

// s3ErrorStatus is the HTTP status of each S3 error code, as AWS answers it;
// another code is a 500.
var s3ErrorStatus = statusesOf(map[int][]string{
	http.StatusBadRequest: {
		"XAmzContentSHA256Mismatch",
		"InvalidArgument", "InvalidBucketName", "InvalidRequest", "MalformedXML", "MalformedPolicy",
		"MalformedPOSTRequest", "InvalidPolicyDocument", "InvalidTag", "InvalidPart", "InvalidPartOrder",
		"IllegalVersioningConfigurationException", "BadDigest", "EntityTooSmall", "EntityTooLarge",
		"InvalidDigest", "InvalidStorageClass", "KeyTooLongError", "MetadataTooLarge",
		"InvalidEncryptionAlgorithmError", "InvalidTargetBucketForLogging", "InvalidCompressionFormat",
		"OverMaxRecordSize", "AuthorizationQueryParametersError", "InvalidURI", "AccessControlListNotSupported",
		"InvalidBucketAclWithObjectOwnership",
	},
	http.StatusUnauthorized: {
		"Unauthorized",
	},
	http.StatusForbidden: {
		"AccessDenied", "AccountProblem", "AllAccessDisabled", "QuotaExceeded", "InvalidAccessKeyId",
		"SignatureDoesNotMatch", "RequestExpired",
	},
	http.StatusNotFound: {
		"NoSuchBucket", "NoSuchKey", "NoSuchUpload", "ObjectLockConfigurationNotFoundError", "NoSuchBucketPolicy",
		"NoSuchObjectLockConfiguration", "NoSuchLifecycleConfiguration", "NoSuchCORSConfiguration",
		"NoSuchWebsiteConfiguration", "ServerSideEncryptionConfigurationNotFoundError",
		"NoSuchPublicAccessBlockConfiguration", "NoSuchConfiguration", "ReplicationConfigurationNotFoundError",
		"NoSuchVersion", "OwnershipControlsNotFoundError",
	},
	http.StatusMethodNotAllowed: {
		"MethodNotAllowed",
	},
	http.StatusConflict: {
		"BucketAlreadyExists", "BucketAlreadyOwnedByYou", "BucketNotEmpty", "OperationAborted",
		"InvalidBucketState", "RestoreAlreadyInProgress",
	},
	http.StatusPreconditionFailed: {
		"PreconditionFailed",
	},
	http.StatusRequestedRangeNotSatisfiable: {
		"InvalidRange", "InvalidPartNumber",
	},
	http.StatusNotImplemented: {
		"NotImplemented",
	},
	http.StatusServiceUnavailable: {
		"ServiceUnavailable", "SlowDown",
	},
	http.StatusInsufficientStorage: {
		"InsufficientStorage",
	},
})

func statusesOf(groups map[int][]string) map[string]int {
	statuses := map[string]int{}
	for status, codes := range groups {
		for _, code := range codes {
			statuses[code] = status
		}
	}
	return statuses
}

// errorKeyCodes are the errors about a key, errorBucketCodes those about a
// bucket: AWS names it in Key or in BucketName.
var (
	errorKeyCodes    = codeSet("NoSuchKey", "NoSuchVersion", "NoSuchObjectLockConfiguration")
	errorBucketCodes = codeSet("NoSuchBucket", "BucketAlreadyExists", "BucketNotEmpty", "NoSuchLifecycleConfiguration", "NoSuchCORSConfiguration", "NoSuchBucketPolicy", "NoSuchWebsiteConfiguration", "ServerSideEncryptionConfigurationNotFoundError", "NoSuchPublicAccessBlockConfiguration", "ReplicationConfigurationNotFoundError")
)

func codeSet(codes ...string) map[string]bool {
	set := make(map[string]bool, len(codes))
	for _, code := range codes {
		set[code] = true
	}
	return set
}

// internalErrorMessage is what an internal error tells a client: nothing of
// the server, whose detail stays in its log.
const internalErrorMessage = "We encountered an internal error. Please try again."

func (h *Handler) writeError(w http.ResponseWriter, code, message, resource string, r *http.Request) {
	w.Header().Set("Content-Type", "application/xml")
	statusCode, known := s3ErrorStatus[code]
	if !known {
		statusCode = http.StatusInternalServerError
	}
	if code == "InternalError" {
		// Log the real error internally but never expose server internals to clients.
		logrus.WithFields(logrus.Fields{
			"resource": resource,
			"detail":   message,
		}).Error("InternalError: suppressing detail from S3 response")
		message = internalErrorMessage
	}
	if r != nil {
		auth.NoteError(r.Context(), code, message)
	}

	// Generate IDs for both headers and XML body BEFORE WriteHeader
	requestID := generateRequestID()
	hostID := generateAmzId2()
	w.Header().Set("X-Amz-Request-Id", requestID)
	w.Header().Set("X-Amz-Id-2", hostID)
	w.Header().Set("Date", time.Now().UTC().Format(http.TimeFormat))
	w.WriteHeader(statusCode)
	if r != nil && r.Method == http.MethodHead {
		return
	}
	w.Write([]byte(xml.Header))
	errorResponse := errorResponseOf(code, message, resource, r)
	errorResponse.RequestId, errorResponse.HostId = requestID, hostID
	if logrus.IsLevelEnabled(logrus.DebugLevel) {
		xmlBytes, _ := xml.Marshal(errorResponse)
		logrus.WithFields(logrus.Fields{
			"code":       code,
			"statusCode": statusCode,
			"resource":   resource,
			"xml":        string(xmlBytes),
		}).Debug("writeError: Sending error response")
	}
	xml.NewEncoder(w).Encode(errorResponse)
}

// errorResponseOf is the body of an S3 error, naming what it is about as AWS
// does: the key, the bucket, the access key of an auth error, or the
// resource.
func errorResponseOf(code, message, resource string, r *http.Request) Error {
	resp := Error{Code: code, Message: message}
	switch {
	case errorKeyCodes[code]:
		resp.Key = resource
	case errorBucketCodes[code]:
		resp.BucketName = resource
	case code == "InvalidAccessKeyId" || code == "SignatureDoesNotMatch":
		// SDK clients correlate the failed key with it.
		resp.AWSAccessKeyId = accessKeyOfRequest(r)
	case code == "RequestExpired":
		expiredRequestDetails(&resp, r)
	default:
		resp.Resource = resource
	}
	return resp
}

// accessKeyOfRequest is the access key a request was signed with: a V2 or V4
// presigned URL's, or a V2 Authorization header's.
func accessKeyOfRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	q := r.URL.Query()
	if ak := q.Get("AWSAccessKeyId"); ak != "" {
		return ak
	}
	if cred := q.Get("X-Amz-Credential"); cred != "" {
		if idx := strings.Index(cred, "/"); idx > 0 {
			return cred[:idx]
		}
		return ""
	}
	if authz := r.Header.Get("Authorization"); strings.HasPrefix(authz, "AWS ") {
		if parts := strings.SplitN(authz[4:], ":", 2); len(parts) == 2 {
			return parts[0]
		}
	}
	return ""
}

// expiredRequestDetails make an expired presigned URL AccessDenied with when
// it expired, as AWS answers it, so a client can tell a clock skew.
func expiredRequestDetails(resp *Error, r *http.Request) {
	resp.Code, resp.Message = "AccessDenied", "Request has expired"
	resp.ServerTime = time.Now().UTC().Format(time.RFC3339)
	if r == nil {
		return
	}
	q := r.URL.Query()
	resp.XAmzExpires = q.Get("X-Amz-Expires")
	// V2 presigned: Expires is a Unix timestamp
	if exp := q.Get("Expires"); exp != "" {
		if ts, err := strconv.ParseInt(exp, 10, 64); err == nil {
			resp.ExpiresDate = time.Unix(ts, 0).UTC().Format(time.RFC3339)
		}
	}
	// V4 presigned: expiration = X-Amz-Date + X-Amz-Expires seconds
	amzDate, expSecs := q.Get("X-Amz-Date"), q.Get("X-Amz-Expires")
	if amzDate == "" || expSecs == "" {
		return
	}
	t, dateErr := time.Parse("20060102T150405Z", amzDate)
	secs, secsErr := strconv.ParseInt(expSecs, 10, 64)
	if dateErr == nil && secsErr == nil {
		resp.ExpiresDate = t.Add(time.Duration(secs) * time.Second).UTC().Format(time.RFC3339)
	}
}

// parseRangeHeader parses HTTP Range header (e.g., "bytes=0-1023" or "bytes=1024-")
// Returns start offset, end offset (inclusive), and error
func parseRangeHeader(rangeHeader string, objectSize int64) (int64, int64, error) {
	// Remove "bytes=" prefix
	if !strings.HasPrefix(rangeHeader, "bytes=") {
		return 0, 0, fmt.Errorf("invalid range header format")
	}
	rangeSpec := strings.TrimPrefix(rangeHeader, "bytes=")

	// Split on comma — multi-range: serve the first valid range only (widely accepted behaviour)
	ranges := strings.Split(rangeSpec, ",")

	// Parse start-end
	parts := strings.Split(strings.TrimSpace(ranges[0]), "-")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid range format")
	}

	var start, end int64
	var err error

	// Handle "start-end" format
	if parts[0] != "" && parts[1] != "" {
		start, err = strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("invalid range start: %w", err)
		}
		end, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("invalid range end: %w", err)
		}
	} else if parts[0] != "" && parts[1] == "" {
		// Handle "start-" format (from start to end of file)
		start, err = strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("invalid range start: %w", err)
		}
		end = objectSize - 1
	} else if parts[0] == "" && parts[1] != "" {
		// Handle "-suffix" format (last N bytes)
		suffix, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("invalid range suffix: %w", err)
		}
		start = objectSize - suffix
		if start < 0 {
			start = 0
		}
		end = objectSize - 1
	} else {
		return 0, 0, fmt.Errorf("invalid range format")
	}

	// Validate range
	if start < 0 || start >= objectSize {
		return 0, 0, fmt.Errorf("range start out of bounds")
	}
	if end >= objectSize {
		end = objectSize - 1
	}
	if start > end {
		return 0, 0, fmt.Errorf("range start greater than end")
	}

	return start, end, nil
}

// ACL Permission Checking Helpers

// getUserIDOrAnonymous returns user ID or "anonymous" if user is nil
func getUserIDOrAnonymous(user *auth.User) string {
	if user == nil {
		return "anonymous"
	}
	return user.ID
}

// checkBucketACLPermission checks if a user has permission on a bucket via ACL
// Returns true if access is allowed, false otherwise
func (h *Handler) checkBucketACLPermission(ctx context.Context, tenantID, bucketName, userID string, permission acl.Permission) bool {
	if h.bucketManager == nil {
		return false
	}

	// Get bucket ACL
	bucketACL, err := h.bucketManager.GetBucketACL(ctx, tenantID, bucketName)
	if err != nil {
		// If there's no ACL configured, allow access by default (no restrictions)
		logrus.WithError(err).Debug("No bucket ACL configured, allowing access by default")
		return true
	}

	// Type assert to *acl.ACL
	aclData, ok := bucketACL.(*acl.ACL)
	if !ok || aclData == nil {
		// If ACL is invalid or nil, allow access by default
		logrus.Debug("Invalid or nil bucket ACL, allowing access by default")
		return true
	}

	// Get ACL manager from bucket manager
	aclManager := h.getACLManager()
	if aclManager == nil {
		logrus.Warn("ACL manager not available")
		return false
	}

	// Check if user has permission
	hasPermission := aclManager.CheckPermission(ctx, aclData, userID, permission)

	// If user doesn't have explicit permission, check if AllUsers has permission
	// (authenticated users should inherit public permissions)
	if !hasPermission {
		hasPermission = aclManager.CheckPublicAccess(aclData, permission)
	}

	return hasPermission
}

// checkObjectACLPermission checks if a user has permission on an object via ACL
// Returns true if access is allowed, false otherwise
func (h *Handler) checkObjectACLPermission(ctx context.Context, bucketPath, objectKey, userID string, permission acl.Permission) bool {
	if h.objectManager == nil {
		return false
	}

	// Get object ACL (bucketPath already contains tenant prefix if needed)
	objectACL, err := h.objectManager.GetObjectACL(ctx, bucketPath, objectKey)
	if err != nil {
		logrus.WithError(err).Warn("Failed to get object ACL for permission check")
		// If object has no ACL, fall back to bucket ACL
		// Extract bucket name from path
		parts := strings.SplitN(bucketPath, "/", 2)
		var tenantID, bucketName string
		if len(parts) == 2 {
			tenantID = parts[0]
			bucketName = parts[1]
		} else {
			tenantID = ""
			bucketName = bucketPath
		}
		return h.checkBucketACLPermission(ctx, tenantID, bucketName, userID, permission)
	}

	// Convert from object.ACL to acl.ACL
	aclData := h.convertObjectACLToInternal(objectACL)
	if aclData == nil {
		logrus.Warn("Failed to convert object ACL")
		// Extract bucket name from path
		parts := strings.SplitN(bucketPath, "/", 2)
		var tenantID, bucketName string
		if len(parts) == 2 {
			tenantID = parts[0]
			bucketName = parts[1]
		} else {
			tenantID = ""
			bucketName = bucketPath
		}
		return h.checkBucketACLPermission(ctx, tenantID, bucketName, userID, permission)
	}

	// Get ACL manager
	aclManager := h.getACLManager()
	if aclManager == nil {
		logrus.Warn("ACL manager not available")
		return false
	}

	// Check if user has permission on object ACL
	hasPermission := aclManager.CheckPermission(ctx, aclData, userID, permission)

	// If user doesn't have explicit permission, check if AllUsers has permission on object
	if !hasPermission {
		hasPermission = aclManager.CheckPublicAccess(aclData, permission)
	}

	// If object ACL doesn't grant permission, fall back to bucket ACL
	// This allows objects to inherit bucket-level permissions
	if !hasPermission {
		parts := strings.SplitN(bucketPath, "/", 2)
		var tenantID, bucketName string
		if len(parts) == 2 {
			tenantID = parts[0]
			bucketName = parts[1]
		} else {
			tenantID = ""
			bucketName = bucketPath
		}
		return h.checkBucketACLPermission(ctx, tenantID, bucketName, userID, permission)
	}

	return hasPermission
}

// checkPublicBucketAccess checks if a bucket allows public access via ACL
func (h *Handler) checkPublicBucketAccess(ctx context.Context, tenantID, bucketName string, permission acl.Permission) bool {
	if h.bucketManager == nil {
		return false
	}

	// IgnorePublicAcls voids every public ACL grant. RestrictPublicBuckets voids
	// public bucket policies, not ACLs, as in AWS S3.
	if pab, err := h.bucketManager.GetPublicAccessBlock(ctx, tenantID, bucketName); err == nil && pab != nil {
		if pab.IgnorePublicAcls {
			return false
		}
	}
	// ACLs off decide nothing, as in AWS.
	if bucket.ACLsDisabled(ctx, h.bucketManager, tenantID, bucketName) {
		return false
	}

	// Get bucket ACL
	bucketACL, err := h.bucketManager.GetBucketACL(ctx, tenantID, bucketName)
	if err != nil {
		return false
	}

	aclData, ok := bucketACL.(*acl.ACL)
	if !ok || aclData == nil {
		return false
	}

	aclManager := h.getACLManager()
	if aclManager == nil {
		return false
	}

	return aclManager.CheckPublicAccess(aclData, permission)
}

// publicObjectRead decides a read without credentials by the ACL of the object,
// of the version read, as AWS does: READ on the bucket lists it and opens none
// of its objects. A key or version that does not exist is told (404) to whoever
// may list the bucket, and refused (403) to the rest.
func (h *Handler) publicObjectRead(ctx context.Context, tenantID, bucketName, objectKey, versionID string) bool {
	if h.objectManager == nil || h.bucketManager == nil {
		return false
	}
	if pab, err := h.bucketManager.GetPublicAccessBlock(ctx, tenantID, bucketName); err == nil && pab != nil && pab.IgnorePublicAcls {
		return false
	}
	if bucket.ACLsDisabled(ctx, h.bucketManager, tenantID, bucketName) {
		return false
	}
	bucketPath := bucketName
	if tenantID != "" {
		bucketPath = tenantID + "/" + bucketName
	}
	var version []string
	if versionID != "" {
		version = []string{versionID}
	}
	objectACL, err := h.objectManager.GetObjectACL(ctx, bucketPath, objectKey, version...)
	if errors.Is(err, object.ErrObjectNotFound) {
		return h.checkPublicBucketAccess(ctx, tenantID, bucketName, acl.PermissionRead)
	}
	if err != nil {
		return false
	}
	aclData := h.convertObjectACLToInternal(objectACL)
	aclManager := h.getACLManager()
	if aclData == nil || aclManager == nil {
		return false
	}
	return aclManager.CheckPublicAccess(aclData, acl.PermissionRead)
}

// checkPublicObjectAccess checks if an object allows public access via ACL
func (h *Handler) checkPublicObjectAccess(ctx context.Context, bucketPath, objectKey string, permission acl.Permission) bool {
	if h.objectManager == nil {
		return false
	}
	// ACLs off decide nothing, as in AWS.
	tenantID, name, inTenant := strings.Cut(bucketPath, "/")
	if !inTenant {
		tenantID, name = "", bucketPath
	}
	if h.bucketManager != nil && bucket.ACLsDisabled(ctx, h.bucketManager, tenantID, name) {
		return false
	}

	// Get object ACL (bucketPath already contains tenant prefix if needed)
	objectACL, err := h.objectManager.GetObjectACL(ctx, bucketPath, objectKey)
	if err != nil {
		// If object has no ACL, check bucket ACL
		// Extract bucket name from path
		parts := strings.SplitN(bucketPath, "/", 2)
		var tenantID, bucketName string
		if len(parts) == 2 {
			tenantID = parts[0]
			bucketName = parts[1]
		} else {
			tenantID = ""
			bucketName = bucketPath
		}
		return h.checkPublicBucketAccess(ctx, tenantID, bucketName, permission)
	}

	aclData := h.convertObjectACLToInternal(objectACL)
	if aclData == nil {
		// Extract bucket name from path
		parts := strings.SplitN(bucketPath, "/", 2)
		var tenantID, bucketName string
		if len(parts) == 2 {
			tenantID = parts[0]
			bucketName = parts[1]
		} else {
			tenantID = ""
			bucketName = bucketPath
		}
		return h.checkPublicBucketAccess(ctx, tenantID, bucketName, permission)
	}

	aclManager := h.getACLManager()
	if aclManager == nil {
		return false
	}

	return aclManager.CheckPublicAccess(aclData, permission)
}

// getACLManager extracts the ACL manager from bucket manager
// This is a helper to access the internal ACL manager
func (h *Handler) getACLManager() acl.Manager {
	// Try to extract ACL manager from bucket manager
	if bm, ok := h.bucketManager.(interface{ GetACLManager() interface{} }); ok {
		aclMgr := bm.GetACLManager()
		if mgr, ok := aclMgr.(acl.Manager); ok {
			return mgr
		}
	}
	return nil
}

// convertObjectACLToInternal converts object.ACL to acl.ACL
func (h *Handler) convertObjectACLToInternal(objACL *object.ACL) *acl.ACL {
	if objACL == nil {
		return nil
	}

	aclData := &acl.ACL{
		Owner: acl.Owner{
			ID:          objACL.Owner.ID,
			DisplayName: objACL.Owner.DisplayName,
		},
		Grants: make([]acl.Grant, len(objACL.Grants)),
	}

	for i, grant := range objACL.Grants {
		aclData.Grants[i] = acl.Grant{
			Grantee: acl.Grantee{
				Type:         acl.GranteeType(grant.Grantee.Type),
				ID:           grant.Grantee.ID,
				DisplayName:  grant.Grantee.DisplayName,
				EmailAddress: grant.Grantee.EmailAddress,
				URI:          grant.Grantee.URI,
			},
			Permission: acl.Permission(grant.Permission),
		}
	}

	return aclData
}

// DeleteObjectVersion handles DELETE /{bucket}/{key}?versionId={id}
func (h *Handler) DeleteObjectVersion(w http.ResponseWriter, r *http.Request) {
	// This handler is called when DELETE has versionId query parameter
	// Redirect to DeleteObject which now handles versionId
	h.DeleteObject(w, r)
}

// ========== GetObject Helper Functions (Refactoring for Complexity Reduction) ==========

// handleVeeamSOSAPIObject handles VEEAM SOSAPI virtual objects
func (h *Handler) handleVeeamSOSAPIObject(w http.ResponseWriter, r *http.Request, objectKey string) bool {
	if !isVeeamSOSAPIObject(objectKey) {
		return false
	}

	bucketName := mux.Vars(r)["bucket"]
	tenantID := h.resolveBucketTenantID(r, bucketName)
	user, ok := auth.GetUserFromContext(r.Context())
	if !ok {
		h.writeError(w, "AccessDenied", "Authentication required", objectKey, r)
		return true
	}
	if !h.userCanPerformS3ActionInTenant(r.Context(), user, tenantID, auth.ActionGetObject, objectARN(bucketName, objectKey)) {
		h.writeError(w, "AccessDenied", "Access denied", objectKey, r)
		return true
	}

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"object": objectKey,
	}).Debug("Serving VEEAM SOSAPI virtual object (authenticated)")

	data, contentType, err := h.getSOSAPIVirtualObject(r.Context(), bucketName, tenantID, objectKey)
	if err != nil {
		h.writeError(w, "InternalError", err.Error(), objectKey, r)
		return true
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("ETag", `"sosapi-virtual-object"`)
	w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
	w.WriteHeader(http.StatusOK)
	w.Write(data) //nolint:gosec // G705: XML the server generates
	return true
}

// validateShareAccess validates if object is shared and returns real bucket/object names and tenant.
// For clean share URLs (no tenant in path), lookup is by bucket+object only; tenantID is passed
// empty so the store finds the share regardless of which tenant owns the bucket.
func (h *Handler) validateShareAccess(r *http.Request, bucketName, objectKey string) (string, string, string, error) {
	if h.shareManager == nil {
		return "", "", "", fmt.Errorf("share manager not available")
	}

	realBucket := bucketName
	realObject := objectKey
	extractedTenant := ""

	// If bucketName starts with "tenant-", it's actually the tenant ID (legacy path-style)
	if strings.HasPrefix(bucketName, "tenant-") {
		extractedTenant = bucketName
		parts := strings.SplitN(objectKey, "/", 2)
		if len(parts) == 2 {
			realBucket = parts[0]
			realObject = parts[1]
		} else {
			realBucket = objectKey
			realObject = ""
		}
		logrus.WithFields(logrus.Fields{
			"originalBucket":  bucketName,
			"originalObject":  objectKey,
			"extractedTenant": extractedTenant,
			"realBucket":      realBucket,
			"realObject":      realObject,
		}).Debug("Extracted tenant from URL path")
	}

	// Normalize for lookup: URL path may be percent-encoded (e.g. %2F for /)
	lookupBucket := realBucket
	lookupObject := realObject
	if d, err := url.PathUnescape(realBucket); err == nil {
		lookupBucket = d
	}
	if d, err := url.PathUnescape(realObject); err == nil {
		lookupObject = d
	}

	shareInterface, err := h.shareManager.GetShareByObject(r.Context(), lookupBucket, lookupObject, extractedTenant)
	if err != nil {
		logrus.WithFields(logrus.Fields{
			"bucket": lookupBucket,
			"object": lookupObject,
			"tenant": extractedTenant,
			"error":  err.Error(),
		}).Warn("Unauthenticated access denied - no active share found")
		return "", "", "", err
	}

	s, ok := shareInterface.(*share.Share)
	if !ok || s == nil {
		return "", "", "", fmt.Errorf("share manager returned invalid type")
	}
	// A share is served while who made it may act: an inactive user, one of an
	// inactive tenant or one deleted shares nothing, until it is active again.
	// It serves what its maker may read now, as a presigned URL does.
	if h.authManager != nil {
		creator, err := h.authManager.GetUser(r.Context(), s.CreatedBy)
		if err != nil || !h.authManager.AccountActive(r.Context(), creator) || !h.authManager.TenantActive(r.Context(), s.TenantID) {
			logrus.WithFields(logrus.Fields{"bucket": s.BucketName, "object": s.ObjectKey, "tenant": s.TenantID}).
				Warn("Unauthenticated access denied - the share's owner or tenant is not active")
			return "", "", "", fmt.Errorf("the share's owner or tenant is not active")
		}
		if !h.userCanPerformS3ActionInTenant(r.Context(), creator, s.TenantID, readObjectAction(r), objectARN(s.BucketName, s.ObjectKey)) {
			logrus.WithFields(logrus.Fields{"bucket": s.BucketName, "object": s.ObjectKey, "tenant": s.TenantID}).
				Warn("Unauthenticated access denied - the share's owner may no longer read the object")
			return "", "", "", fmt.Errorf("the share's owner may no longer read the object")
		}
	}

	// Return the share's bucket/object so path resolution uses the canonical stored values
	shareTenantID := s.TenantID
	logrus.WithFields(logrus.Fields{
		"bucket":   s.BucketName,
		"object":   s.ObjectKey,
		"tenantID": shareTenantID,
	}).Info("Shared object access - bypassing authentication")

	return s.BucketName, s.ObjectKey, shareTenantID, nil
}

// sendRangeResponse sends a partial content response for Range requests
func (h *Handler) sendRangeResponse(ctx context.Context, w http.ResponseWriter, reader io.ReadCloser, rangeStart, rangeEnd, totalSize int64, limiter *rate.Limiter) error {
	contentLength := rangeEnd - rangeStart + 1

	// Set 206 Partial Content headers
	w.Header().Set("Content-Length", strconv.FormatInt(contentLength, 10))
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rangeStart, rangeEnd, totalSize))
	w.WriteHeader(http.StatusPartialContent)

	// Skip to start position if needed
	if rangeStart > 0 {
		if seeker, ok := reader.(io.Seeker); ok {
			// Use Seek if available (more efficient)
			if _, err := seeker.Seek(rangeStart, io.SeekStart); err != nil {
				logrus.WithError(err).Error("Failed to seek to range start")
				return err
			}
		} else {
			// Fall back to reading and discarding bytes
			if _, err := io.CopyN(io.Discard, reader, rangeStart); err != nil {
				logrus.WithError(err).Error("Failed to skip to range start")
				return err
			}
		}
	}

	// Copy only the requested range (throttled to the tenant budget if set).
	// The seek/skip above ran on the raw reader; only the streamed bytes count.
	if _, err := io.CopyN(w, bandwidth.ThrottleReader(ctx, reader, limiter), contentLength); err != nil && err != io.EOF {
		logrus.WithError(err).Error("Failed to write partial object data")
		return err
	}

	return nil
}

// sendFullResponse sends the complete object response
func (h *Handler) sendFullResponse(ctx context.Context, w http.ResponseWriter, reader io.Reader, size int64, limiter *rate.Limiter) error {
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))

	// Copy object data to response (throttled to the tenant budget if set).
	if _, err := io.Copy(w, bandwidth.ThrottleReader(ctx, reader, limiter)); err != nil {
		logrus.WithError(err).Error("Failed to write object data")
		return err
	}

	return nil
}

// ========== DeleteObject Helper Functions (Refactoring for Complexity Reduction) ==========

// checkDeleteObjectPermission checks if user/anonymous has permission to delete object
func (h *Handler) checkDeleteObjectPermission(ctx context.Context, user *auth.User, userExists bool, tenantID, bucketName, bucketPath, objectKey, versionID string) bool {
	hasPermission := false

	action := auth.ActionDeleteObject
	if versionID != "" {
		action = auth.ActionDeleteObjectVersion
	}
	if userExists {
		hasPermission = h.userCanPerformS3ActionInTenant(ctx, user, tenantID, action,
			objectARN(bucketName, objectKey))
	} else {
		hasPermission = h.anonymousAllowed(ctx, tenantID, action, objectARN(bucketName, objectKey), func() bool {
			// A public WRITE grant deletes an object, not one of its versions:
			// that is the owner's, or a bucket policy's to give, as in AWS S3.
			if versionID != "" {
				return false
			}
			return h.checkPublicObjectAccess(ctx, bucketPath, objectKey, acl.PermissionWrite) ||
				h.checkPublicBucketAccess(ctx, tenantID, bucketName, acl.PermissionWrite)
		})
	}

	return hasPermission
}

// validateBypassGovernance authorizes deleting an object that is still under
func (h *Handler) validateBypassGovernance(ctx context.Context, user *auth.User, userExists bool, tenantID, bucketName, objectKey string) error {
	if !userExists {
		return fmt.Errorf("authentication required for bypass governance retention")
	}

	if !h.userCanPerformS3ActionInTenant(ctx, user, tenantID, auth.ActionBypassGovernanceRetention,
		objectARN(bucketName, objectKey)) {
		return fmt.Errorf("you do not have permission to bypass governance retention")
	}
	return nil
}

// handleDeleteObjectErrors handles specific delete errors and writes appropriate response
func (h *Handler) handleDeleteObjectErrors(w http.ResponseWriter, r *http.Request, err error, bucketName, objectKey, versionID string) bool {
	if err == nil {
		return false
	}
	if h.writeObjectNameError(w, r, objectKey, err) {
		return true
	}

	if errors.Is(err, cluster.ErrClusterDegraded) {
		w.Header().Set("Retry-After", "30")
		h.writeError(w, "ServiceUnavailable", "Cluster degraded — replication quorum unavailable, retry later", objectKey, r)
		return true
	}

	if err == object.ErrBucketNotFound {
		h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
		return true
	}

	if versionID != "" && err == object.ErrObjectNotFound {
		h.writeError(w, "NoSuchVersion", "The specified version does not exist", objectKey, r)
		return true
	}

	// S3 spec: DELETE on non-existent current object should return success (idempotent)
	if err == object.ErrObjectNotFound {
		logrus.WithFields(logrus.Fields{
			"bucket": bucketName,
			"object": objectKey,
		}).Debug("DELETE on non-existent object - returning success (S3 spec)")
		w.WriteHeader(http.StatusNoContent)
		return true
	}

	// Check if it's a retention error with detailed information
	if retErr, ok := err.(*object.RetentionError); ok {
		h.writeError(w, "AccessDenied", retErr.Error(), objectKey, r)
		return true
	}

	// Check for other Object Lock errors
	if err == object.ErrObjectUnderLegalHold {
		h.writeError(w, "AccessDenied", "Object is under legal hold and cannot be deleted", objectKey, r)
		return true
	}

	h.writeError(w, "InternalError", err.Error(), objectKey, r)
	return true
}

// setDeleteResponseHeaders sets appropriate response headers for delete operation
func (h *Handler) setDeleteResponseHeaders(w http.ResponseWriter, deleteMarkerVersionID, versionID string, deletedVersionWasDeleteMarker bool) {
	if deleteMarkerVersionID != "" {
		// A delete marker was created
		w.Header().Set("x-amz-version-id", deleteMarkerVersionID)
		w.Header().Set("x-amz-delete-marker", "true")
	} else if versionID != "" {
		// A specific version was permanently deleted
		w.Header().Set("x-amz-version-id", versionID)
		if deletedVersionWasDeleteMarker {
			w.Header().Set("x-amz-delete-marker", "true")
		}
	}
}

// bucketMissing reports whether the bucket bucketPath names is not there.
func (h *Handler) bucketMissing(ctx context.Context, bucketPath string) bool {
	tenantID, name := "", bucketPath
	if i := strings.LastIndex(bucketPath, "/"); i >= 0 {
		tenantID, name = bucketPath[:i], bucketPath[i+1:]
	}
	_, err := h.bucketManager.GetBucketInfo(ctx, tenantID, name)
	return errors.Is(err, bucket.ErrBucketNotFound)
}

func (h *Handler) handleVersionedObjectNotFound(w http.ResponseWriter, r *http.Request, bucketPath, objectKey, versionID string) bool {
	version, found := h.findExactObjectVersion(r.Context(), bucketPath, objectKey, versionID)
	if versionID != "" && !found {
		h.writeError(w, "NoSuchVersion", "The specified version does not exist", objectKey, r)
		return true
	}
	if !isS3DeleteMarkerVersion(version) {
		return false
	}

	w.Header().Set("x-amz-delete-marker", "true")
	if version.VersionID != "" {
		w.Header().Set("x-amz-version-id", version.VersionID)
	}
	if !version.LastModified.IsZero() {
		w.Header().Set("Last-Modified", version.LastModified.UTC().Format(http.TimeFormat))
	}

	if versionID != "" {
		h.writeError(w, "MethodNotAllowed", "The specified method is not allowed against this resource", objectKey, r)
		return true
	}

	h.writeError(w, "NoSuchKey", "The specified key does not exist", objectKey, r)
	return true
}

func (h *Handler) findExactObjectVersion(ctx context.Context, bucketPath, objectKey, versionID string) (*metadata.ObjectVersion, bool) {
	if h.metadataStore == nil {
		return nil, false
	}
	// Scoped to this key's own version range. Listing the bucket's versions and
	// filtering afterwards turns every miss — the probe a backup tool makes
	// before each write — into a full scan of the bucket.
	versions, err := h.metadataStore.GetObjectVersions(ctx, bucketPath, objectKey)
	if err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{
			"bucket":    bucketPath,
			"object":    objectKey,
			"versionID": versionID,
		}).Debug("failed to inspect object versions for S3 delete-marker response")
		return nil, false
	}
	for _, version := range versions {
		if version == nil || version.Key != objectKey {
			continue
		}
		if versionID != "" {
			if version.VersionID == versionID {
				return version, true
			}
			continue
		}
		if version.IsLatest {
			return version, true
		}
	}
	return nil, false
}

func isS3DeleteMarkerVersion(version *metadata.ObjectVersion) bool {
	return version != nil && version.Size == 0 && version.ETag == ""
}

func parseS3TaggingHeader(raw string) (*object.TagSet, error) {
	if raw == "" {
		return nil, nil
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return nil, fmt.Errorf("tagging header is not valid URL-encoded form data")
	}
	tags := &object.TagSet{Tags: make([]object.Tag, 0, len(values))}
	for key, vals := range values {
		for _, value := range vals {
			tags.Tags = append(tags.Tags, object.Tag{Key: key, Value: value})
		}
		if len(vals) == 0 {
			tags.Tags = append(tags.Tags, object.Tag{Key: key})
		}
	}
	if err := object.ValidateTags(tags.Tags); err != nil {
		return nil, err
	}
	return tags, nil
}

// resolveBucketPath determines the correct bucket path based on share tenant or standard path
func (h *Handler) resolveBucketPath(r *http.Request, bucketName, shareTenantID string) string {
	if shareTenantID != "" {
		return shareTenantID + "/" + bucketName
	}
	return h.getBucketPath(r, bucketName)
}

// validateBucketReadPermission validates bucket-level read permissions for GetObject
func (h *Handler) validateBucketReadPermission(
	w http.ResponseWriter,
	r *http.Request,
	user *auth.User,
	userExists bool,
	allowedByShare bool,
	tenantID string,
	bucketName string,
	objectKey string,
) bool {
	// An active share of the object allows the read.
	if allowedByShare {
		return true
	}

	if userExists {
		action := auth.ActionGetObject
		if r.URL.Query().Get("versionId") != "" {
			action = auth.ActionGetObjectVersion
		}

		if h.userCanPerformS3ActionInTenant(r.Context(), user, tenantID, action, objectARN(bucketName, objectKey)) {
			return true
		}
		h.writeError(w, "AccessDenied", "Access Denied", objectKey, r)
		return false
	}

	if h.anonymousAllowed(r.Context(), tenantID, readObjectAction(r), objectARN(bucketName, objectKey), func() bool {
		return h.publicObjectRead(r.Context(), tenantID, bucketName, objectKey, r.URL.Query().Get("versionId"))
	}) {
		return true
	}

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"object": objectKey,
	}).Warn("Public access denied - object not publicly readable")
	h.writeError(w, "AccessDenied", "Access Denied", objectKey, r)
	return false
}

// validateConditionalHeaders validates If-Match, If-None-Match, If-Modified-Since
// and If-Unmodified-Since headers per the AWS S3 / RFC 7232 spec.
// ETag conditions are evaluated first; date conditions follow.
func (h *Handler) validateConditionalHeaders(w http.ResponseWriter, r *http.Request, etag string, lastModified time.Time) bool {
	ifMatch := r.Header.Get("If-Match")
	ifNoneMatch := r.Header.Get("If-None-Match")

	if ifMatch != "" && !etagSatisfies(etag, ifMatch) {
		h.writeError(w, "PreconditionFailed",
			"At least one of the pre-conditions you specified did not hold", r.URL.Path, r)
		return false
	}

	// A 304 carries no body, and names the object a cache keeps: its ETag and
	// time, as AWS and RFC 7232 give them.
	notModified := func() {
		w.Header().Set("ETag", QuoteETag(etag))
		w.Header().Set("Last-Modified", lastModified.UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusNotModified)
	}
	if ifNoneMatch != "" && etagSatisfies(etag, ifNoneMatch) {
		notModified()
		return false
	}

	// Date conditions (only evaluated when the corresponding ETag header is absent).
	if ifModifiedSince := r.Header.Get("If-Modified-Since"); ifModifiedSince != "" && ifNoneMatch == "" {
		if t, err := http.ParseTime(ifModifiedSince); err == nil {
			// Object has NOT been modified since the given time → 304.
			if !lastModified.After(t) {
				notModified()
				return false
			}
		}
	}

	if ifUnmodifiedSince := r.Header.Get("If-Unmodified-Since"); ifUnmodifiedSince != "" && ifMatch == "" {
		if t, err := http.ParseTime(ifUnmodifiedSince); err == nil {
			// Object HAS been modified since the given time → 412.
			if lastModified.After(t) {
				w.WriteHeader(http.StatusPreconditionFailed)
				return false
			}
		}
	}

	return true
}

// etagSatisfies reports whether an ETag meets an If-Match / If-None-Match
// condition. The header may be "*", one entity tag, or a comma-separated list —
// comparing it as a single opaque string fails every list a client sends.
func etagSatisfies(etag, condition string) bool {
	condition = strings.TrimSpace(condition)
	if condition == "*" {
		return true
	}
	for _, candidate := range strings.Split(condition, ",") {
		candidate = strings.TrimSpace(candidate)
		candidate = strings.TrimPrefix(candidate, "W/") // a weak validator still names the same entity
		if candidate != "" && normalizeETag(etag) == normalizeETag(candidate) {
			return true
		}
	}
	return false
}

// normalizeETag strips surrounding double-quote characters from an ETag value so that
// "abc123" and abc123 compare as equal. This is needed because the stored ETag may or
// may not include quotes while the If-Match / If-None-Match header value may differ.
func normalizeETag(etag string) string {
	return strings.Trim(etag, "\"")
}

// QuoteETag is an ETag as S3 and HTTP send it, between double quotes; it is
// kept without them.
func QuoteETag(etag string) string {
	if etag == "" {
		return ""
	}
	return `"` + normalizeETag(etag) + `"`
}

// setUserMetadataHeaders writes x-amz-meta-* with the key as stored. Header.Set
// would canonicalise it to X-Amz-Meta-Proyecto, and the client reads the case
// back off the wire.
func setUserMetadataHeaders(w http.ResponseWriter, metadata map[string]string) {
	for k, v := range metadata {
		w.Header()["x-amz-meta-"+strings.ToLower(k)] = []string{v}
	}
}

// setObjectHeaders sets the headers a read of obj is sent, GET or HEAD, and
// those its response-* parameters ask for. A range or a part is sent without
// the object's checksum, which is not the one of its bytes.
func (h *Handler) setObjectHeaders(w http.ResponseWriter, r *http.Request, obj *object.Object, isRange bool) {
	hdr := w.Header()
	hdr.Set("Content-Type", obj.ContentType)
	hdr.Set("ETag", QuoteETag(obj.ETag))
	hdr.Set("Last-Modified", obj.LastModified.UTC().Format(http.TimeFormat))
	hdr.Set("Accept-Ranges", "bytes")
	hdr.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	// As AWS: every class but STANDARD is named.
	if sc := storageClassOrStandard(obj.StorageClass); sc != "STANDARD" {
		hdr.Set("x-amz-storage-class", sc)
	}
	obj.SetStoredHeaders(hdr)
	setUserMetadataHeaders(w, obj.Metadata)

	if obj.Tags != nil && len(obj.Tags.Tags) > 0 {
		hdr.Set("x-amz-tagging-count", strconv.Itoa(len(obj.Tags.Tags)))
	}
	if obj.VersionID != "" {
		hdr.Set("x-amz-version-id", obj.VersionID)
	}

	// Object Lock headers (Veeam compatibility)
	if obj.Retention != nil {
		hdr.Set("x-amz-object-lock-mode", obj.Retention.Mode)
		hdr.Set("x-amz-object-lock-retain-until-date", obj.Retention.RetainUntilDate.UTC().Format(time.RFC3339))
	}
	if obj.LegalHold != nil && obj.LegalHold.Status == "ON" {
		hdr.Set("x-amz-object-lock-legal-hold", "ON")
	}

	// The checksum is sent to a read that asks for it, as AWS sends it.
	if !isRange && obj.ChecksumAlgorithm != "" && obj.ChecksumValue != "" &&
		strings.EqualFold(r.Header.Get("x-amz-checksum-mode"), "ENABLED") {
		hdr.Set("x-amz-checksum-algorithm", obj.ChecksumAlgorithm)
		hdr.Set("x-amz-checksum-"+strings.ToLower(obj.ChecksumAlgorithm), obj.ChecksumValue)
	}
	if obj.SSEAlgorithm != "" {
		hdr.Set("x-amz-server-side-encryption", obj.SSEAlgorithm)
	}

	// Restore status (S3 Glacier restore)
	if obj.RestoreStatus == "ongoing" {
		hdr.Set("x-amz-restore", `ongoing-request="true"`)
	} else if obj.RestoreStatus == "restored" && obj.RestoreExpiresAt != nil {
		hdr.Set("x-amz-restore",
			fmt.Sprintf(`ongoing-request="false", expiry-date="%s"`, obj.RestoreExpiresAt.UTC().Format(http.TimeFormat)))
	}

	for name, value := range responseOverrides(r.URL.Query()) {
		hdr.Set(name, value)
	}
}

// validateTenantQuota checks tenant storage quota before accepting upload
// Returns error if quota is exceeded, nil if quota check passes or is skipped
func (h *Handler) validateTenantQuota(
	r *http.Request,
	user *auth.User,
	userExists bool,
	bucketName string,
	objectKey string,
	decodedContentLength string,
) error {
	// Skip quota check if no auth manager, no user, or no tenant ID
	if h.authManager == nil || !userExists || user.TenantID == "" {
		return nil
	}

	bucketTenantID := h.resolveBucketTenantID(r, bucketName)
	if bucketTenantID != user.TenantID {
		return nil
	}

	// Get content length for quota check
	contentLength := r.ContentLength
	if decodedContentLength != "" {
		if size, err := strconv.ParseInt(decodedContentLength, 10, 64); err == nil {
			contentLength = size
		}
	}

	// Skip if no content
	if contentLength <= 0 {
		return nil
	}

	// Calculate actual storage increment (consider existing object size)
	var sizeIncrement int64 = contentLength
	bucketPath := h.getBucketPath(r, bucketName)
	existingObj, err := h.objectManager.GetObjectMetadata(r.Context(), bucketPath, objectKey)
	if err == nil && existingObj != nil {
		// Object exists - calculate size difference for quota check
		sizeIncrement = contentLength - existingObj.Size
		logrus.WithFields(logrus.Fields{
			"existingSize":  existingObj.Size,
			"newSize":       contentLength,
			"sizeIncrement": sizeIncrement,
		}).Debug("Object exists, calculating size increment")
	}

	// Only check quota if we're adding storage (sizeIncrement > 0)
	if sizeIncrement <= 0 {
		logrus.WithField("sizeIncrement", sizeIncrement).Debug("Skipping quota check (not adding storage)")
		return nil
	}

	logrus.WithFields(logrus.Fields{
		"tenantID":      user.TenantID,
		"sizeIncrement": sizeIncrement,
	}).Info("Checking tenant storage quota")

	if err := h.authManager.CheckTenantStorageQuota(r.Context(), user.TenantID, sizeIncrement); err != nil {
		logrus.WithFields(logrus.Fields{
			"bucket":        bucketName,
			"object":        objectKey,
			"tenantID":      user.TenantID,
			"contentLength": contentLength,
			"existingSize": func() int64 {
				if existingObj != nil {
					return existingObj.Size
				}
				return 0
			}(),
			"sizeIncrement": sizeIncrement,
			"error":         err,
		}).Warn("Tenant storage quota exceeded")
		return err
	}

	logrus.Info("Quota check passed")
	return nil
}

// validateBucketWritePermission checks if user has WRITE permission via ACL
// Uses cascading permission checks: same-tenant, cross-tenant ACL, authenticated users, full control, public access
func (h *Handler) validateBucketWritePermission(
	r *http.Request,
	user *auth.User,
	userExists bool,
	tenantID string,
	bucketName string,
	objectKey string,
) bool {
	if !userExists {
		return h.anonymousAllowed(r.Context(), tenantID, auth.ActionPutObject, objectARN(bucketName, objectKey), func() bool {
			return h.checkPublicBucketAccess(r.Context(), tenantID, bucketName, acl.PermissionWrite)
		})
	}

	if h.userCanPerformS3ActionInTenant(r.Context(), user, tenantID, auth.ActionPutObject, objectARN(bucketName, objectKey)) {
		return true
	}

	return false
}

// detectAndDecodeAwsChunked detects AWS chunked encoding and returns appropriate body reader
// AWS CLI and MinIO-Go use "aws-chunked" encoding - detect by headers or content inspection
func (h *Handler) detectAndDecodeAwsChunked(
	r *http.Request,
	bucketName string,
	objectKey string,
	contentEncoding string,
	decodedContentLength string,
) io.Reader {
	var bodyReader io.Reader = r.Body
	// Only the headers say a body is aws-chunked: one that merely starts like
	// a chunk is the object.
	if isAwsChunked(r) {
		logrus.WithFields(logrus.Fields{
			"bucket":                 bucketName,
			"object":                 objectKey,
			"decoded-content-length": decodedContentLength,
		}).Info("AWS chunked encoding detected - decoding")

		chunked := NewAwsChunkedReader(bodyReader).ChecksumTrailersInto(r.Header)
		if signing, ok := auth.ChunkSigningFrom(r.Context()); ok {
			chunked.VerifyingChunks(signing)
		}
		bodyReader = chunked

		// Update Content-Length header for storage layer
		if decodedContentLength != "" {
			if size, err := strconv.ParseInt(decodedContentLength, 10, 64); err == nil {
				r.ContentLength = size
				r.Header.Set("Content-Length", decodedContentLength)
			}
		}

		dropAwsChunkedCoding(r.Header)
	}

	return bodyReader
}

const diskFullMessage = "The disk is full: no more objects can be written until space is freed"

// writeObjectWriteError answers a failed object write with the S3 error that
// names its cause.
func (h *Handler) writeObjectWriteError(w http.ResponseWriter, r *http.Request, err error, bucketName, objectKey string) {
	if h.writeCustomerKeyError(w, r, objectKey, err) {
		return
	}
	switch {
	case errors.Is(err, cluster.ErrClusterDegraded):
		w.Header().Set("Retry-After", "30")
		h.writeError(w, "ServiceUnavailable", "Cluster degraded — replication quorum unavailable, retry later", objectKey, r)
	case errors.Is(err, object.ErrBucketNotFound):
		h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
	case isQuotaExceeded(err):
		h.writeError(w, "QuotaExceeded", err.Error(), objectKey, r)
	case object.IsDiskFull(err):
		h.writeError(w, "InsufficientStorage", diskFullMessage, objectKey, r)
	case errors.Is(err, object.ErrPreconditionFailed):
		h.writeError(w, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold", objectKey, r)
	case errors.Is(err, object.ErrObjectNotFound):
		h.writeError(w, "NoSuchKey", "The specified key does not exist", objectKey, r)
	case h.writeObjectNameError(w, r, objectKey, err):
	case errors.Is(err, object.ErrBadDigest):
		h.writeError(w, "BadDigest", err.Error(), objectKey, r)
	case errors.Is(err, object.ErrInvalidDigest):
		h.writeError(w, "InvalidDigest", err.Error(), objectKey, r)
	case errors.Is(err, object.ErrUnknownChecksum):
		h.writeError(w, "InvalidRequest", err.Error(), objectKey, r)
	case errors.Is(err, ErrInvalidAwsChunkedSize):
		h.writeError(w, "InvalidRequest", "The aws-chunked body is malformed", objectKey, r)
	case errors.Is(err, auth.ErrChunkSignatureMismatch):
		h.writeError(w, "SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided.", objectKey, r)
	case errors.Is(err, auth.ErrContentSHA256Mismatch):
		h.writeError(w, "XAmzContentSHA256Mismatch", "The provided 'x-amz-content-sha256' header does not match what was computed.", objectKey, r)
	case isObjectLockRequestError(err):
		h.writeError(w, "InvalidRequest", err.Error(), objectKey, r)
	default:
		h.writeError(w, "InternalError", err.Error(), objectKey, r)
	}
}

// isQuotaExceeded reports a write refused by a bucket or tenant quota. A
// failure to check the quota is not one.
func isQuotaExceeded(err error) bool {
	return errors.Is(err, object.ErrBucketQuotaExceeded) || errors.Is(err, auth.ErrStorageQuotaExceeded)
}

// isObjectLockRequestError reports Object Lock headers the write refused.
func isObjectLockRequestError(err error) bool {
	return errors.Is(err, object.ErrInvalidRetentionMode) || errors.Is(err, object.ErrRetentionDateInPast) ||
		errors.Is(err, object.ErrInvalidLegalHoldStatus) || errors.Is(err, object.ErrNoRetentionConfiguration)
}

// applyObjectCannedACLHeader applies a canned ACL value to an object.
// The authenticated user is resolved from ctx for the owner field.
// Called after successful PutObject and CompleteMultipartUpload when x-amz-acl is present.
func (h *Handler) applyObjectCannedACLHeader(ctx context.Context, bucketPath, objectKey, cannedACL string) {
	if !acl.IsValidCannedACL(cannedACL) {
		logrus.WithFields(logrus.Fields{
			"bucketPath": bucketPath,
			"object":     objectKey,
			"acl":        cannedACL,
		}).Warn("applyObjectCannedACLHeader: invalid canned ACL value, skipping")
		return
	}

	ownerID, ownerDisplayName := "maxiofs", "MaxIOFS"
	if user, ok := auth.GetUserFromContext(ctx); ok && user != nil {
		ownerID = user.ID
		ownerDisplayName = user.Username
	}

	grants := acl.GetCannedACLGrants(cannedACL, ownerID, ownerDisplayName)
	if grants == nil {
		return
	}

	objectGrants := make([]object.Grant, len(grants))
	for i, g := range grants {
		objectGrants[i] = object.Grant{
			Grantee: object.Grantee{
				Type:         string(g.Grantee.Type),
				ID:           g.Grantee.ID,
				DisplayName:  g.Grantee.DisplayName,
				EmailAddress: g.Grantee.EmailAddress,
				URI:          g.Grantee.URI,
			},
			Permission: string(g.Permission),
		}
	}

	aclData := &object.ACL{
		Owner:  object.Owner{ID: ownerID, DisplayName: ownerDisplayName},
		Grants: objectGrants,
	}

	if err := h.objectManager.SetObjectACL(ctx, bucketPath, objectKey, aclData); err != nil {
		logrus.WithFields(logrus.Fields{
			"bucketPath": bucketPath,
			"object":     objectKey,
			"acl":        cannedACL,
		}).WithError(err).Warn("applyObjectCannedACLHeader: failed to apply canned ACL")
	}
}

// setPutObjectResponseHeaders sets response headers for PutObject operation
func (h *Handler) setPutObjectResponseHeaders(w http.ResponseWriter, obj *object.Object) {
	w.Header().Set("ETag", QuoteETag(obj.ETag))
	w.Header().Set("Date", time.Now().UTC().Format(http.TimeFormat))

	if obj.VersionID != "" {
		w.Header().Set("x-amz-version-id", obj.VersionID)
	}

	if obj.ChecksumAlgorithm != "" && obj.ChecksumValue != "" {
		w.Header().Set("x-amz-checksum-algorithm", obj.ChecksumAlgorithm)
		w.Header().Set("x-amz-checksum-"+strings.ToLower(obj.ChecksumAlgorithm), obj.ChecksumValue)
	}

	if obj.SSEAlgorithm != "" {
		w.Header().Set("x-amz-server-side-encryption", obj.SSEAlgorithm)
	}
}

// validateHeadBucketReadPermission checks if user has READ permission on bucket (not object)
// Similar to validateBucketReadPermission but without presigned URL or share support
func (h *Handler) validateHeadBucketReadPermission(
	w http.ResponseWriter,
	r *http.Request,
	user *auth.User,
	userExists bool,
	tenantID string,
	bucketName string,
	objectKey string,
) bool {
	if !userExists {
		if h.anonymousAllowed(r.Context(), tenantID, readObjectAction(r), objectARN(bucketName, objectKey), func() bool {
			return h.publicObjectRead(r.Context(), tenantID, bucketName, objectKey, r.URL.Query().Get("versionId"))
		}) {
			return true
		}

		logrus.WithFields(logrus.Fields{
			"bucket": bucketName,
			"object": objectKey,
		}).Warn("Public access denied for HeadObject - object not publicly readable")
		h.writeError(w, "AccessDenied", "Access Denied", objectKey, r)
		return false
	}

	action := auth.ActionGetObject
	if r.URL.Query().Get("versionId") != "" {
		action = auth.ActionGetObjectVersion
	}

	if h.userCanPerformS3ActionInTenant(r.Context(), user, tenantID, action, objectARN(bucketName, objectKey)) {
		return true
	}

	// No ACL cascade for an authenticated caller — see validateBucketReadPermission.
	// ACLs and public access decide anonymous requests, in the branch above.
	h.writeError(w, "AccessDenied", "Access Denied", objectKey, r)
	return false
}

// parseObjectLockConfigXML reads and parses Object Lock configuration XML from request body
func (h *Handler) parseObjectLockConfigXML(
	w http.ResponseWriter,
	r *http.Request,
	bucketName string,
) (*ObjectLockConfiguration, bool) {
	body, err := readS3ControlBody(w, r)
	if err != nil {
		logrus.WithError(err).Error("PutObjectLockConfiguration - Failed to read request body")
		h.writeError(w, "InvalidRequest", "Failed to read request body", bucketName, r)
		return nil, false
	}
	defer r.Body.Close()

	// Read in any namespace: ObjectLockConfiguration's own name is written in S3's.
	var request struct {
		XMLName           xml.Name        `xml:"ObjectLockConfiguration"`
		ObjectLockEnabled string          `xml:"ObjectLockEnabled"`
		Rule              *ObjectLockRule `xml:"Rule,omitempty"`
	}
	if err := xml.Unmarshal(body, &request); err != nil {
		logrus.WithError(err).Error("PutObjectLockConfiguration - Failed to unmarshal XML")
		h.writeError(w, "MalformedXML", "The XML you provided was not well-formed", bucketName, r)
		return nil, false
	}

	return &ObjectLockConfiguration{ObjectLockEnabled: request.ObjectLockEnabled, Rule: request.Rule}, true
}

// calculateRetentionDays converts years/days to total days
func calculateRetentionDays(years int, days int) int {
	if years > 0 {
		return years * 365
	}
	return days
}

// updateBucketRetentionConfig updates bucket's Object Lock retention configuration
func updateBucketRetentionConfig(
	bucketInfo *bucket.Bucket,
	newConfig *ObjectLockConfiguration,
) {
	// Initialize structures if needed
	if bucketInfo.ObjectLock.Rule == nil {
		bucketInfo.ObjectLock.Rule = &bucket.ObjectLockRule{}
	}
	if bucketInfo.ObjectLock.Rule.DefaultRetention == nil {
		bucketInfo.ObjectLock.Rule.DefaultRetention = &bucket.DefaultRetention{}
	}

	// Update mode
	bucketInfo.ObjectLock.Rule.DefaultRetention.Mode = newConfig.Rule.DefaultRetention.Mode

	// Update retention period (years or days)
	if newConfig.Rule.DefaultRetention.Years > 0 {
		years := newConfig.Rule.DefaultRetention.Years
		bucketInfo.ObjectLock.Rule.DefaultRetention.Years = &years
		bucketInfo.ObjectLock.Rule.DefaultRetention.Days = nil
	} else {
		days := newConfig.Rule.DefaultRetention.Days
		bucketInfo.ObjectLock.Rule.DefaultRetention.Days = &days
		bucketInfo.ObjectLock.Rule.DefaultRetention.Years = nil
	}
}

// storageClassOrStandard returns sc if non-empty, otherwise "STANDARD".
func storageClassOrStandard(sc string) string {
	if sc == "" {
		return "STANDARD"
	}
	return sc
}

// RestoreObject handles POST /{bucket}/{object}?restore.
func (h *Handler) RestoreObject(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := getObjectKey(r)

	if !h.requireObjectS3Action(w, r, bucketName, objectKey, auth.ActionRestoreObject) {
		return
	}
	tenantID := h.resolveBucketTenantID(r, bucketName)
	bucketPath := h.resolveBucketPath(r, bucketName, "")
	versionID := r.URL.Query().Get("versionId")

	// Parse the RestoreRequest XML (Days field is what matters)
	type glacierJobParams struct {
		Tier string `xml:"Tier"`
	}
	type restoreRequestXML struct {
		Days             int               `xml:"Days"`
		GlacierJobParams *glacierJobParams `xml:"GlacierJobParameters"`
	}
	var req restoreRequestXML
	if err := decodeS3ControlXML(w, r, &req); err != nil {
		h.writeError(w, "MalformedXML", "The XML you provided was not well-formed", bucketName, r)
		return
	}

	days := req.Days
	if days <= 0 {
		days = 1 // default to 1 day if not specified
	}

	// Verify the object exists
	var obj *object.Object
	var err error
	obj, err = h.objectManager.GetObjectMetadata(r.Context(), bucketPath, objectKey, versionID)
	if err != nil {
		if err == object.ErrObjectNotFound {
			h.writeError(w, "NoSuchKey", "The specified key does not exist", objectKey, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), objectKey, r)
		return
	}

	// If already restored and not expired, return 409 RestoreAlreadyInProgress
	if obj.RestoreStatus == "ongoing" ||
		(obj.RestoreStatus == "restored" && obj.RestoreExpiresAt != nil && obj.RestoreExpiresAt.After(time.Now())) {
		h.writeError(w, "RestoreAlreadyInProgress",
			"Object restore is already in progress", objectKey, r)
		return
	}

	// Mark as restored with expiry = now + days
	expiresAt := time.Now().UTC().AddDate(0, 0, days)
	if setErr := h.objectManager.SetRestoreStatus(r.Context(), bucketPath, objectKey, "restored", &expiresAt, versionID); setErr != nil {
		h.writeError(w, "InternalError", setErr.Error(), objectKey, r)
		return
	}

	_ = tenantID // used for future per-tenant restore quota tracking
	w.WriteHeader(http.StatusOK)
}

// NotImplemented answers a request S3 has and MaxIOFS does not serve.
func (h *Handler) NotImplemented(w http.ResponseWriter, r *http.Request) {
	resource := mux.Vars(r)["bucket"]
	if key := getObjectKey(r); key != "" {
		resource = key
	}
	h.writeError(w, "NotImplemented", "A header you provided implies functionality that is not implemented", resource, r)
}

// userCanPerformS3Action asks the user's policies whether they allow a specific
// readObjectAction is the action a read of an object asks for: of a version
// when one is named.
func readObjectAction(r *http.Request) string {
	if r.URL.Query().Get("versionId") != "" {
		return auth.ActionGetObjectVersion
	}
	return auth.ActionGetObject
}

func bucketARN(bucketName string) string {
	return "arn:aws:s3:::" + bucketName
}

func objectARN(bucketName, objectKey string) string {
	return bucketARN(bucketName) + "/" + objectKey
}

func (h *Handler) requireBucketS3Action(w http.ResponseWriter, r *http.Request, bucketName, action string) bool {
	user, userExists := auth.GetUserFromContext(r.Context())
	if !userExists {
		h.writeError(w, "AccessDenied", "Access Denied", bucketName, r)
		return false
	}
	tenantID := h.resolveBucketTenantID(r, bucketName)
	if h.userCanPerformS3ActionInTenant(r.Context(), user, tenantID, action, bucketARN(bucketName)) {
		return true
	}
	h.writeError(w, "AccessDenied", "Access Denied", bucketName, r)
	return false
}

// requireBucketExists answers NoSuchBucket for a bucket that does not exist,
// as AWS answers a request about any of its subresources.
func (h *Handler) requireBucketExists(w http.ResponseWriter, r *http.Request, bucketName string) bool {
	_, err := h.bucketManager.GetBucketInfo(r.Context(), h.resolveBucketTenantID(r, bucketName), bucketName)
	switch {
	case err == nil:
		return true
	case errors.Is(err, bucket.ErrBucketNotFound):
		h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
	default:
		h.writeError(w, "InternalError", err.Error(), bucketName, r)
	}
	return false
}

// objectLockHeaders are the Object Lock headers a write can carry.
var objectLockHeaders = []string{
	"x-amz-object-lock-mode", "x-amz-object-lock-retain-until-date", "x-amz-object-lock-legal-hold",
}

// requireObjectLockHeaderActions asserts the permissions that Object Lock
// headers on a write need beyond the write itself, as in AWS S3:
// s3:PutObjectRetention for a mode or retain-until date, s3:PutObjectLegalHold
// for a legal hold. The bucket default retention needs neither.
func (h *Handler) requireObjectLockHeaderActions(w http.ResponseWriter, r *http.Request, bucketName, objectKey string) bool {
	if r.Header.Get("x-amz-object-lock-mode") != "" || r.Header.Get("x-amz-object-lock-retain-until-date") != "" {
		if !h.requireObjectS3ActionOnVersion(w, r, bucketName, objectKey, auth.ActionPutObjectRetention, "") {
			return false
		}
	}
	if r.Header.Get("x-amz-object-lock-legal-hold") != "" {
		if !h.requireObjectS3ActionOnVersion(w, r, bucketName, objectKey, auth.ActionPutObjectLegalHold, "") {
			return false
		}
	}
	return true
}

// requirePublicACLAllowed answers AccessDenied for a public ACL when the
// bucket's Block Public Access blocks public ACLs.
func (h *Handler) requirePublicACLAllowed(w http.ResponseWriter, r *http.Request, bucketName, resource string, public bool) bool {
	if !public {
		return true
	}
	err := bucket.CheckPublicACL(r.Context(), h.bucketManager, h.resolveBucketTenantID(r, bucketName), bucketName)
	switch {
	case err == nil:
		return true
	case errors.Is(err, bucket.ErrPublicACLBlocked):
		h.writeError(w, "AccessDenied", "Access Denied: the bucket's Block Public Access blocks public ACLs", resource, r)
	case errors.Is(err, bucket.ErrBucketNotFound):
		h.writeError(w, "NoSuchBucket", "The specified bucket does not exist", bucketName, r)
	default:
		h.writeError(w, "InternalError", err.Error(), resource, r)
	}
	return false
}

// requireACLHeaderAllowed is requireACLAllowed and requirePublicACLAllowed for
// the x-amz-acl of a write.
func (h *Handler) requireACLHeaderAllowed(w http.ResponseWriter, r *http.Request, bucketName, objectKey string) bool {
	canned := r.Header.Get("x-amz-acl")
	return h.requireACLAllowed(w, r, bucketName, objectKey, acl.OwnerOnlyCannedACL(canned)) &&
		h.requirePublicACLAllowed(w, r, bucketName, objectKey, acl.IsPublicCannedACL(canned))
}

// requireACLAllowed answers 400 AccessControlListNotSupported for an ACL that
// grants to anyone but its owner, on a bucket whose ACLs are off, as AWS does.
func (h *Handler) requireACLAllowed(w http.ResponseWriter, r *http.Request, bucketName, resource string, ownerOnly bool) bool {
	if errors.Is(bucket.CheckACLAllowed(r.Context(), h.bucketManager, h.resolveBucketTenantID(r, bucketName), bucketName, ownerOnly), bucket.ErrACLsDisabled) {
		h.writeError(w, "AccessControlListNotSupported", "The bucket does not allow ACLs", resource, r)
		return false
	}
	return true
}

// objectACLOwnerOnly reports whether an object ACL grants nothing to anyone but
// its owner.
func objectACLOwnerOnly(a *object.ACL) bool {
	for _, g := range a.Grants {
		if g.Grantee.Type != string(acl.GranteeTypeCanonicalUser) || g.Grantee.ID != a.Owner.ID {
			return false
		}
	}
	return true
}

func (h *Handler) requireObjectS3Action(w http.ResponseWriter, r *http.Request, bucketName, objectKey, action string) bool {
	return h.requireObjectS3ActionOnVersion(w, r, bucketName, objectKey, action,
		r.URL.Query().Get("versionId"))
}

// requireObjectS3ActionOnVersion is the same check with the version stated
func (h *Handler) requireObjectS3ActionOnVersion(w http.ResponseWriter, r *http.Request, bucketName, objectKey, action, versionID string) bool {
	user, userExists := auth.GetUserFromContext(r.Context())
	if !userExists {
		h.writeError(w, "AccessDenied", "Access Denied", objectKey, r)
		return false
	}
	tenantID := h.resolveBucketTenantID(r, bucketName)
	resource := objectARN(bucketName, objectKey)

	if versionID != "" && action != auth.ActionGetObjectVersion &&
		action != auth.ActionDeleteObjectVersion &&
		!h.userCanPerformS3ActionInTenant(r.Context(), user, tenantID,
			auth.ActionGetObjectVersion, resource) {
		h.writeError(w, "AccessDenied", "Access Denied", objectKey, r)
		return false
	}

	if h.userCanPerformS3ActionInTenant(r.Context(), user, tenantID, action, resource) {
		return true
	}
	h.writeError(w, "AccessDenied", "Access Denied", objectKey, r)
	return false
}

// requireUploadTarget asserts that a multipart upload is the one the request
func (h *Handler) requireUploadTarget(w http.ResponseWriter, r *http.Request, uploadID, bucketPath, objectKey string) bool {
	if h.uploadMatchesTarget(r, uploadID, bucketPath, objectKey) {
		return true
	}
	h.writeError(w, "NoSuchUpload", "The specified upload does not exist", objectKey, r)
	return false
}

// uploadMatchesTarget is the same question without writing a response, for
// CompleteMultipartUpload: it answers 200 before the outcome and reports
// failures in the XML body. A mismatch reads "does not exist", so another
// tenant's upload is not confirmed.
func (h *Handler) uploadMatchesTarget(r *http.Request, uploadID, bucketPath, objectKey string) bool {
	if h.metadataStore == nil {
		return false
	}

	upload, err := h.metadataStore.GetMultipartUpload(r.Context(), uploadID)
	if err != nil || upload == nil {
		return false
	}

	if upload.Bucket != bucketPath || upload.Key != objectKey {
		logrus.WithFields(logrus.Fields{
			"uploadId":      uploadID,
			"requestBucket": bucketPath,
			"requestKey":    objectKey,
			"uploadBucket":  upload.Bucket,
			"uploadKey":     upload.Key,
		}).Warn("Multipart upload does not belong to the requested object")
		return false
	}

	return true
}

// BucketOwnerRecorder is how ownership reaches the permission model.
type BucketOwnerRecorder interface {
	GrantBucketOwnerPolicy(bucketName, ownerType, ownerID string) error
	RevokeBucketPolicies(bucketName string) ([]auth.InlinePolicyRef, error)
}

// policySetFor returns the permissions resolved for this request, or resolves
// them if the request never carried a set.
func (h *Handler) policySetFor(ctx context.Context, user *auth.User) *auth.PolicySet {
	if h.authManager == nil || user == nil {
		return nil
	}

	if set, ok := auth.PolicySetFromContext(ctx); ok && set.UserID == user.ID {
		return set
	}

	resolver, ok := h.authManager.(interface {
		ResolvePolicySet(context.Context, *auth.User) (*auth.PolicySet, error)
	})
	if !ok {
		return nil
	}

	set, err := resolver.ResolvePolicySet(ctx, user)
	if err != nil {
		return nil
	}
	return set
}

// userCanPerformS3Action answers for a resource that belongs to no tenant: the
// shared namespace, or a permission that names no bucket.
func (h *Handler) userCanPerformS3Action(ctx context.Context, user *auth.User, action, resource string) bool {
	return h.policySetFor(ctx, user).AllowsOwnAccount(action, resource)
}

// userCanPerformS3ActionInTenant answers the same question inside the tenant
func (h *Handler) userCanPerformS3ActionAnywhere(ctx context.Context, user *auth.User, action string) bool {
	if h.authManager == nil || user == nil {
		return false
	}

	set, ok := auth.PolicySetFromContext(ctx)
	if !ok || set.UserID != user.ID {
		resolver, ok := h.authManager.(interface {
			ResolvePolicySet(context.Context, *auth.User) (*auth.PolicySet, error)
		})
		if !ok {
			return false
		}
		var err error
		if set, err = resolver.ResolvePolicySet(ctx, user); err != nil {
			return false
		}
	}
	if !set.AllowsAnywhere(action) {
		name := user.Username
		if name == "" {
			name = user.ID
		}
		auth.NoteRefusal(ctx, name, action, "*", "no policy of the caller allows it")
		return false
	}
	return true
}

func (h *Handler) userCanPerformS3ActionInTenant(ctx context.Context, user *auth.User, bucketTenantID, action, resource string) bool {
	refusal := h.policySetFor(ctx, user).Refusal(auth.AccessRequest{
		Action:   action,
		Resource: resource,
		Owner:    auth.OwnedBy(bucketTenantID),
		BucketPolicy: bucket.DecideBucketPolicy(ctx, h.bucketManager, bucketTenantID, action, resource,
			bucket.PolicyPrincipals(user)),
	})
	if refusal != "" {
		name := user.Username
		if name == "" {
			name = user.ID
		}
		auth.NoteRefusal(ctx, name, action, resource, refusal)
	}
	return refusal == ""
}

// anonymousAllowed decides a request without credentials: a bucket policy
// Deny refuses it, a bucket policy Allow to everyone grants it, and otherwise
// the public ACL decides.
func (h *Handler) anonymousAllowed(ctx context.Context, tenantID, action, resource string, aclAllows func() bool) bool {
	// Nothing of an inactive tenant is served, whatever its buckets allow.
	if h.authManager != nil && !h.authManager.TenantActive(ctx, tenantID) {
		auth.NoteRefusal(ctx, "anonymous", action, resource, "the tenant is inactive")
		return false
	}
	switch bucket.DecideAnonymousBucketPolicy(ctx, h.bucketManager, tenantID, action, resource) {
	case auth.BucketPolicyDeny:
		auth.NoteRefusal(ctx, "anonymous", action, resource, "the bucket policy denies it")
		return false
	case auth.BucketPolicyAllow:
		return true
	}
	if !aclAllows() {
		auth.NoteRefusal(ctx, "anonymous", action, resource, "neither the bucket policy nor an ACL allows it")
		return false
	}
	return true
}
