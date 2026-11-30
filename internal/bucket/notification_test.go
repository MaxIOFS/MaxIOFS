package bucket

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A webhook endpoint is an http or https URL whose host is not this machine,
// a private or shared network, or a link-local address.
func TestANotificationEndpointIsCheckedWhereItIsSet(t *testing.T) {
	for _, ok := range []string{"https://hooks.example.test/in", "http://8.8.8.8:8080/x", "https://[2001:4860::8888]/"} {
		assert.NoError(t, ValidateNotificationEndpoint(ok), ok)
	}
	for _, refused := range []string{"", "ftp://hooks.example.test/", "https:///nohost", "http://localhost/x", "http://LocalHost/x",
		"http://127.0.0.1/", "http://10.1.2.3/", "http://172.20.0.1/", "http://192.168.1.1/", "http://100.64.0.1/",
		"http://169.254.169.254/latest", "http://0.0.0.0/", "http://[::1]/", "http://[fd00::1]/", "http://[fe80::1]/"} {
		assert.Error(t, ValidateNotificationEndpoint(refused), refused)
	}
	assert.False(t, BlockedNotificationIP(net.ParseIP("172.32.0.1")), "outside 172.16/12")
	assert.True(t, BlockedNotificationIP(net.ParseIP("100.100.100.200")), "shared address space: overlays, some clouds' metadata")
	assert.False(t, BlockedNotificationIP(net.ParseIP("100.128.0.1")), "the address after 100.64/10")
	assert.False(t, BlockedNotificationIP(net.ParseIP("100.63.255.255")), "the address before it")
}

// What S3 does not carry, a target's state and headers, stays with its ID
// when S3 sets the configuration again; a new target has none.
func TestNotificationSettingsS3DoesNotCarryStayByID(t *testing.T) {
	stored := &NotificationConfig{QueueConfigurations: []NotificationTarget{
		{ID: "a", Endpoint: "https://a.example.test/", Disabled: true, Headers: map[string]string{"X-Token": "t"}}}}
	sent := &NotificationConfig{
		TopicConfigurations: []NotificationTarget{{ID: "a", Endpoint: "https://a.example.test/"}},
		QueueConfigurations: []NotificationTarget{{ID: "b", Endpoint: "https://b.example.test/"}, {Endpoint: "https://c.example.test/"}},
	}
	sent.KeepSettingsOf(stored)
	assert.True(t, sent.TopicConfigurations[0].Disabled, "by ID, whatever its kind now")
	assert.Equal(t, map[string]string{"X-Token": "t"}, sent.TopicConfigurations[0].Headers)
	assert.False(t, sent.QueueConfigurations[0].Disabled, "a new target")
	assert.Nil(t, sent.QueueConfigurations[1].Headers, "a target without an ID")
	assert.Len(t, sent.Targets(), 3)
	sent.KeepSettingsOf(nil)
	assert.True(t, sent.TopicConfigurations[0].Disabled, "nothing stored changes nothing")
}
