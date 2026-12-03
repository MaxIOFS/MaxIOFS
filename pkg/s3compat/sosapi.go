package s3compat

import (
	"context"
	"encoding/xml"
	"fmt"
	"strings"

	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/sirupsen/logrus"
)

// SOSAPI (Smart Object Storage API) constants
const (
	// System object path for VEEAM SOSAPI
	systemXMLObject   = ".system-d26a9498-cb7c-4a87-a44a-8ae204f5ba6c/system.xml"
	capacityXMLObject = ".system-d26a9498-cb7c-4a87-a44a-8ae204f5ba6c/capacity.xml"

	// VEEAM User-Agent detection
	veeamAgentSubstr = "APN/1.0 Veeam/1.0"
)

// APIEndpoints defines IAM and STS endpoints (optional, used when IAMSTS capability is true)
type APIEndpoints struct {
	IAMEndpoint string `xml:"IAMEndpoint"`
	STSEndpoint string `xml:"STSEndpoint"`
}

// SystemInfo represents VEEAM SOSAPI system.xml structure
// SystemInfo structure for SOSAPI system.xml
type SystemInfo struct {
	XMLName              xml.Name `xml:"SystemInfo" json:"-"`
	ProtocolVersion      string   `xml:"ProtocolVersion"`
	ModelName            string   `xml:"ModelName"`
	ProtocolCapabilities struct {
		CapacityInfo   bool `xml:"CapacityInfo"`
		UploadSessions bool `xml:"UploadSessions"`
		IAMSTS         bool `xml:"IAMSTS"`
	} `xml:"ProtocolCapabilities"`
	APIEndpoints          *APIEndpoints `xml:"APIEndpoints,omitempty"`
	SystemRecommendations struct {
		S3ConcurrentTaskLimit    int `xml:"S3ConcurrentTaskLimit,omitempty"`
		S3MultiObjectDeleteLimit int `xml:"S3MultiObjectDeleteLimit,omitempty"`
		StorageCurrentTaskLimit  int `xml:"StorageCurrentTaskLimit,omitempty"`
		KBBlockSize              int `xml:"KbBlockSize"`
	} `xml:"SystemRecommendations"`
}

// CapacityInfo represents VEEAM SOSAPI capacity.xml structure
type CapacityInfo struct {
	XMLName   xml.Name `xml:"CapacityInfo"`
	Capacity  int64    `xml:"Capacity"`
	Available int64    `xml:"Available"`
	Used      int64    `xml:"Used"`
}

// isVeeamSOSAPIObject checks if the object path is a VEEAM SOSAPI special file
func isVeeamSOSAPIObject(objectKey string) bool {
	return strings.HasSuffix(objectKey, systemXMLObject) ||
		strings.HasSuffix(objectKey, capacityXMLObject) ||
		objectKey == systemXMLObject ||
		objectKey == capacityXMLObject
}

// isVeeamClient checks if the User-Agent indicates a VEEAM client
func isVeeamClient(userAgent string) bool {
	return strings.Contains(userAgent, veeamAgentSubstr) ||
		strings.Contains(strings.ToLower(userAgent), "veeam")
}

// generateSystemXML generates the SOSAPI system.xml content.
func generateSystemXML(iamSTSEndpoint string) ([]byte, error) {
	sysInfo := SystemInfo{
		ProtocolVersion: `"1.0"`,
		ModelName:       `"MaxIOFS"`,
	}

	// Initialize inline ProtocolCapabilities
	sysInfo.ProtocolCapabilities.CapacityInfo = true
	sysInfo.ProtocolCapabilities.UploadSessions = false // Disabled - not fully implemented yet

	if iamSTSEndpoint != "" {
		sysInfo.ProtocolCapabilities.IAMSTS = true
		sysInfo.APIEndpoints = &APIEndpoints{
			IAMEndpoint: iamSTSEndpoint,
			STSEndpoint: iamSTSEndpoint,
		}
	}

	// Initialize inline SystemRecommendations (ONLY KbBlockSize)
	sysInfo.SystemRecommendations.KBBlockSize = 4096
	// MaxIOFS does NOT set S3ConcurrentTaskLimit, S3MultiObjectDeleteLimit, StorageCurrentTaskLimit
	// Those fields are omitempty and left as 0 (omitted from XML)

	// Use xml.Marshal WITHOUT indentation (compact XML format)
	output, err := xml.Marshal(sysInfo)
	if err != nil {
		return nil, err
	}

	xmlData := []byte(xml.Header + string(output))

	// Log the generated XML for debugging
	logrus.WithFields(logrus.Fields{
		"protocol_version": sysInfo.ProtocolVersion,
		"model_name":       sysInfo.ModelName,
		"xml_length":       len(xmlData),
	}).Debug("Generated SOSAPI system.xml - MaxIOFS S3-compatible storage")

	return xmlData, nil
}

// generateCapacityXML generates the SOSAPI capacity.xml content
// totalCapacity and availableCapacity should be in bytes
func generateCapacityXML(totalCapacity, availableCapacity int64) ([]byte, error) {
	used := totalCapacity - availableCapacity
	if used < 0 {
		used = 0
	}

	capInfo := CapacityInfo{
		Capacity:  totalCapacity,
		Available: availableCapacity,
		Used:      used,
	}

	output, err := xml.MarshalIndent(capInfo, "", "  ")
	if err != nil {
		return nil, err
	}

	return []byte(xml.Header + string(output)), nil
}

