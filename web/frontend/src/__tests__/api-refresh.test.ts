import axios from 'axios';
import { afterEach, describe, expect, it, vi } from 'vitest';

function token(expiresIn: number): string {
  const encode = (value: object) =>
    btoa(JSON.stringify(value)).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '');
  return `${encode({ alg: 'HS256', typ: 'JWT' })}.${encode({ exp: Math.floor(Date.now() / 1000) + expiresIn })}.sig`;
}

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe('Session renewal', () => {
  // Each renewal of an identity provider's session asks the provider; one that
  // rotates refresh tokens refuses a second use of one.
  it('sends one renewal at a time', async () => {
    vi.useFakeTimers();
    // What an earlier console left in its storage.
    localStorage.setItem('auth_token', token(60));
    localStorage.setItem('refresh_token', 'refresh-1');
    let answer: (value: unknown) => void = () => {};
    const post = vi.spyOn(axios, 'post')
      .mockResolvedValueOnce({ data: { success: true, data: { access_token: token(60) } } })
      .mockImplementation(() => new Promise((resolve) => { answer = resolve; }));

    const { apiClient, APIClient } = await import('@/lib/api');
    expect(localStorage.getItem('auth_token')).toBeNull();
    expect(localStorage.getItem('refresh_token')).toBeNull();

    expect(await APIClient.restoreSession()).toBe(true);
    expect(post).toHaveBeenNthCalledWith(1, expect.stringContaining('/auth/refresh'), { refresh_token: 'refresh-1' },
      { headers: expect.objectContaining({ 'X-MaxIOFS-Session-Cookie': '1' }) });

    apiClient.defaults.adapter = async (config) => ({ data: {}, status: 200, statusText: 'OK', headers: {}, config });
    await apiClient.get('/buckets');
    expect(post).toHaveBeenCalledTimes(2);
    expect(post).toHaveBeenNthCalledWith(2, expect.stringContaining('/auth/refresh'), {},
      { headers: expect.objectContaining({ 'X-MaxIOFS-Session-Cookie': '1' }) });

    await vi.advanceTimersByTimeAsync(10_000);
    expect(post).toHaveBeenCalledTimes(2);

    answer({ data: { success: true, data: { access_token: token(900) } } });
    await vi.advanceTimersByTimeAsync(60_000);
    expect(post).toHaveBeenCalledTimes(2);
    expect(localStorage.getItem('auth_token')).toBeNull();
  });
});

describe('Restoring the session on load', () => {
  it('waits out a node that does not answer, and ends only when the server says so', async () => {
    vi.useFakeTimers();
    vi.resetModules();
    const unavailable = Object.assign(new Error('503'), { response: { status: 503 } });
    const post = vi.spyOn(axios, 'post')
      .mockRejectedValueOnce(unavailable)
      .mockResolvedValueOnce({ data: { success: true, data: { access_token: token(900) } } });
    const { APIClient } = await import('@/lib/api');

    const restored = APIClient.restoreSession();
    await vi.advanceTimersByTimeAsync(1000);
    expect(await restored).toBe(true);
    expect(post).toHaveBeenCalledTimes(2);

    vi.resetModules();
    post.mockReset().mockRejectedValue(Object.assign(new Error('401'), { response: { status: 401 } }));
    const fresh = await import('@/lib/api');
    expect(await fresh.APIClient.restoreSession()).toBe(false);
    expect(post).toHaveBeenCalledTimes(1);
  });
});
