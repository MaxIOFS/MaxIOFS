import { useState, useEffect, useCallback } from 'react';
import { getBasePath } from '@/lib/basePath';
import APIClient, { decodeJWTPayload } from '@/lib/api';

export interface Notification {
  id: string;
  type: string;
  message: string;
  data: {
    userId?: string;
    username?: string;
    tenantId?: string;
    nodeId?: string;
    nodeName?: string;
    bucket?: string;
  };
  timestamp: number;
  tenantId?: string;
  read: boolean;
}

function notificationFamily(type: string): string {
  if (type === 'disk_warning' || type === 'disk_critical') return 'disk';
  if (type === 'quota_warning' || type === 'quota_critical') return 'quota';
  if (type === 'bucket_quota_warning' || type === 'bucket_quota_critical') return 'bucket_quota';
  if (type === 'cluster_node_warning' || type === 'cluster_node_critical') return 'cluster_node';
  return type;
}

function notificationIdentity(notification: Notification): string {
  const data = notification.data || {};
  const scope = data.nodeId || data.bucket || data.tenantId || notification.tenantId || data.userId || '';
  return `${notificationFamily(notification.type)}:${scope}`;
}

export function useNotifications(enabled = true) {
  const [notifications, setNotifications] = useState<Notification[]>([]);
  const [connected, setConnected] = useState(false);
  const [token, setToken] = useState<string | null>(null);

  // Check for token changes periodically
  useEffect(() => {
    const checkToken = () => {
      setToken(APIClient.getToken());
    };

    // Check immediately
    checkToken();

    // Check every second for token changes (after login)
    const interval = setInterval(checkToken, 1000);

    return () => clearInterval(interval);
  }, []);

  useEffect(() => {
    // Load notifications from localStorage, but only for the current session.
    // If the session changed (new login), discard stale notifications from a
    // previous session or installation to avoid showing outdated alerts.
    const claims = token ? decodeJWTPayload(token) : null;
    const session: string | null = claims?.sess || claims?.sub || null;
    if (session && localStorage.getItem('notifications_session') !== session) {
      localStorage.removeItem('notifications');
      localStorage.setItem('notifications_session', session);
      setNotifications([]);
    } else {
      const stored = localStorage.getItem('notifications');
      if (stored) {
        try {
          const parsed = JSON.parse(stored);
          setNotifications(parsed);
        } catch {
          // Ignore parse errors
        }
      }
    }

    // Skip SSE connection for non-admin users
    if (!enabled) {
      return;
    }

    // Get auth token
    if (!token) {
      return;
    }

    let aborted = false;
    const controller = new AbortController();

    // Connect to SSE endpoint using fetch (supports Authorization header).
    // Returns true when the connection was established (even if the stream
    // ended later) so the reconnect loop can reset its backoff.
    const connectSSE = async (): Promise<boolean> => {
      try {
        const baseURL = `${getBasePath()}/api/v1`;
        const url = `${baseURL}/notifications/stream`;
        const response = await fetch(url, {
          headers: {
            'Authorization': `Bearer ${token}`,
            'Accept': 'text/event-stream',
          },
          signal: controller.signal,
        });

        if (!response.ok) {
          throw new Error(`SSE connection failed: ${response.status}`);
        }

        setConnected(true);

        const reader = response.body?.getReader();
        const decoder = new TextDecoder();

        if (!reader) {
          throw new Error('No reader available');
        }

        // Read stream - accumulate buffer for incomplete messages
        let buffer = '';
        while (!aborted) {
          const { done, value } = await reader.read();

          if (done) {
            break;
          }

          // Decode chunk and add to buffer
          const chunk = decoder.decode(value, { stream: true });
          buffer += chunk;

          // Process complete messages (separated by double newline)
          const messages = buffer.split('\n\n');

          // Keep last incomplete message in buffer
          buffer = messages.pop() || '';

          for (const message of messages) {
            if (!message.trim()) continue;

            const lines = message.split('\n');
            for (const line of lines) {
              if (line.startsWith('data: ')) {
                const data = line.substring(6).trim();
                try {
                  const parsed = JSON.parse(data);

                  // Skip connection message
                  if (parsed.type === 'connected') {
                    continue;
                  }

                  // Condition resolved: remove matching notifications from state
                  if (parsed.type === 'disk_resolved') {
                    setNotifications((prev) => {
                      const updated = prev.filter(
                        (n) => n.type !== 'disk_warning' && n.type !== 'disk_critical'
                      );
                      localStorage.setItem('notifications', JSON.stringify(updated));
                      return updated;
                    });
                    continue;
                  }

                  if (parsed.type === 'quota_resolved') {
                    const resolvedTenantId = parsed.data?.tenantId;
                    setNotifications((prev) => {
                      const updated = prev.filter((n) => {
                        if (n.type !== 'quota_warning' && n.type !== 'quota_critical') return true;
                        if (resolvedTenantId && n.data?.tenantId !== resolvedTenantId) return true;
                        return false;
                      });
                      localStorage.setItem('notifications', JSON.stringify(updated));
                      return updated;
                    });
                    continue;
                  }

                  if (parsed.type === 'cluster_node_resolved') {
                    const resolvedNodeId = parsed.data?.nodeId;
                    setNotifications((prev) => {
                      const updated = prev.filter((n) => {
                        if (n.type !== 'cluster_node_warning' && n.type !== 'cluster_node_critical') return true;
                        if (resolvedNodeId && n.data?.nodeId !== resolvedNodeId) return true;
                        return false;
                      });
                      localStorage.setItem('notifications', JSON.stringify(updated));
                      return updated;
                    });
                    continue;
                  }

                  // Create notification with unique ID and read state
                  const notification: Notification = {
                    id: `${parsed.type}-${parsed.timestamp}`,
                    type: parsed.type,
                    message: parsed.message,
                    data: parsed.data || {},
                    timestamp: parsed.timestamp,
                    tenantId: parsed.tenantId,
                    read: false,
                  };

                  setNotifications((prev) => {
                    const identity = notificationIdentity(notification);
                    const updated = [
                      notification,
                      ...prev.filter((existing) => notificationIdentity(existing) !== identity),
                    ];
                    // Keep only last 3 notifications
                    const trimmed = updated.slice(0, 3);
                    // Save to localStorage
                    localStorage.setItem('notifications', JSON.stringify(trimmed));
                    return trimmed;
                  });
                } catch {
                  // Ignore parse errors
                }
              }
            }
          }
        }
        return true;
      } catch {
        if (!aborted) {
          setConnected(false);
        }
        return false;
      }
    };

    // Reconnect loop: a dropped stream (server restart, proxy idle timeout,
    // network blip) must not silently end alert delivery for the rest of the
    // session. Exponential backoff on consecutive failures (1s → 30s max);
    // a successful connection resets the backoff so post-drop reconnects are
    // fast.
    (async () => {
      let failures = 0;
      while (!aborted) {
        const hadConnected = await connectSSE();
        if (aborted) break;
        setConnected(false);
        failures = hadConnected ? 0 : failures + 1;
        const delayMs = Math.min(30_000, 1000 * 2 ** failures);
        await new Promise((resolve) => setTimeout(resolve, delayMs));
      }
    })();

    return () => {
      aborted = true;
      controller.abort();
      setConnected(false);
    };
  }, [token, enabled]);

  const markAsRead = useCallback((notificationId: string) => {
    setNotifications((prev) => {
      const updated = prev.map((n) =>
        n.id === notificationId ? { ...n, read: true } : n
      );
      localStorage.setItem('notifications', JSON.stringify(updated));
      return updated;
    });
  }, []);

  const markAllAsRead = useCallback(() => {
    setNotifications((prev) => {
      const updated = prev.map((n) => ({ ...n, read: true }));
      localStorage.setItem('notifications', JSON.stringify(updated));
      return updated;
    });
  }, []);

  const clearNotification = useCallback((notificationId: string) => {
    setNotifications((prev) => {
      const updated = prev.filter((n) => n.id !== notificationId);
      localStorage.setItem('notifications', JSON.stringify(updated));
      return updated;
    });
  }, []);

  const unreadCount = notifications.filter((n) => !n.read).length;

  return {
    notifications,
    unreadCount,
    connected,
    markAsRead,
    markAllAsRead,
    clearNotification,
  };
}
