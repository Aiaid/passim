import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { AppImageUpdate, AppImageUpdatePolicy } from '@/lib/api-client';
import i18n from '@/lib/i18n';
import { AppDetailPage } from './app-detail-page';

const updatedAt = '2026-11-30T03:00:00Z';
const target = `tobyxdd/hysteria@sha256:${'a'.repeat(64)}`;
const nextTarget = `tobyxdd/hysteria@sha256:${'b'.repeat(64)}`;
const updatePath = '/api/apps/test-hy2/image-update';
const baseStatus: AppImageUpdate = {
  running_version: '2.6.0',
  running_image: 'tobyxdd/hysteria:v2.6.0',
  auto_install: true,
  window_hour_utc: 3,
  policy_explicit: false,
  status: 'idle',
  history: [],
};
const available: AppImageUpdate = {
  ...baseStatus,
  target_version: '2.7.0',
  target_image: target,
  last_checked: updatedAt,
  status: 'available',
};

vi.mock('@/hooks/use-event-stream', () => ({
  useEventStream: () => ({
    apps: [{
      id: 'test-hy2', template: 'hysteria', settings: {}, status: 'running',
      container_id: 'fixture-container', deployed_at: updatedAt, updated_at: updatedAt,
    }],
    status: null,
    nodes: [],
  }),
}));

function mockUpdateApi(initial: AppImageUpdate, checked: AppImageUpdate = available) {
  const template = { name: 'hysteria', category: 'vpn', icon: '', description: { 'en-US': 'Hysteria' }, settings: [] };
  let status = initial;
  const install = vi.fn<(body: unknown) => Response>(() => {
    status = { ...status, status: 'queued' };
    return Response.json({ task_id: 'fixture-task' }, { status: 202 });
  });
  const savePolicy = vi.fn((payload: AppImageUpdatePolicy) => {
    status = { ...status, ...payload, policy_explicit: true };
    return Response.json(status);
  });
  const verifyRecovery = vi.fn(() => {
    status = { ...status, status: 'restored' };
    return Response.json(status);
  });
  const setStatus = (next: AppImageUpdate) => { status = next; };

  vi.stubGlobal('fetch', vi.fn(async (path: string, options?: RequestInit) => {
    switch (path) {
      case '/api/templates':
        return Response.json([template]);
      case '/api/templates/hysteria':
        return Response.json(template);
      case updatePath:
        return Response.json(status);
      case `${updatePath}/check`:
        expect(options?.method).toBe('POST');
        status = checked;
        return Response.json(status);
      case `${updatePath}/install`:
        expect(options?.method).toBe('POST');
        return install(JSON.parse(String(options?.body)));
      case `${updatePath}/policy`:
        expect(options?.method).toBe('PUT');
        return savePolicy(JSON.parse(String(options?.body)));
      case `${updatePath}/verify-recovery`:
        expect(options?.method).toBe('POST');
        expect(options?.body).toBeUndefined();
        return verifyRecovery();
      default:
        throw new Error(`Unexpected fixture request ${path}`);
    }
  }));

  return { install, savePolicy, setStatus, verifyRecovery };
}

