// What the audit log records, as the page filters and labels it.

// The event types the server records, in the order the filter lists them.
export const EVENT_TYPES = [
  'login_success', 'login_failed', 'logout', 'user_created', 'user_deleted', 'user_updated',
  'bucket_created', 'bucket_deleted', 'access_key_created', 'access_key_deleted',
  'tenant_created', 'tenant_deleted', 'tenant_updated', 'password_changed', '2fa_enabled', '2fa_disabled',
  'role_created', 'role_updated', 'role_deleted', 'policy_created', 'policy_updated', 'policy_deleted',
  'permissions_changed', 'sts_session_issued', 'sts_session_revoked', 'sts_federation_exchange',
  'sts_federation_denied', 'user_blocked', 'user_unblocked', 'bucket_force_deleted', 'object_uploaded',
  'object_downloaded', 'object_deleted', 'object_shared', 'setting_updated', 'settings_bulk_updated',
  'data_integrity_check', 'data_corruption', 'disk_alert', 'cluster_node_alert',
];

// The kinds of resource an event is about, in the order the filter lists them.
export const RESOURCE_TYPES = [
  'user', 'bucket', 'access_key', 'tenant', 'system', 'role', 'policy', 'group', 'object',
  'sts_session', 'identity_provider', 'replication_rule', 'setting', 'settings',
];

// localeKey is the translation key of a type: access_key_created is accessKeyCreated.
export const localeKey = (type: string): string =>
  type.split('_').map((word, i) => (i === 0 ? word : word.charAt(0).toUpperCase() + word.slice(1))).join('');
