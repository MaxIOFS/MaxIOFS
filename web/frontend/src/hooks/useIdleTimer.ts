import { useEffect, useRef, useCallback } from 'react';

const LAST_ACTIVITY_KEY = 'last_activity';

// The last activity a browser that refuses storage could not keep.
let unsavedActivity = 0;

function saveActivity(at: number): void {
  try { localStorage.setItem(LAST_ACTIVITY_KEY, String(at)); } catch { unsavedActivity = at; }
}

interface UseIdleTimerOptions {
  timeout: number; // Timeout in milliseconds
  onIdle: () => void; // Callback when user becomes idle
  events?: string[]; // Events to track for activity
  isBlocked?: () => boolean; // If returns true, postpone logout instead of firing onIdle
}

/**
 * Hook to detect user inactivity and trigger a callback after a specified timeout.
 *
 * Last-activity timestamp is written to localStorage on every event so that
 * tab-close / page-reload are included in the inactivity window (the calling
 * code is responsible for checking the stored timestamp on mount).
 */
export function useIdleTimer({
  timeout,
  onIdle,
  events = ['mousedown', 'mousemove', 'keydown', 'scroll', 'touchstart', 'click'],
  isBlocked,
}: UseIdleTimerOptions) {
  const timeoutId = useRef<ReturnType<typeof setTimeout> | null>(null);
  // Keep latest callbacks in refs so setTimeout closures never go stale
  const onIdleRef = useRef(onIdle);
  const isBlockedRef = useRef(isBlocked);
  const resetTimerRef = useRef<() => void>(() => {});
  const lastPersistRef = useRef(0);

  useEffect(() => { onIdleRef.current = onIdle; }, [onIdle]);
  useEffect(() => { isBlockedRef.current = isBlocked; }, [isBlocked]);

  const resetTimer = useCallback(() => {
    if (timeoutId.current) {
      clearTimeout(timeoutId.current);
    }

    // Persist the timestamp so other tabs and page reloads know the user was
    // active. Throttled to once per second: this fires on every mousemove
    // (~60Hz) and localStorage writes are synchronous — a 1s-stale timestamp
    // is irrelevant against idle windows measured in minutes.
    const now = Date.now();
    if (now - lastPersistRef.current >= 1000) {
      lastPersistRef.current = now;
      saveActivity(now);
    }

    const check = () => {
      // An upload in progress counts as activity, every minute, for this tab and the others.
      if (isBlockedRef.current?.()) {
        saveActivity(Date.now());
        timeoutId.current = setTimeout(check, Math.min(timeout, 60_000));
        return;
      }
      // Going idle ends the session for every tab: activity in another one keeps it.
      const idleFor = Date.now() - getLastActivityTimestamp();
      if (idleFor >= timeout) {
        onIdleRef.current();
        return;
      }
      timeoutId.current = setTimeout(check, Math.min(timeout - idleFor, 60_000));
    };
    timeoutId.current = setTimeout(check, Math.min(timeout, 60_000));
  }, [timeout]);

  // Keep resetTimerRef in sync
  useEffect(() => { resetTimerRef.current = resetTimer; }, [resetTimer]);

  useEffect(() => {
    // Start the timer immediately
    resetTimer();

    events.forEach((event) => {
      window.addEventListener(event, resetTimer, { passive: true });
    });

    return () => {
      if (timeoutId.current) {
        clearTimeout(timeoutId.current);
      }
      events.forEach((event) => {
        window.removeEventListener(event, resetTimer);
      });
    };
  }, [resetTimer, events]);

  return { resetTimer };
}

/** Returns the timestamp of the last recorded user activity (ms since epoch), or 0 if unknown. */
export function getLastActivityTimestamp(): number {
  try {
    return Math.max(parseInt(localStorage.getItem(LAST_ACTIVITY_KEY) ?? '0', 10) || 0, unsavedActivity);
  } catch {
    return unsavedActivity;
  }
}

/** Clears the stored last-activity timestamp (call on logout). */
export function clearLastActivityTimestamp(): void {
  unsavedActivity = 0;
  try { localStorage.removeItem(LAST_ACTIVITY_KEY); } catch { /* ignore */ }
}
