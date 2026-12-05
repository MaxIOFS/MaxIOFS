package metrics

import "time"

// MetricSnapshot represents a point-in-time snapshot of all metrics
type MetricSnapshot struct {
	ID        int64                  `json:"id"`
	Timestamp time.Time              `json:"timestamp"`
	Type      string                 `json:"type"` // "system", "storage", "s3", "performance"
	Data      map[string]interface{} `json:"data"`
}

// HistoryStoreInterface defines the interface for metrics history storage.
type HistoryStoreInterface interface {
	SaveSnapshot(metricType string, data map[string]interface{}) error
	GetSnapshots(metricType string, start, end time.Time) ([]MetricSnapshot, error)
	GetLatestSnapshot(metricType string) (*MetricSnapshot, error)
	GetSnapshotsIntelligent(metricType string, start, end time.Time) ([]MetricSnapshot, error)
	AggregateHourlyMetrics() error
	CleanupOldMetrics() error
	GetStats() (map[string]interface{}, error)
	Close() error
}
