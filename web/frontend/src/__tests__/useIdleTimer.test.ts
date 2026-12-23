import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { useIdleTimer } from '@/hooks/useIdleTimer';

describe('useIdleTimer', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    localStorage.clear();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it('does not treat background token refresh events as user activity', () => {
    const onIdle = vi.fn();

    renderHook(() => useIdleTimer({
      timeout: 1000,
      onIdle,
      events: ['click'],
    }));

    act(() => {
      vi.advanceTimersByTime(900);
      window.dispatchEvent(new CustomEvent('session-keep-alive'));
      vi.advanceTimersByTime(100);
    });

    expect(onIdle).toHaveBeenCalledTimes(1);
  });

  it('resets the inactivity timer on real browser activity', () => {
    const onIdle = vi.fn();

    renderHook(() => useIdleTimer({
      timeout: 1000,
      onIdle,
      events: ['click'],
    }));

    act(() => {
      vi.advanceTimersByTime(900);
      window.dispatchEvent(new Event('click'));
      vi.advanceTimersByTime(100);
    });

    expect(onIdle).not.toHaveBeenCalled();

    act(() => {
      vi.advanceTimersByTime(900);
    });

    expect(onIdle).toHaveBeenCalledTimes(1);
  });

  // Going idle ends the session on the server, for every tab: a tab left in the background must not.
  it('does not go idle while the user is active in another tab', () => {
    const onIdle = vi.fn();
    renderHook(() => useIdleTimer({ timeout: 1000, onIdle, events: ['click'] }));

    act(() => {
      vi.advanceTimersByTime(900);
      localStorage.setItem('last_activity', String(Date.now()));
      vi.advanceTimersByTime(100);
    });
    expect(onIdle).not.toHaveBeenCalled();

    act(() => {
      vi.advanceTimersByTime(899);
    });
    expect(onIdle).not.toHaveBeenCalled();

    act(() => {
      vi.advanceTimersByTime(1);
    });
    expect(onIdle).toHaveBeenCalledTimes(1);
  });

  it.each([['setItem'], ['getItem', 'setItem']] as const)('counts the activity of a browser whose storage refuses %s %s', (...refused) => {
    const spies = refused.map((method) => vi.spyOn(localStorage, method).mockImplementation(() => { throw new Error('denied'); }));
    const onIdle = vi.fn();
    renderHook(() => useIdleTimer({ timeout: 15 * 60_000, onIdle, events: ['click'] }));

    act(() => { vi.advanceTimersByTime(14 * 60_000); });
    expect(onIdle).not.toHaveBeenCalled();
    act(() => {
      window.dispatchEvent(new Event('click'));
      vi.advanceTimersByTime(14 * 60_000);
    });
    expect(onIdle).not.toHaveBeenCalled();
    act(() => { vi.advanceTimersByTime(60_000); });
    expect(onIdle).toHaveBeenCalledTimes(1);
    spies.forEach((spy) => spy.mockRestore());
  });

  it('keeps the other tabs active during an upload', () => {
    const onIdle = vi.fn();
    renderHook(() => useIdleTimer({ timeout: 15 * 60_000, onIdle, events: ['click'], isBlocked: () => true }));

    for (let minute = 1; minute <= 40; minute++) {
      act(() => {
        vi.advanceTimersByTime(60_000);
      });
      expect(Date.now() - Number(localStorage.getItem('last_activity'))).toBeLessThan(15 * 60_000 - 60_000);
    }
    expect(onIdle).not.toHaveBeenCalled();
  });
});
