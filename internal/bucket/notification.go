package bucket

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// blockedNotificationRanges are the networks a webhook may not reach: private,
// shared address space, and unique local addresses.
var blockedNotificationRanges = func() []*net.IPNet {
	var nets []*net.IPNet
	for _, cidr := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "fc00::/7"} {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			panic(err)
		}
		nets = append(nets, network)
	}
	return nets
}()

// BlockedNotificationIP reports whether a webhook may not reach ip: this
// machine, an unspecified, link-local or private address. Link-local holds the
// clouds' metadata services.
func BlockedNotificationIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	for _, network := range blockedNotificationRanges {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// ValidateNotificationEndpoint checks a webhook endpoint where it is set: an
// http or https URL whose host is not a blocked address. A name is resolved,
// and checked again, when an event is sent.
func ValidateNotificationEndpoint(rawURL string) error {
	if rawURL == "" {
		return fmt.Errorf("endpoint URL is required")
	}
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return fmt.Errorf("endpoint URL must start with http:// or https://")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid endpoint URL: %w", err)
	}
	host := strings.ToLower(parsed.Hostname())
	switch host {
	case "":
		return fmt.Errorf("endpoint URL missing host")
	case "localhost", "ip6-localhost", "ip6-loopback", "broadcasthost":
		return fmt.Errorf("endpoint URL target %q is not allowed", host)
	}
	if ip := net.ParseIP(host); ip != nil && BlockedNotificationIP(ip) {
		return fmt.Errorf("endpoint URL resolves to a blocked IP address: %s", ip)
	}
	return nil
}

// KeepSettingsOf gives the targets of c what S3 does not carry, from the
// stored targets of the same ID: whether a target is off, and its headers.
func (c *NotificationConfig) KeepSettingsOf(stored *NotificationConfig) {
	if stored == nil {
		return
	}
	kept := map[string]NotificationTarget{}
	for _, t := range stored.Targets() {
		if t.ID != "" {
			kept[t.ID] = t
		}
	}
	for _, targets := range [][]NotificationTarget{c.TopicConfigurations, c.QueueConfigurations, c.LambdaConfigurations} {
		for i := range targets {
			if old, ok := kept[targets[i].ID]; ok && targets[i].ID != "" {
				targets[i].Disabled, targets[i].Headers = old.Disabled, old.Headers
			}
		}
	}
}

// Targets is every target of the configuration, of every kind.
func (c *NotificationConfig) Targets() []NotificationTarget {
	if c == nil {
		return nil
	}
	targets := append([]NotificationTarget{}, c.TopicConfigurations...)
	targets = append(targets, c.QueueConfigurations...)
	return append(targets, c.LambdaConfigurations...)
}
