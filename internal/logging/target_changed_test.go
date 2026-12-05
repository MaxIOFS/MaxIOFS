package logging

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// A target is configured again when anything its output uses changes; its
// name, whether it is enabled and its times are not that.
func TestATargetIsReconfiguredWhenItsOutputChanges(t *testing.T) {
	base := TargetConfig{ID: "t", Name: "n", Type: "syslog", Enabled: true, Protocol: "tcp", Host: "a", Port: 514,
		Tag: "maxiofs", Format: "rfc3164", FilterLevel: "info", URL: "http://a", BatchSize: 10, FlushInterval: 5}
	for name, change := range map[string]func(*TargetConfig){
		"type": func(c *TargetConfig) { c.Type = "http" }, "protocol": func(c *TargetConfig) { c.Protocol = "udp" },
		"host": func(c *TargetConfig) { c.Host = "b" }, "port": func(c *TargetConfig) { c.Port = 515 },
		"tag": func(c *TargetConfig) { c.Tag = "x" }, "format": func(c *TargetConfig) { c.Format = "rfc5424" },
		"tls": func(c *TargetConfig) { c.TLSEnabled = true }, "cert": func(c *TargetConfig) { c.TLSCert = "c" },
		"key": func(c *TargetConfig) { c.TLSKey = "k" }, "ca": func(c *TargetConfig) { c.TLSCA = "ca" },
		"skip verify": func(c *TargetConfig) { c.TLSSkipVerify = true }, "level": func(c *TargetConfig) { c.FilterLevel = "debug" },
		"url": func(c *TargetConfig) { c.URL = "http://b" }, "token": func(c *TargetConfig) { c.AuthToken = "t" },
		"batch": func(c *TargetConfig) { c.BatchSize = 11 }, "flush": func(c *TargetConfig) { c.FlushInterval = 6 },
	} {
		changed := base
		change(&changed)
		assert.True(t, targetConfigChanged(&base, &changed), name)
	}
	same := base
	same.ID, same.Name, same.Enabled, same.CreatedAt, same.UpdatedAt = "u", "m", false, time.Now(), time.Now()
	assert.False(t, targetConfigChanged(&base, &same))
}
