import { describe, it, expect, vi, beforeEach } from 'vitest';
import { screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { render } from '@/test/utils/test-utils';
import LoggingTargets from '@/pages/settings/LoggingTargets';
import { APIClient } from '@/lib/api';
import type { LoggingTarget } from '@/types';

vi.mock('@/lib/api', () => ({
  APIClient: {
    listLoggingTargets: vi.fn(),
    createLoggingTarget: vi.fn(),
    updateLoggingTarget: vi.fn(),
    deleteLoggingTarget: vi.fn(),
    testLoggingTarget: vi.fn(),
    testLoggingTargetConfig: vi.fn(),
  },
}));

// A syslog target over TLS whose client key is stored: the server shows it masked.
const siem: LoggingTarget = {
  id: 't1', name: 'siem', type: 'syslog', enabled: true, protocol: 'tcp+tls', host: 'siem.local', port: 6514,
  tag: 'maxiofs', format: 'rfc5424', tls_enabled: true, tls_cert: 'CERT', tls_key: '••••••••', tls_ca: '',
  tls_skip_verify: false, filter_level: 'info', auth_token: '', url: '', batch_size: 100, flush_interval: 10,
  created_at: '', updated_at: '',
};

type User = ReturnType<typeof userEvent.setup>;

async function editSiem(user: User) {
  render(<LoggingTargets />);
  await user.click(await screen.findByTitle('Edit target'));
}

async function save(user: User): Promise<Partial<LoggingTarget>> {
  await user.click(screen.getByRole('button', { name: 'Update' }));
  await waitFor(() => expect(APIClient.updateLoggingTarget).toHaveBeenCalledTimes(1));
  return vi.mocked(APIClient.updateLoggingTarget).mock.calls[0][1];
}

// The confirmation opens over the target's form: the last dialog.
function confirmation() {
  const dialogs = screen.getAllByRole('dialog');
  return within(dialogs[dialogs.length - 1]);
}

describe('Logging targets: a stored client key', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(APIClient.listLoggingTargets).mockResolvedValue({ targets: [siem], active_count: 1 } as never);
    vi.mocked(APIClient.updateLoggingTarget).mockResolvedValue({} as never);
  });

  it('is shown as stored and kept when the target is saved', async () => {
    const user = userEvent.setup();
    await editSiem(user);
    expect(screen.getByPlaceholderText(/A key is stored/)).toHaveValue('');

    const sent = await save(user);
    expect(sent.tls_key).toBe('••••••••');
    expect(sent.clear_tls_key).toBeFalsy();
  });

  it('is removed on save only after the warning that it cannot be recovered', async () => {
    const user = userEvent.setup();
    await editSiem(user);

    await user.click(screen.getByRole('button', { name: 'Remove key' }));
    expect(confirmation().getByText(/cannot be recovered/)).toBeInTheDocument();
    await user.click(confirmation().getByRole('button', { name: 'Cancel' }));
    expect(screen.getByPlaceholderText(/A key is stored/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Remove key' }));
    await user.keyboard('{Escape}');
    expect(screen.getAllByRole('dialog')).toHaveLength(1);
    expect(screen.getByPlaceholderText(/A key is stored/)).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: 'Remove key' }));
    await user.click(confirmation().getByRole('button', { name: 'Remove key' }));
    expect(screen.getByText('The key will be deleted when you save.')).toBeInTheDocument();
    expect(screen.getByRole('dialog')).toBeInTheDocument();

    const sent = await save(user);
    expect(sent.clear_tls_key).toBe(true);
    expect(sent.tls_key).toBe('');
  });

  it('is kept when the removal is undone before saving', async () => {
    const user = userEvent.setup();
    await editSiem(user);
    await user.click(screen.getByRole('button', { name: 'Remove key' }));
    await user.click(confirmation().getByRole('button', { name: 'Remove key' }));
    await user.click(screen.getByRole('button', { name: 'Keep it' }));

    const sent = await save(user);
    expect(sent.clear_tls_key).toBeFalsy();
    expect(sent.tls_key).toBe('••••••••');
  });

  it('stays stored when a new key typed over it is erased', async () => {
    const user = userEvent.setup();
    await editSiem(user);
    const field = screen.getByPlaceholderText(/A key is stored/);
    await user.type(field, 'NEW');
    await user.clear(field);

    const sent = await save(user);
    expect(sent.tls_key).toBe('••••••••');
  });
});
