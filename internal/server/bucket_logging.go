package server

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/sirupsen/logrus"
)

// AccessLogEntry represents a single S3 request to be logged to the target bucket.
type AccessLogEntry struct {
	Timestamp  time.Time
	BucketName string
	ObjectKey  string
	Operation  string
	RemoteIP   string
	UserAgent  string
	Requester  string
	RequestID  string
	HTTPStatus int
	BytesSent  int64
}

// ofCopySource is the record of the GET part of the copy e records, for the
// source's bucket: AWS logs a copy twice.
func (e AccessLogEntry) ofCopySource(source auth.CopySource) AccessLogEntry {
	e.BucketName, e.ObjectKey, e.Operation, e.BytesSent = source.Bucket, source.Key, "REST.COPY.OBJECT_GET", 0
	if source.Read {
		e.HTTPStatus = http.StatusOK
	}
	return e
}

// BucketAccessLogger asynchronously delivers S3 server access logs to the configured
// target bucket in AWS S3 access log format.
type BucketAccessLogger struct {
	bucketManager bucket.Manager
	objectManager object.Manager
	tenantOf      func(ctx context.Context, bucketName string) (string, error)
	entries       chan AccessLogEntry
	done          chan struct{}
	stopOnce      sync.Once
	wg            sync.WaitGroup
}

// NewBucketAccessLogger creates and starts the background log-delivery
// goroutine. tenantOf gives the tenant a bucket is in.
func NewBucketAccessLogger(bm bucket.Manager, om object.Manager, tenantOf func(ctx context.Context, bucketName string) (string, error)) *BucketAccessLogger {
	l := &BucketAccessLogger{
		bucketManager: bm,
		objectManager: om,
		tenantOf:      tenantOf,
		entries:       make(chan AccessLogEntry, 1000),
		done:          make(chan struct{}),
	}
	l.wg.Add(1)
	go l.run()
	return l
}

// Log queues an access log entry for async delivery. Drops silently if the buffer is full.
func (l *BucketAccessLogger) Log(entry AccessLogEntry) {
	select {
	case l.entries <- entry:
	default:
		// Buffer full — drop rather than block the request path
	}
}

// Stop signals the background goroutine to flush pending entries and exit,
// then waits for it to finish before returning. This ensures no writes happen
// to the metadata store after Stop() returns, so Pebble can be safely closed.
func (l *BucketAccessLogger) Stop() {
	l.stopOnce.Do(func() { close(l.done) })
	l.wg.Wait()
}

func (l *BucketAccessLogger) run() {
	defer l.wg.Done()
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	var buffer []AccessLogEntry
	flush := func() {
		if len(buffer) == 0 {
			return
		}
		l.flushEntries(buffer)
		buffer = buffer[:0]
	}

	for {
		select {
		case entry := <-l.entries:
			buffer = append(buffer, entry)
			if len(buffer) >= 100 {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-l.done:
			// Drain remaining queued entries before exiting
			for {
				select {
				case entry := <-l.entries:
					buffer = append(buffer, entry)
				default:
					flush()
					return
				}
			}
		}
	}
}

// flushEntries groups entries by source bucket, looks up the logging target for each,
// formats lines in AWS S3 access log format, and writes a single object per bucket.
// A bucket's requests are its own whoever made them, anonymous clients and
// other tenants' users included.
func (l *BucketAccessLogger) flushEntries(entries []AccessLogEntry) {
	type bucketKey struct{ tenantID, bucket string }
	byName := make(map[string][]AccessLogEntry)
	for _, e := range entries {
		byName[e.BucketName] = append(byName[e.BucketName], e)
	}

	ctx := context.Background()
	for name, bEntries := range byName {
		tenantID, err := l.tenantOf(ctx, name)
		if err != nil {
			continue // No such bucket
		}
		k := bucketKey{tenantID, name}
		cfg, err := l.bucketManager.GetLogging(ctx, k.tenantID, k.bucket)
		if err != nil || cfg == nil || cfg.TargetBucket == "" {
			continue // No logging configured for this bucket
		}

		var lines strings.Builder
		for _, e := range bEntries {
			requester := e.Requester
			if requester == "" {
				requester = "-"
			}
			// Encoded, as AWS does: a key may hold spaces and line breaks.
			objectKey := (&url.URL{Path: e.ObjectKey}).EscapedPath()
			if objectKey == "" {
				objectKey = "-"
			}
			// AWS S3 access log format (simplified — no owner/signature fields)
			lines.WriteString(fmt.Sprintf(
				"%s %s [%s] %s %s %s %s %s - %d - %d - \"-\" \"%s\" -\n",
				k.bucket,
				k.bucket,
				e.Timestamp.UTC().Format("02/Jan/2006:15:04:05 +0000"),
				e.RemoteIP,
				requester,
				e.RequestID,
				e.Operation,
				objectKey,
				e.HTTPStatus,
				e.BytesSent,
				e.UserAgent,
			))
		}

		logKey := fmt.Sprintf("%s%s-%s",
			cfg.TargetPrefix,
			time.Now().UTC().Format("2006-01-02-15-04-05"),
			fmt.Sprintf("%d", time.Now().UnixNano()),
		)

		// The logs go to a bucket of the source bucket's tenant: a target
		// elsewhere, configured before that was checked, gets nothing.
		if strings.Contains(cfg.TargetBucket, "/") {
			continue // The path of a tenant's bucket, not a name
		}
		targetBucketPath := cfg.TargetBucket
		if k.tenantID != "" {
			targetBucketPath = k.tenantID + "/" + cfg.TargetBucket
		}
		content := strings.NewReader(lines.String())
		hdrs := make(http.Header)
		hdrs.Set("Content-Type", "text/plain")
		hdrs.Set("Content-Length", fmt.Sprintf("%d", lines.Len()))
		if _, err := l.objectManager.PutObject(ctx, targetBucketPath, logKey, content, hdrs); err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{
				"sourceBucket": k.bucket,
				"targetBucket": cfg.TargetBucket,
				"logKey":       logKey,
			}).Warn("BucketAccessLogger: failed to write access log object")
		}
	}
}

