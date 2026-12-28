import { act, fireEvent, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { render } from '@/test/utils/test-utils';
import AuditLogsPage from '@/pages/audit-logs';
import APIClient from '@/lib/api';

vi.mock('@/lib/api', () => {
  const client = { getAuditLogs: vi.fn() };
  return { default: client, APIClient: client };
});
vi.mock('@/hooks/useCurrentUser', () => ({ useCurrentUser: () => ({ isGlobalAdmin: true, isTenantAdmin: false }) }));

const getAuditLogs = vi.mocked(APIClient.getAuditLogs);

const answer = (...buckets: string[]) =>
  getAuditLogs.mockResolvedValue({
    logs: buckets.map((name, i) => ({
      id: i + 1, timestamp: 1, user_id: 'admin', username: 'admin', event_type: 'bucket_deleted',
      resource_type: 'bucket', resource_name: name, action: 'delete', status: 'success',
    })),
    total: buckets.length, page: 1, page_size: 50,
  } as never);

// The console's own client: what it fetched stays fresh for a minute.
const page = (client: QueryClient) =>
  render(<QueryClientProvider client={client}><AuditLogsPage /></QueryClientProvider>);

describe('Audit logs', () => {
  let client: QueryClient;
  beforeEach(() => {
    client = new QueryClient({ defaultOptions: { queries: { staleTime: 60_000, retry: false } } });
    answer('first');
  });
  afterEach(() => { vi.useRealTimers(); client.clear(); });

  it('shows what happened since the page was last open', async () => {
    const { unmount } = page(client);
    await screen.findByText('first');
    unmount();
    answer('second', 'first');
    page(client);
    expect(await screen.findByText('second')).toBeInTheDocument();
  });

  it('shows what happens while it is open', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    page(client);
    await screen.findByText('first');
    answer('second', 'first');
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    expect(await screen.findByText('second')).toBeInTheDocument();
  });

  it('asks a time range up to now, not up to when it was chosen', async () => {
    page(client);
    await screen.findByText('first');
    fireEvent.click(screen.getByRole('button', { name: /last7Days|last 7 days/i }));
    await waitFor(() => expect(getAuditLogs.mock.lastCall?.[0]?.startDate).toBeTruthy());
    expect(getAuditLogs.mock.lastCall?.[0]?.endDate).toBeUndefined();
  });
});
