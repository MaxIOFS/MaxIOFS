// What the audit log records, as the page filters and labels it.

// The event types the server records, in the order the filter lists them.
export const EVENT_TYPES = [
  'login_success', 'login_failed', 'logout', 'user_created', 'user_deleted', 'user_updated',
  'bucket_created', 'bucket_deleted', 'access_key_created', 'access_key_deleted',
  'access_key_activated', 'access_key_deactivated',
  'tenant_created', 'tenant_deleted', 'tenant_updated', 'password_changed', '2fa_enabled', '2fa_disabled',
  'role_created', 'role_updated', 'role_deleted', 'policy_created', 'policy_updated', 'policy_deleted',
  'permissions_changed', 'sts_session_issued', 'sts_session_revoked', 'sts_federation_exchange',
  'sts_federation_denied', 'user_blocked', 'user_unblocked', 'bucket_force_deleted', 'object_uploaded',
  'object_downloaded', 'object_deleted', 'object_shared', 'setting_updated', 'settings_bulk_updated',
  'data_integrity_check', 'data_corruption', 'disk_alert', 'cluster_node_alert',
  'bucket_owner_changed', 'bucket_policy_changed', 'bucket_acl_changed', 'bucket_versioning_changed',
  'bucket_object_lock_changed', 'bucket_encryption_changed', 'bucket_public_access_block_changed',
  'bucket_ownership_controls_changed', 'bucket_lifecycle_changed', 'bucket_cors_changed', 'bucket_website_changed',
  'bucket_quota_changed', 'bucket_tagging_changed', 'bucket_logging_changed', 'bucket_notification_changed',
  'bucket_inventory_changed', 'object_acl_changed', 'object_legal_hold_changed', 'object_share_deleted',
  'group_created', 'group_updated', 'group_deleted', 'identity_provider_created', 'identity_provider_updated',
  'identity_provider_deleted', 'group_mapping_created', 'group_mapping_updated', 'group_mapping_deleted',
  'cluster_changed', 'cluster_node_added', 'cluster_node_updated', 'cluster_node_removed', 'encryption_key_rotated',
  'recovery_bundle_downloaded',
  'replication.rule.created', 'replication.rule.updated', 'replication.rule.deleted',
];

// The kinds of resource an event is about, in the order the filter lists them.
export const RESOURCE_TYPES = [
  'user', 'bucket', 'access_key', 'tenant', 'system', 'role', 'policy', 'group', 'object',
  'sts_session', 'identity_provider', 'replication_rule', 'setting', 'settings',
];

// localeKey is the translation key of a type: access_key_created is accessKeyCreated.
export const localeKey = (type: string): string =>
  type.split(/[_.]/).map((word, i) => (i === 0 ? word : word.charAt(0).toUpperCase() + word.slice(1))).join('');
