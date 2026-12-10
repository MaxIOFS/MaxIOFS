package cluster

import "time"

// Node represents a cluster node
type Node struct {
	ID               string     `json:"id"`
	Name             string     `json:"name"`
	Endpoint         string     `json:"endpoint"`
	APIURL           string     `json:"api_url,omitempty"` // where it takes the S3 requests other nodes send it; empty = Endpoint
	NodeToken        string     `json:"-"`                 // Never expose in JSON
	Region           string     `json:"region"`
	Priority         int        `json:"priority"`
	HealthStatus     string     `json:"health_status"`
	LastHealthCheck  *time.Time `json:"last_health_check"`
	LastSeen         *time.Time `json:"last_seen"`
	LatencyMs        int        `json:"latency_ms"`
	CapacityTotal    int64      `json:"capacity_total"`
	CapacityUsed     int64      `json:"capacity_used"`
	BucketCount      int        `json:"bucket_count"`
	Metadata         string     `json:"metadata"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	UnavailableSince *time.Time `json:"unavailable_since,omitempty"`
	// ChangedAt is when the fields every node holds alike last changed (unix
	// seconds): name, endpoint, API URL, token, region, priority, Drained and
	// StorageClass.
	ChangedAt int64 `json:"changed_at"`
	// Drained marks a node an administrator takes out of the cluster: it takes
	// no new data and its copies are moved to the other nodes; once it holds
	// none it is out of service (dead) on every node.
	Drained bool `json:"drained"`
	// StorageClass is the class whose data the node keeps (see StorageClass);
	// empty for STANDARD.
	StorageClass string `json:"storage_class"`
}

// HealthStatus represents node health status
type HealthStatus struct {
	NodeID       string    `json:"node_id"`
	Status       string    `json:"status"` // healthy, degraded, unavailable, unknown
	LatencyMs    int       `json:"latency_ms"`
	LastCheck    time.Time `json:"last_check"`
	ErrorMessage string    `json:"error_message,omitempty"`
}

// ClusterStatus represents overall cluster status
type ClusterStatus struct {
	IsEnabled        bool      `json:"is_enabled"`
	TotalNodes       int       `json:"total_nodes"`
	HealthyNodes     int       `json:"healthy_nodes"`
	DegradedNodes    int       `json:"degraded_nodes"`
	UnavailableNodes int       `json:"unavailable_nodes"`
	TotalBuckets     int       `json:"total_buckets"`
	LastUpdated      time.Time `json:"last_updated"`
}

// ClusterConfig represents this node's cluster configuration
type ClusterConfig struct {
	NodeID           string    `json:"node_id"`
	NodeName         string    `json:"node_name"`
	ClusterToken     string    `json:"-"` // Never expose in JSON
	IsClusterEnabled bool      `json:"is_cluster_enabled"`
	Region           string    `json:"region"`
	CreatedAt        time.Time `json:"created_at"`
}

// ClusterInfo contains information about a cluster for validation
type ClusterInfo struct {
	ClusterID string `json:"cluster_id"`
	Region    string `json:"region"`
	NodeCount int    `json:"node_count"`
}

// HealthCheckResult is returned by health check operations
type HealthCheckResult struct {
	Healthy       bool   `json:"healthy"`
	LatencyMs     int    `json:"latency_ms"`
	ErrorMessage  string `json:"error_message,omitempty"`
	CapacityTotal int64  `json:"capacity_total,omitempty"`
	CapacityUsed  int64  `json:"capacity_used,omitempty"`
	BucketCount   int    `json:"bucket_count,omitempty"`
	// DrainDone is set by a drained node that holds no data any more.
	DrainDone bool `json:"drain_done,omitempty"`
	// Drain is how far a drained node is in moving its objects off.
	Drain *DrainProgress `json:"drain,omitempty"`
}

// DrainProgress is how far a drained node is in moving its objects to the
// other nodes, as it counts them: what it held when the move started, and
// what it holds still. EtaSeconds is the time left at the pace so far; 0 while
// nothing has moved.
type DrainProgress struct {
	StartedAt        time.Time `json:"started_at"`
	TotalObjects     int64     `json:"total_objects"`
	TotalBytes       int64     `json:"total_bytes"`
	RemainingObjects int64     `json:"remaining_objects"`
	RemainingBytes   int64     `json:"remaining_bytes"`
	EtaSeconds       int64     `json:"eta_seconds"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// Health status constants
const (
	HealthStatusHealthy         = "healthy"
	HealthStatusDegraded        = "degraded"
	HealthStatusUnavailable     = "unavailable"
	HealthStatusUnknown         = "unknown"
	HealthStatusDead            = "dead"
	HealthStatusStoragePressure = "storage_pressure"
)

// InService reports whether a node serves requests and is sent every change:
// a healthy node, a slow one, or one under storage pressure, drained or not.
func (n *Node) InService() bool {
	switch n.HealthStatus {
	case HealthStatusHealthy, HealthStatusDegraded, HealthStatusStoragePressure:
		return true
	}
	return false
}

// TakesData reports whether a node is given new copies of data: a healthy or
// slow node, not one under storage pressure nor one being drained.
func (n *Node) TakesData() bool {
	return !n.Drained && (n.HealthStatus == HealthStatusHealthy || n.HealthStatus == HealthStatusDegraded)
}