// getSOSAPIVirtualObject returns the content for SOSAPI virtual objects.
// bucketName/tenantID identify the bucket VEEAM is querying so that a per-bucket
// quota can be reported as the advertised capacity.
func (h *Handler) getSOSAPIVirtualObject(ctx context.Context, bucketName, tenantID, objectKey string) ([]byte, string, error) {
	var data []byte
	var err error
	switch {
	case strings.HasSuffix(objectKey, systemXMLObject):
		endpoint := ""
		if h.iamSTSEndpoint != nil {
			endpoint = h.iamSTSEndpoint()
		}
		data, err = generateSystemXML(endpoint)
	case strings.HasSuffix(objectKey, capacityXMLObject):
		data, err = generateCapacityXML(h.sosapiCapacity(ctx, bucketName, tenantID))
	default:
		return nil, "", fmt.Errorf("unknown SOSAPI object: %s", objectKey)
	}
	if err != nil {
		return nil, "", err
	}
	return data, "application/xml", nil
}

// sosapiCapacity is the capacity capacity.xml reports, from the first source
// that has one: the bucket's quota, its tenant's quota, the cluster's room,
// this node's disk. Without any, 1 TB of which 900 GB are available.
func (h *Handler) sosapiCapacity(ctx context.Context, bucketName, tenantID string) (total, available int64) {
	if total, available, ok := h.bucketQuotaCapacity(ctx, bucketName, tenantID); ok {
		return total, available
	}
	if total, available, ok := h.tenantQuotaCapacity(ctx, tenantID); ok {
		return total, available
	}
	if total, available, ok := h.clusterCapacity(ctx); ok {
		return total, available
	}
	if total, available, ok := h.diskCapacity(); ok {
		return total, available
	}
	return 1024 * 1024 * 1024 * 1024, 900 * 1024 * 1024 * 1024
}

// remainingOf is what a quota leaves of total once used is taken: never less
// than nothing.
func remainingOf(total, used int64) int64 {
	return max(total-used, 0)
}

// bucketQuotaCapacity is the bucket's quota, less what the bucket holds.
func (h *Handler) bucketQuotaCapacity(ctx context.Context, bucketName, tenantID string) (int64, int64, bool) {
	if h.bucketManager == nil || bucketName == "" {
		return 0, 0, false
	}
	info, err := h.bucketManager.GetBucketInfo(ctx, tenantID, bucketName)
	if err != nil || info == nil || info.Quota == nil || info.Quota.MaxSizeBytes <= 0 {
		return 0, 0, false
	}
	total, used := info.Quota.MaxSizeBytes, info.TotalSize
	available := remainingOf(total, used)
	logrus.WithFields(logrus.Fields{
		"bucket":      bucketName,
		"quota_bytes": total,
		"used_bytes":  used,
		"free_bytes":  available,
	}).Info("SOSAPI capacity calculated from bucket quota")
	return total, available, true
}

// tenantQuotaCapacity is the quota of the bucket's tenant, less what the
// tenant uses on every node.
func (h *Handler) tenantQuotaCapacity(ctx context.Context, tenantID string) (int64, int64, bool) {
	if tenantID == "" || h.authManager == nil {
		return 0, 0, false
	}
	tenant, err := h.authManager.GetTenant(ctx, tenantID)
	if err != nil {
		logrus.WithError(err).WithField("tenantID", tenantID).Error("Failed to get tenant for SOSAPI capacity")
		return 0, 0, false
	}
	if tenant.MaxStorageBytes <= 0 {
		return 0, 0, false
	}
	total, used := tenant.MaxStorageBytes, tenant.CurrentStorageBytes
	if h.tenantUsage != nil {
		used = h.tenantUsage(ctx, tenant)
	}
	available := remainingOf(total, used)
	logrus.WithFields(logrus.Fields{
		"tenant_id":   tenantID,
		"quota_bytes": total,
		"used_bytes":  used,
		"free_bytes":  available,
	}).Info("SOSAPI capacity calculated from tenant quota")
	return total, available, true
}

// clusterCapacity is the room of a cluster whose nodes all hold every bucket.
func (h *Handler) clusterCapacity(ctx context.Context) (int64, int64, bool) {
	if h.clusterSpace == nil {
		return 0, 0, false
	}
	total, available, ok := h.clusterSpace(ctx)
	if ok {
		logrus.WithFields(logrus.Fields{
			"total_bytes": total,
			"free_bytes":  available,
		}).Info("SOSAPI capacity calculated from the cluster")
	}
	return total, available, ok
}

// diskCapacity is the disk of this node, where the bucket is.
func (h *Handler) diskCapacity() (int64, int64, bool) {
	if h.dataDir == "" {
		return 0, 0, false
	}
	diskInfo, err := disk.Usage(h.dataDir)
	if err != nil {
		logrus.WithError(err).Warn("Failed to get disk usage, using defaults")
		return 0, 0, false
	}
	total, available := int64(diskInfo.Total), int64(object.WritableBytes(diskInfo.Used, diskInfo.Free))
	logrus.WithFields(logrus.Fields{
		"total_bytes": total,
		"free_bytes":  available,
		"used_bytes":  int64(diskInfo.Used),
		"data_dir":    h.dataDir,
	}).Info("SOSAPI capacity calculated from disk")
	return total, available, true
}