async function openSettings() {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const user = userEvent.setup();
  render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={['/apps/hysteria/local']}>
        <Routes>
          <Route path="/apps/:template/:nodeId" element={<AppDetailPage />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  await user.click(screen.getByRole('tab', { name: 'Settings' }));
  await screen.findByText('Running version and image');
  return { queryClient, user };
}

describe('Hysteria 2 image settings', () => {
  beforeEach(async () => {
    await i18n.changeLanguage('en-US');
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('checks and queues the confirmed pinned image from the instance settings', async () => {
    const { install } = mockUpdateApi(baseStatus);
    const { user } = await openSettings();
    expect(screen.getByText('tobyxdd/hysteria:v2.6.0')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Install update' })).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Check for updates' }));
    await screen.findByText('Update available');
    await user.click(screen.getByRole('button', { name: 'Install update' }));
    const dialog = await screen.findByRole('alertdialog', { name: /2\.7\.0/ });
    expect(within(dialog).getByText(target)).toBeInTheDocument();
    expect(install).not.toHaveBeenCalled();
    await user.click(within(dialog).getByRole('button', { name: 'Install update' }));
    await screen.findByText('Update queued');
    expect(install).toHaveBeenCalledExactlyOnceWith({ digest: target });
    expect(screen.getByRole('button', { name: 'Check for updates' })).toBeDisabled();
    expect(screen.queryByRole('button', { name: 'Install update' })).not.toBeInTheDocument();
  });

  it('keeps install unavailable when the release check reports no change', async () => {
    mockUpdateApi(baseStatus, { ...available, status: 'current' });
    const { user } = await openSettings();
    await user.click(screen.getByRole('button', { name: 'Check for updates' }));
    await screen.findByText('No update needed');
    expect(screen.queryByRole('button', { name: 'Install update' })).not.toBeInTheDocument();
  });

  it('shows a deferred automatic update and allows a fresh check', async () => {
    mockUpdateApi({
      ...available, status: 'deferred', detail: 'The maintenance window closed before switching.', history: [{
        id: 'deferred-attempt', status: 'deferred', version: '2.7.0', created_at: updatedAt,
      }],
    });
    const { user } = await openSettings();
    expect(screen.getByRole('status')).toHaveTextContent('Automatic update deferred');
    expect(screen.getByRole('status')).toHaveTextContent('The maintenance window closed before switching.');
    expect(screen.getByRole('list')).toHaveTextContent('Automatic update deferred 2.7.0');
    await user.click(screen.getByRole('button', { name: 'Check for updates' }));
    await screen.findByText('Update available');
  });

  it('blocks confirmation if another check changes the pinned image', async () => {
    const { install } = mockUpdateApi(available);
    const { queryClient, user } = await openSettings();
    await user.click(screen.getByRole('button', { name: 'Install update' }));
    const dialog = screen.getByRole('alertdialog');
    act(() => {
      queryClient.setQueryData(['app-image-update', 'test-hy2'], {
        ...available, target_version: '2.8.0', target_image: nextTarget,
      });
    });
    await within(dialog).findByText(/checked release or update status changed/);
    expect(within(dialog).getByRole('button', { name: 'Install update' })).toBeDisabled();
    expect(within(dialog).getByText(target)).toBeInTheDocument();
    expect(install).not.toHaveBeenCalled();
  });

  it.each([
    ['restored', 'Previous image restored and verified'],
    ['rollback_failed', 'Rollback failed'],
  ] as const)('polls through rollback and records %s', async (status, label) => {
    const { setStatus } = mockUpdateApi({ ...available, status: 'rolling_back' });
    await openSettings();
    expect(screen.getByText('Restoring and checking the previous image')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Check for updates' })).toBeDisabled();
    setStatus({
      ...available, status, history: [{
        id: 'fixture-attempt', status, version: '2.7.0', image: target, created_at: updatedAt,
      }],
    });
    await within(screen.getByRole('status')).findByText(label, {}, { timeout: 5_000 });
    expect(within(screen.getByRole('list')).getByText(`${label} 2.7.0`)).toBeInTheDocument();
  });

  it('displays the default automatic policy without installing on open or check', async () => {
    const { install, savePolicy } = mockUpdateApi(
      available,
      { ...available, target_version: '2.8.0', target_image: nextTarget },
    );
    const { user } = await openSettings();
    expect(screen.getByText(target)).toBeInTheDocument();
    expect(install).not.toHaveBeenCalled();
    expect(screen.getByRole('switch', { name: 'Install stable updates automatically' })).toBeChecked();
    expect(screen.getByRole('spinbutton', { name: 'Window start hour (UTC)' })).toHaveValue(3);
    expect(screen.getByText('Automatic installation is on from 03:00 to 04:00 UTC')).toBeInTheDocument();
    expect(screen.getByText('Default policy')).toBeInTheDocument();
    expect(screen.getByText(/requires an authenticated Hysteria client check over IPv4/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Check for updates' }));
    await screen.findByText(nextTarget);
    expect(screen.getByRole('button', { name: 'Install update' })).toBeEnabled();
    expect(install).not.toHaveBeenCalled();
    expect(savePolicy).not.toHaveBeenCalled();
  });

  it('persists an opt-out without changing the saved hour', async () => {
    const { install, savePolicy } = mockUpdateApi(available);
    const { queryClient, user } = await openSettings();
    const toggle = screen.getByRole('switch', { name: 'Install stable updates automatically' });
    const save = screen.getByRole('button', { name: 'Save update policy' });
    expect(save).toBeDisabled();
    await user.click(toggle);
    expect(savePolicy).not.toHaveBeenCalled();
    expect(screen.getByText('Automatic installation is on from 03:00 to 04:00 UTC')).toBeInTheDocument();
    await user.click(save);
    await screen.findByText('Automatic installation is off');
    expect(savePolicy).toHaveBeenCalledExactlyOnceWith({ auto_install: false, window_hour_utc: 3 });
    await act(async () => queryClient.invalidateQueries({ queryKey: ['app-image-update', 'test-hy2'] }));
    expect(toggle).not.toBeChecked();
    expect(screen.getByText('Saved policy')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Install update' })).toBeEnabled();
    expect(install).not.toHaveBeenCalled();
  });

  it('keeps the saved window after the server rejects a UTC hour change', async () => {
    const { savePolicy } = mockUpdateApi(baseStatus);
    savePolicy.mockReturnValueOnce(Response.json({ error: 'Hysteria client probe unavailable' }, { status: 409 }));
    const { user } = await openSettings();
    const hour = screen.getByRole('spinbutton', { name: 'Window start hour (UTC)' });
    const save = screen.getByRole('button', { name: 'Save update policy' });
    await user.clear(hour);
    await user.type(hour, '24');
    expect(save).toBeDisabled();
    await user.clear(hour);
    await user.type(hour, '0');
    await user.click(save);
    expect(await screen.findByRole('alert')).toHaveTextContent('Hysteria client probe unavailable');
    expect(savePolicy).toHaveBeenCalledExactlyOnceWith({ auto_install: true, window_hour_utc: 0 });
    expect(hour).toHaveValue(3);
  });

  it('surfaces recovery IDs and can verify a manually restored original', async () => {
    const { verifyRecovery } = mockUpdateApi({
      ...available, status: 'manual_review', history: [{
        id: 'interrupted-attempt', status: 'manual_review', created_at: updatedAt,
        old_container: 'original-container-fixture', old_image: 'old-image-fixture', candidate: 'candidate-container-fixture',
      }],
    });
    const { user } = await openSettings();
    expect(screen.getByText('original-container-fixture')).toBeInTheDocument();
    expect(screen.getByText('old-image-fixture')).toBeInTheDocument();
    expect(screen.getByText('candidate-container-fixture')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Check for updates' })).toBeDisabled();
    await user.click(screen.getByRole('button', { name: 'Verify restored original' }));
    await screen.findByText('Previous image restored and verified');
    expect(verifyRecovery).toHaveBeenCalledOnce();
  });

  it('keeps a target discovered by polling available for manual installation', async () => {
    const { install, setStatus } = mockUpdateApi({ ...available, status: 'queued' });
    await openSettings();
    expect(screen.getByText('Update queued')).toBeInTheDocument();
    setStatus(available);
    await within(screen.getByRole('status')).findByText('Update available', {}, { timeout: 5_000 });
    expect(screen.getByRole('button', { name: 'Install update' })).toBeEnabled();
    expect(install).not.toHaveBeenCalled();
  });
});