// captureResponseWriter wraps http.ResponseWriter to capture status code and
// bytes written so the access logger can record them without interfering with
// the normal response path. It forwards Flush() so streaming handlers work.
type captureResponseWriter struct {
	http.ResponseWriter
	statusCode  int
	bytes       int64
	wroteHeader bool
}

func (c *captureResponseWriter) WriteHeader(code int) {
	if !c.wroteHeader {
		c.statusCode = code
		c.wroteHeader = true
		c.ResponseWriter.WriteHeader(code)
	}
}

func (c *captureResponseWriter) Write(b []byte) (int, error) {
	if !c.wroteHeader {
		c.statusCode = http.StatusOK
		c.wroteHeader = true
	}
	n, err := c.ResponseWriter.Write(b)
	c.bytes += int64(n)
	return n, err
}

func (c *captureResponseWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// s3AccessLoggingMiddleware returns a gorilla/mux middleware that logs every
// S3 API request to the bucket's configured access-log target (if any).
// It must be registered after the auth middleware so the user is in context.
func (s *Server) s3AccessLoggingMiddleware() mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			crw := &captureResponseWriter{ResponseWriter: w, statusCode: http.StatusOK}
			start := time.Now()
			next.ServeHTTP(crw, r)

			// Extract bucket from the first path segment.
			p := strings.TrimPrefix(r.URL.Path, "/")
			if p == "" || p == "health" || p == "ready" {
				return
			}
			parts := strings.SplitN(p, "/", 2)
			bucketName := parts[0]
			if bucketName == "" {
				return
			}
			var objectKey string
			if len(parts) > 1 {
				objectKey = parts[1]
			}

			// Auth info from context (available only after auth middleware ran).
			requester := "-"
			if user, ok := auth.GetUserFromContext(r.Context()); ok {
				requester = user.Username
			}

			// The client, which a trusted proxy names.
			remoteIP := getClientIP(r, s.proxyTrust())

			requestID := w.Header().Get("x-amz-request-id")

			entry := AccessLogEntry{
				Timestamp:  start,
				BucketName: bucketName,
				ObjectKey:  objectKey,
				Operation:  inferS3Operation(r, objectKey != ""),
				RemoteIP:   remoteIP,
				UserAgent:  r.UserAgent(),
				Requester:  requester,
				RequestID:  requestID,
				HTTPStatus: crw.statusCode,
				BytesSent:  crw.bytes,
			}
			s.accessLogger.Log(entry)
			if source := auth.OutcomeOf(r.Context()).CopySource; source.Bucket != "" {
				s.accessLogger.Log(entry.ofCopySource(source))
			}
		})
	}
}

// s3Operations are the operations a parameter of the query names.
var s3Operations = []struct {
	object              bool
	method, param, name string
}{
	{true, http.MethodPut, "uploadId", "REST.PUT.PART"},
	{true, http.MethodPost, "restore", "REST.POST.OBJECT.RESTORE"},
	{true, http.MethodPost, "select", "REST.SELECT.OBJECT"},
	{true, http.MethodPost, "uploads", "REST.INIT.UPLOAD"},
	{true, http.MethodPost, "uploadId", "REST.COMPLETE.UPLOAD"},
	{false, http.MethodGet, "uploads", "REST.GET.BUCKET.LISTMULTIPARTUPLOADS"},
	{false, http.MethodGet, "versions", "REST.GET.BUCKET.VERSIONS"},
	{false, http.MethodPost, "delete", "REST.POST.BUCKET.DELETE"},
}

// inferS3Operation maps an HTTP method + query string to an AWS S3 access log
// operation name (e.g. REST.GET.OBJECT, REST.PUT.BUCKET).
func inferS3Operation(r *http.Request, isObject bool) string {
	query := r.URL.Query()
	for _, op := range s3Operations {
		if op.object == isObject && op.method == r.Method && query.Has(op.param) {
			return op.name
		}
	}
	return methodOperation(r, isObject)
}

// methodOperation is the operation the method of a request alone names.
func methodOperation(r *http.Request, isObject bool) string {
	switch {
	case !slices.Contains([]string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPost, http.MethodDelete}, r.Method):
		return r.Method
	case !isObject:
		return "REST." + r.Method + ".BUCKET"
	case r.Method == http.MethodPut && r.Header.Get("x-amz-copy-source") != "":
		return "REST.COPY.OBJECT"
	}
	return "REST." + r.Method + ".OBJECT"
}

// bucketTenant is the tenant a bucket is in: bucket names are unique across
// tenants.
func (s *Server) bucketTenant(ctx context.Context, name string) (string, error) {
	meta, err := s.metadataStore.GetBucketByName(ctx, name)
	if err != nil {
		return "", err
	}
	if meta == nil {
		return "", fmt.Errorf("bucket %s not found", name)
	}
	return meta.TenantID, nil
}
