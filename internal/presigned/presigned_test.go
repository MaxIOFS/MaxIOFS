package presigned

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeneratePresignedURL(t *testing.T) {
	params := PresignedURLParams{
		Endpoint:        "http://localhost:8080",
		Bucket:          "test-bucket",
		Key:             "test-key.txt",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		Method:          "GET",
		ExpiresIn:       3600,
		Region:          "us-east-1",
	}

	url, err := GeneratePresignedURL(params)
	require.NoError(t, err)
	assert.NotEmpty(t, url)
	assert.Contains(t, url, "X-Amz-Algorithm=AWS4-HMAC-SHA256")
	assert.Contains(t, url, "X-Amz-Credential=")
	assert.Contains(t, url, "X-Amz-Date=")
	assert.Contains(t, url, "X-Amz-Expires=3600")
	assert.Contains(t, url, "X-Amz-Signature=")
	assert.Contains(t, url, "test-bucket/test-key.txt")
}

func TestGeneratePresignedURL_MissingBucket(t *testing.T) {
	params := PresignedURLParams{
		Endpoint:        "http://localhost:8080",
		Key:             "test-key.txt",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}

	_, err := GeneratePresignedURL(params)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "bucket and key are required")
}

func TestGeneratePresignedURL_MissingKey(t *testing.T) {
	params := PresignedURLParams{
		Endpoint:        "http://localhost:8080",
		Bucket:          "test-bucket",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}

	_, err := GeneratePresignedURL(params)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "bucket and key are required")
}

func TestGeneratePresignedURL_MissingCredentials(t *testing.T) {
	params := PresignedURLParams{
		Endpoint: "http://localhost:8080",
		Bucket:   "test-bucket",
		Key:      "test-key.txt",
	}

	_, err := GeneratePresignedURL(params)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "access key credentials are required")
}

func TestGeneratePresignedURL_ExcessiveExpiration(t *testing.T) {
	params := PresignedURLParams{
		Endpoint:        "http://localhost:8080",
		Bucket:          "test-bucket",
		Key:             "test-key.txt",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		ExpiresIn:       604801, // More than 7 days
	}

	_, err := GeneratePresignedURL(params)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "expiration time cannot exceed")
}

func TestGeneratePresignedURL_DefaultExpiration(t *testing.T) {
	params := PresignedURLParams{
		Endpoint:        "http://localhost:8080",
		Bucket:          "test-bucket",
		Key:             "test-key.txt",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}

	url, err := GeneratePresignedURL(params)
	require.NoError(t, err)
	assert.Contains(t, url, "X-Amz-Expires=3600")
}

func TestGeneratePresignedURL_DefaultMethod(t *testing.T) {
	params := PresignedURLParams{
		Endpoint:        "http://localhost:8080",
		Bucket:          "test-bucket",
		Key:             "test-key.txt",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		ExpiresIn:       3600,
	}

	url, err := GeneratePresignedURL(params)
	require.NoError(t, err)
	assert.NotEmpty(t, url)
}

func TestGeneratePresignedURL_PutMethod(t *testing.T) {
	params := PresignedURLParams{
		Endpoint:        "http://localhost:8080",
		Bucket:          "test-bucket",
		Key:             "test-key.txt",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		Method:          "PUT",
		ExpiresIn:       3600,
	}

	url, err := GeneratePresignedURL(params)
	require.NoError(t, err)
	assert.NotEmpty(t, url)
}

func TestGeneratePresignedURL_WithQueryParams(t *testing.T) {
	params := PresignedURLParams{
		Endpoint:        "http://localhost:8080",
		Bucket:          "test-bucket",
		Key:             "test-key.txt",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		Method:          "GET",
		ExpiresIn:       3600,
		QueryParams: map[string]string{
			"response-content-type": "application/json",
		},
	}

	url, err := GeneratePresignedURL(params)
	require.NoError(t, err)
	assert.Contains(t, url, "response-content-type=")
}

func TestBuildCanonicalQueryString(t *testing.T) {
	params := map[string]string{
		"b": "value2",
		"a": "value1",
		"c": "value3",
	}

	result := buildCanonicalQueryString(params)

	// Should be alphabetically sorted
	assert.Equal(t, "a=value1&b=value2&c=value3", result)
}

func TestBuildCanonicalQueryString_EncodesSpacesAsPercent20(t *testing.T) {
	params := map[string]string{
		"response-content-disposition": "attachment; filename=\"my file.txt\"",
	}

	result := buildCanonicalQueryString(params)

	// AWS canonical form must use %20 for spaces (never '+')
	assert.Contains(t, result, "my%20file.txt")
	assert.NotContains(t, result, "+")
}

func TestExtractHost(t *testing.T) {
	tests := []struct {
		endpoint string
		expected string
	}{
		{"http://localhost:8080", "localhost:8080"},
		{"https://s3.amazonaws.com", "s3.amazonaws.com"},
		{"http://localhost:8080/", "localhost:8080"},
		{"localhost:8080", "localhost:8080"},
	}

	for _, tt := range tests {
		t.Run(tt.endpoint, func(t *testing.T) {
			result := extractHost(tt.endpoint)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestSha256Hash(t *testing.T) {
	data := []byte("test data")
	hash := sha256Hash(data)

	assert.NotEmpty(t, hash)
	assert.Len(t, hash, 64) // SHA256 produces 64 hex chars
}

func TestHmacSHA256(t *testing.T) {
	key := []byte("secret-key")
	data := []byte("test data")

	result := hmacSHA256(key, data)
	assert.NotEmpty(t, result)
	assert.Len(t, result, 32) // SHA256 produces 32 bytes
}

func TestGetSignatureKey(t *testing.T) {
	secretKey := "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	dateStamp := "20231201"
	region := "us-east-1"
	service := "s3"

	signingKey := getSignatureKey(secretKey, dateStamp, region, service)
	assert.NotEmpty(t, signingKey)
	assert.Len(t, signingKey, 32)
}
