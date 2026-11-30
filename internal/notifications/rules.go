package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/sirupsen/logrus"
)

// The kinds of target S3 keeps a rule as.
const (
	topic = iota
	queue
	lambda
)

// RulesOf is a bucket's notification configuration as the console's rules:
// every target, of every kind.
func RulesOf(cfg *bucket.NotificationConfig) []NotificationRule {
	var rules []NotificationRule
	for _, t := range cfg.Targets() {
		rule := NotificationRule{
			ID:            t.ID,
			Enabled:       !t.Disabled,
			WebhookURL:    t.Endpoint,
			CustomHeaders: t.Headers,
		}
		for _, e := range t.Events {
			rule.Events = append(rule.Events, EventType(e))
		}
		if t.Filter != nil {
			rule.FilterPrefix, rule.FilterSuffix = t.Filter.Prefix, t.Filter.Suffix
		}
		rules = append(rules, rule)
	}
	return rules
}

// ConfigOf is the configuration the console's rules set over stored: each
// rule a target of the kind it is stored as, a new one a topic. A rule needs
// an ID of its own, a webhook events may be sent to, and an event.
func ConfigOf(rules []NotificationRule, stored *bucket.NotificationConfig) (*bucket.NotificationConfig, error) {
	kinds := map[string]int{}
	if stored != nil {
		for kind, targets := range [][]bucket.NotificationTarget{stored.TopicConfigurations, stored.QueueConfigurations, stored.LambdaConfigurations} {
			for _, t := range targets {
				kinds[t.ID] = kind
			}
		}
	}
	cfg := &bucket.NotificationConfig{}
	seen := map[string]bool{}
	for i, rule := range rules {
		if err := ruleRefusal(rule, seen); err != nil {
			return nil, fmt.Errorf("rule %d: %w", i, err)
		}
		target := targetOf(rule)
		switch kinds[rule.ID] {
		case queue:
			cfg.QueueConfigurations = append(cfg.QueueConfigurations, target)
		case lambda:
			cfg.LambdaConfigurations = append(cfg.LambdaConfigurations, target)
		default:
			cfg.TopicConfigurations = append(cfg.TopicConfigurations, target)
		}
	}
	return cfg, nil
}

// ruleRefusal is why a rule cannot be a target, nil when nothing.
func ruleRefusal(rule NotificationRule, seen map[string]bool) error {
	switch {
	case rule.ID == "":
		return errors.New("ID is required")
	case seen[rule.ID]:
		return fmt.Errorf("ID %q is taken by another rule", rule.ID)
	case len(rule.Events) == 0:
		return errors.New("at least one event is required")
	}
	seen[rule.ID] = true
	return bucket.ValidateNotificationEndpoint(rule.WebhookURL)
}

func targetOf(rule NotificationRule) bucket.NotificationTarget {
	target := bucket.NotificationTarget{
		ID:       rule.ID,
		Endpoint: rule.WebhookURL,
		Disabled: !rule.Enabled,
		Headers:  rule.CustomHeaders,
	}
	for _, e := range rule.Events {
		target.Events = append(target.Events, string(e))
	}
	if rule.FilterPrefix != "" || rule.FilterSuffix != "" {
		target.Filter = &bucket.NotificationFilter{Prefix: rule.FilterPrefix, Suffix: rule.FilterSuffix}
	}
	return target
}

// keptApart is the prefix the console kept a bucket's notifications under,
// apart from the bucket, before they were the bucket's own.
const keptApart = "notification:"

// Buckets are where a bucket's notifications are kept.
type Buckets interface {
	GetNotification(ctx context.Context, tenantID, bucketName string) (*bucket.NotificationConfig, error)
	SetNotification(ctx context.Context, tenantID, bucketName string, config *bucket.NotificationConfig) error
}

// MoveToBuckets makes the notifications the console kept apart their
// bucket's own, after the rules the bucket has; those of a bucket that is
// gone are dropped. Each is removed once moved, so a start moves it once.
func MoveToBuckets(ctx context.Context, kv metadata.RawKVStore, buckets Buckets) error {
	var keys []string
	if err := kv.RawScan(ctx, keptApart, "", func(key string, _ []byte) bool {
		keys = append(keys, key)
		return true
	}); err != nil {
		return fmt.Errorf("failed to read the notifications kept apart: %w", err)
	}
	for _, key := range keys {
		if err := moveToBucket(ctx, kv, buckets, key); err != nil {
			return err
		}
	}
	return nil
}

func moveToBucket(ctx context.Context, kv metadata.RawKVStore, buckets Buckets, key string) error {
	raw, err := kv.GetRaw(ctx, key)
	if err != nil {
		return fmt.Errorf("failed to read %s: %w", key, err)
	}
	var kept NotificationConfiguration
	if err := json.Unmarshal(raw, &kept); err != nil {
		logrus.WithError(err).WithField("key", key).Warn("Notifications kept apart could not be read: dropped")
		return kv.DeleteRaw(ctx, key)
	}
	tenantID, bucketName := kept.TenantID, kept.BucketName
	if bucketName == "" {
		tenantID, bucketName = splitBucketPath(strings.TrimPrefix(key, keptApart))
	}
	stored, err := buckets.GetNotification(ctx, tenantID, bucketName)
	switch {
	case errors.Is(err, bucket.ErrBucketNotFound):
		logrus.WithField("bucket", bucketName).Info("Notifications kept apart of a bucket that is gone: dropped")
		return kv.DeleteRaw(ctx, key)
	case err != nil:
		return fmt.Errorf("failed to read the notifications of %s: %w", bucketName, err)
	}
	if err := buckets.SetNotification(ctx, tenantID, bucketName, withRules(stored, kept.Rules)); err != nil {
		return fmt.Errorf("failed to move the notifications of %s: %w", bucketName, err)
	}
	logrus.WithFields(logrus.Fields{"bucket": bucketName, "tenant_id": tenantID, "rules": len(kept.Rules)}).
		Info("Notifications set in the console are the bucket's own")
	return kv.DeleteRaw(ctx, key)
}

// withRules is stored with the rules it does not have, by ID, as topics.
func withRules(stored *bucket.NotificationConfig, rules []NotificationRule) *bucket.NotificationConfig {
	cfg := &bucket.NotificationConfig{}
	if stored != nil {
		*cfg = *stored
	}
	have := map[string]bool{}
	for _, t := range cfg.Targets() {
		have[t.ID] = true
	}
	for _, rule := range rules {
		if rule.ID == "" || !have[rule.ID] {
			cfg.TopicConfigurations = append(cfg.TopicConfigurations, targetOf(rule))
		}
	}
	return cfg
}

// splitBucketPath is the tenant and the bucket of "tenant/bucket" or "bucket".
func splitBucketPath(path string) (tenantID, bucketName string) {
	if tenant, name, ok := strings.Cut(path, "/"); ok {
		return tenant, name
	}
	return "", path
}
