import { useAuthStore } from '@/stores/auth-store';

const BASE = '/api';

export class ApiError extends Error {
  status: number;
  tlsError?: boolean;
  /** Stable error identifier (e.g. "stack.build_not_supported") when the server returns one. */
  code?: string;
  constructor(status: number, message: string, code?: string) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
  }
}

export async function request<T>(path: string, options?: RequestInit): Promise<T> {
  const token = localStorage.getItem('auth-token');
  const headers: Record<string, string> = {
    ...((options?.headers as Record<string, string>) || {}),
  };

  if (token) {
    headers['Authorization'] = `Bearer ${token}`;
  }

  // Only set Content-Type for non-GET requests with body
  if (options?.body) {
    headers['Content-Type'] = 'application/json';
  }

  const res = await fetch(`${BASE}${path}`, {
    ...options,
    headers,
  });

  if (res.status === 401) {
    useAuthStore.getState().logout();
    throw new ApiError(401, 'Unauthorized');
  }

  if (!res.ok) {
    const err = await res.json().catch(() => ({ error: 'Unknown error' }));
    const message = err.message || err.error || 'Unknown error';
    const apiErr = new ApiError(res.status, message, err.code);
    if (err.tls_error) apiErr.tlsError = true;
    throw apiErr;
  }

  // Handle 204 No Content
  if (res.status === 204) {
    return undefined as T;
  }

  return res.json();
}

export const api = {
  // Auth - API Key
  login: (apiKey: string) =>
    request<{ token: string; expires_at: string }>('/auth/login', {
      method: 'POST',
      body: JSON.stringify({ api_key: apiKey }),
    }),

  refresh: (token: string) =>
    request<{ token: string; expires_at: string }>('/auth/refresh', {
      method: 'POST',
      body: JSON.stringify({ token }),
    }),

  // Auth - Passkey
  passkeyExists: () => request<{ exists: boolean }>('/auth/passkeys/exists'),
  passkeyBegin: () => request<PublicKeyCredentialRequestOptionsJSON>('/auth/passkey/begin', { method: 'POST' }),
  passkeyFinish: (credential: unknown) =>
    request<{ token: string; expires_at: string }>('/auth/passkey/finish', {
      method: 'POST',
      body: JSON.stringify(credential),
    }),
  passkeyRegister: () =>
    request<PublicKeyCredentialCreationOptionsJSON>('/auth/passkey/register', { method: 'POST' }),
  passkeyRegisterFinish: (credential: unknown) =>
    request<{ id: string; name: string }>('/auth/passkey/register/finish', {
      method: 'POST',
      body: JSON.stringify(credential),
    }),
  listPasskeys: () => request<{ id: string; name: string; created_at: string; last_used_at: string }[]>('/auth/passkeys'),
  deletePasskey: (id: string) => request<void>(`/auth/passkeys/${id}`, { method: 'DELETE' }),

  // Auth - Pairing
  createPairing: () =>
    request<{ token: string; name: string; expires_in: number }>('/auth/pairing', { method: 'POST' }),

  // Status
  getStatus: () => request<StatusResponse>('/status'),

  // Containers
  getContainers: () => request<Container[]>('/containers'),
  startContainer: (id: string) => request<void>(`/containers/${id}/start`, { method: 'POST' }),
  stopContainer: (id: string) => request<void>(`/containers/${id}/stop`, { method: 'POST' }),
  restartContainer: (id: string) => request<void>(`/containers/${id}/restart`, { method: 'POST' }),
  removeContainer: (id: string) => request<void>(`/containers/${id}`, { method: 'DELETE' }),
  getContainerLogs: (id: string) => request<{ logs: string }>(`/containers/${id}/logs`),

  // Remote node container operations
  nodeStartContainer: (nodeId: string, cid: string) =>
    request<void>(`/nodes/${nodeId}/containers/${cid}/start`, { method: 'POST' }),
  nodeStopContainer: (nodeId: string, cid: string) =>
    request<void>(`/nodes/${nodeId}/containers/${cid}/stop`, { method: 'POST' }),
  nodeRestartContainer: (nodeId: string, cid: string) =>
    request<void>(`/nodes/${nodeId}/containers/${cid}/restart`, { method: 'POST' }),
  nodeRemoveContainer: (nodeId: string, cid: string) =>
    request<void>(`/nodes/${nodeId}/containers/${cid}`, { method: 'DELETE' }),
  getNodeContainerLogs: (nodeId: string, cid: string) =>
    request<{ logs: string }>(`/nodes/${nodeId}/containers/${cid}/logs`),

  // Templates
  getTemplates: () => request<TemplateSummary[]>('/templates'),
  getTemplate: (name: string) => request<TemplateDetail>(`/templates/${name}`),

  // Apps
  deployApp: (template: string, settings: Record<string, unknown>) =>
    request<{ id: string; task_id?: string }>('/apps', {
      method: 'POST',
      body: JSON.stringify({ template, settings }),
    }),
  getApps: () => request<AppResponse[]>('/apps'),
  getApp: (id: string) => request<AppResponse>(`/apps/${id}`),
  updateApp: (id: string, settings: Record<string, unknown>) =>
    request<{ status: string; task_id?: string; settings?: Record<string, unknown> }>(`/apps/${id}`, { method: 'PATCH', body: JSON.stringify({ settings }) }),
  deleteApp: (id: string) => request<void>(`/apps/${id}`, { method: 'DELETE' }),
  getAppImageUpdate: (id: string, signal?: AbortSignal) =>
    request<AppImageUpdate>(`/apps/${id}/image-update`, { signal }),
  checkAppImageUpdate: (id: string) =>
    request<AppImageUpdate>(`/apps/${id}/image-update/check`, { method: 'POST' }),
  installAppImageUpdate: (id: string, digest: string) =>
    request<{ task_id: string }>(`/apps/${id}/image-update/install`, {
      method: 'POST',
      body: JSON.stringify({ digest }),
    }),
  setAppImageUpdatePolicy: (id: string, policy: AppImageUpdatePolicy) =>
    request<AppImageUpdate>(`/apps/${id}/image-update/policy`, {
      method: 'PUT',
      body: JSON.stringify(policy),
    }),
  verifyAppImageRecovery: (id: string) =>
    request<AppImageUpdate>(`/apps/${id}/image-update/verify-recovery`, { method: 'POST' }),
  getAppConfigs: (id: string) => request<string[]>(`/apps/${id}/configs`),
  getAppConfigFile: (id: string, filename: string) => request<{ content: string }>(`/apps/${id}/configs/${filename}`),
  getAppClientConfig: (id: string) => request<ClientConfigResponse>(`/apps/${id}/client-config`),
  createShare: (id: string, userIndex?: number) =>
    request<{ token: string; url: string }>(`/apps/${id}/share`, {
      method: 'POST',
      body: JSON.stringify({ user_index: userIndex ?? 0 }),
    }),
  revokeShare: (id: string, userIndex?: number) =>
    request<{ ok: boolean }>(`/apps/${id}/share${userIndex != null ? `?user_index=${userIndex}` : ''}`, { method: 'DELETE' }),

  // Public share (no auth)
  getShareConfig: (token: string) => request<ShareConfigResponse>(`/s/${token}`),
  getShareFileURL: (token: string, index: number) => `/api/s/${token}/file/${index}`,
  getShareRemoteFileURL: (token: string, index: number, nodeId: string, appId: string) =>
    `/api/s/${token}/file/${index}?node=${nodeId}&app=${appId}`,
  getShareZIPURL: (token: string) => `/api/s/${token}/zip`,

  // Tasks
  getTasks: () => request<Task[]>('/tasks'),
  getTask: (id: string) => request<Task>(`/tasks/${id}`),

  // Settings
  getSettings: () => request<{ node_name: string; advanced_mode: boolean }>('/settings'),
  updateSettings: (data: { node_name?: string; advanced_mode?: boolean }) =>
    request<{ ok: boolean }>('/settings', { method: 'PATCH', body: JSON.stringify(data) }),

  // Version & Update
  getVersion: () => request<VersionInfo>('/version'),
  checkUpdate: (opts?: { force?: boolean; prerelease?: boolean }) => {
    const params = new URLSearchParams();
    if (opts?.force) params.set('force', 'true');
    if (opts?.prerelease) params.set('prerelease', 'true');
    const qs = params.toString();
    return request<UpdateInfo>(`/version/check${qs ? `?${qs}` : ''}`);
  },
  performUpdate: (version: string) =>
    request<{ status: string; message: string }>('/update', {
      method: 'POST',
      body: JSON.stringify({ version }),
    }),

  // SSL
  getSSLStatus: () => request<SSLStatus>('/ssl/status'),
  renewSSL: () => request<{ message: string }>('/ssl/renew', { method: 'POST' }),

  // Speedtest / iperf
  getIperfStatus: () => request<{ status: string }>('/speedtest/iperf/status'),
  startIperf: () => request<{ status: string }>('/speedtest/iperf/start', { method: 'POST' }),
  stopIperf: () => request<{ status: string }>('/speedtest/iperf/stop', { method: 'POST' }),

  // Nodes
  getNodes: () => request<RemoteNode[]>('/nodes'),
  addNode: (data: { address: string; api_key: string; name?: string; skip_tls_verify?: boolean }) =>
    request<RemoteNode>('/nodes', { method: 'POST', body: JSON.stringify(data) }),
  removeNode: (id: string) => request<void>(`/nodes/${id}`, { method: 'DELETE' }),
  updateNode: (id: string, data: { name: string }) =>
    request<void>(`/nodes/${id}`, { method: 'PATCH', body: JSON.stringify(data) }),
  getNodeStatus: (id: string) => request<StatusResponse>(`/nodes/${id}/status`),
  getNodeContainers: (id: string) => request<Container[]>(`/nodes/${id}/containers`),
  getNodeApps: (id: string) => request<AppResponse[]>(`/nodes/${id}/apps`),
  getNodeAppClientConfig: (nodeId: string, appId: string) =>
    request<ClientConfigResponse>(`/nodes/${nodeId}/apps/${appId}/client-config`),
  deployNodeApp: (nodeId: string, data: { template: string; settings: Record<string, unknown> }) =>
    request<AppResponse>(`/nodes/${nodeId}/apps`, { method: 'POST', body: JSON.stringify(data) }),
  deleteNodeApp: (nodeId: string, appId: string) =>
    request<void>(`/nodes/${nodeId}/apps/${appId}`, { method: 'DELETE' }),
  batchDeploy: (data: { template: string; settings: Record<string, unknown>; targets: string[] }) =>
    request<{ task_id: string }>('/batch/deploy', { method: 'POST', body: JSON.stringify(data) }),
  runNodeSpeedTest: (nodeId: string) =>
    request<{ download: number; upload: number; latency: number; jitter: number; timestamp: string }>(
      `/nodes/${nodeId}/speedtest`, { method: 'POST' },
    ),

  // Node updates
  checkNodeUpdate: (nodeId: string, opts?: { force?: boolean; prerelease?: boolean }) => {
    const params = new URLSearchParams();
    if (opts?.force) params.set('force', 'true');
    if (opts?.prerelease) params.set('prerelease', 'true');
    const qs = params.toString();
    return request<UpdateInfo>(`/nodes/${nodeId}/version/check${qs ? `?${qs}` : ''}`);
  },
  performNodeUpdate: (nodeId: string, version: string) =>
    request<{ status: string; message: string }>(`/nodes/${nodeId}/update`, {
      method: 'POST',
      body: JSON.stringify({ version }),
    }),

  // App Users
  getAppUsers: (appId: string) =>
    request<AppUsersResponse>(`/apps/${appId}/users`),
  createAppUser: (appId: string, data: { username: string; password?: string; quota_bytes?: number }) =>
    request<AppUser>(`/apps/${appId}/users`, { method: 'POST', body: JSON.stringify(data) }),
  updateAppUser: (appId: string, uid: string, data: { enabled?: boolean; quota_bytes?: number; password?: string }) =>
    request<AppUser>(`/apps/${appId}/users/${uid}`, { method: 'PATCH', body: JSON.stringify(data) }),
  deleteAppUser: (appId: string, uid: string) =>
    request<void>(`/apps/${appId}/users/${uid}`, { method: 'DELETE' }),
  kickAppUser: (appId: string, uid: string) =>
    request<void>(`/apps/${appId}/users/${uid}/kick`, { method: 'POST' }),

  // App Traffic
  getAppTraffic: (appId: string, period: string) =>
    request<TrafficResponse>(`/apps/${appId}/traffic?period=${period}`),
  getAppUserTrafficHistory: (appId: string, username: string, period: string) =>
    request<TrafficHistoryResponse>(`/apps/${appId}/traffic/${username}/history?period=${period}`),
  resetAppTraffic: (appId: string) =>
    request<{ ok: boolean; deleted_local: number; deleted_remote: number }>(
      `/apps/${appId}/traffic/reset`,
      { method: 'POST' },
    ),

  // Connections
  getConnections: () => request<ConnectionInfo[]>('/connections'),
  disconnect: (id: string) => request<void>(`/connections/${id}`, { method: 'DELETE' }),

  // Cluster invites
  createInvite: (data?: { note?: string; ttl_seconds?: number }) =>
    request<InviteCreateResponse>('/cluster/invites', {
      method: 'POST',
      body: JSON.stringify(data ?? {}),
    }),
  listInvites: () => request<InviteToken[]>('/cluster/invites'),
  revokeInvite: (token: string) =>
    request<{ status: string }>(`/cluster/invites/${token}`, { method: 'DELETE' }),

  // Stacks (docker compose)
  validateStack: (data: { name: string; yaml_text: string; env_text?: string; profiles?: string[] }) =>
    request<StackValidateResponse>('/stacks/validate', { method: 'POST', body: JSON.stringify(data) }),
  createStack: (data: { name: string; yaml_text: string; env_text?: string; profiles?: string[] }) =>
    request<{ stack_id: string; task_id: string }>('/stacks', { method: 'POST', body: JSON.stringify(data) }),
  getStacks: () => request<{ stacks: Stack[] }>('/stacks'),
  getStack: (id: string) => request<Stack>(`/stacks/${id}`),
  updateStack: (id: string, data: { name: string; yaml_text: string; env_text?: string; profiles?: string[] }) =>
    request<{ stack_id: string; task_id: string }>(`/stacks/${id}`, { method: 'PUT', body: JSON.stringify(data) }),
  deleteStack: (id: string, keepVolumes = false) =>
    request<{ stack_id: string; task_id: string }>(
      `/stacks/${id}${keepVolumes ? '?keep_volumes=true' : ''}`,
      { method: 'DELETE' },
    ),
  stackUp: (id: string) => request<{ stack_id: string; task_id: string }>(`/stacks/${id}/up`, { method: 'POST' }),
  stackDown: (id: string) => request<{ stack_id: string; task_id: string }>(`/stacks/${id}/down`, { method: 'POST' }),
  stackRestart: (id: string) => request<{ stack_id: string; task_id: string }>(`/stacks/${id}/restart`, { method: 'POST' }),
};

// Type definitions used by api client
export interface StatusResponse {
  node: {
    id: string;
    name: string;
    version: string;
    uptime: number;
    public_ip?: string;
    public_ip6?: string;
    country?: string;
    latitude?: number;
    longitude?: number;
  };
  system: {
    cpu: { usage_percent: number; cores: number; model: string };
    memory: { total_bytes: number; used_bytes: number; usage_percent: number };
    disk: { total_bytes: number; used_bytes: number; usage_percent: number };
    network: { rx_rate: number; tx_rate: number };
    load: { load1: number; load5: number; load15: number };
    os: string;
    kernel: string;
  };
  containers: {
    running: number;
    stopped: number;
    total: number;
  };
}

export interface Container {
  Id: string;
  Names: string[];
  Image: string;
  State: string;
  Status: string;
  Created: number;
}

export interface TemplateSummary {
  name: string;
  category: string;
  icon: string;
  description: Record<string, string>;
  settings: SettingInfo[];
}

export interface TemplateClients {
  type: 'file_per_user' | 'credentials' | 'url';
  source?: string;
  format?: string;
  qr?: boolean;
  fields?: { key: string; label: Record<string, string>; value: string; secret?: boolean }[];
  urls?: { name: string; scheme: string; qr?: boolean }[];
  import_urls?: Record<string, string>;
}

export interface GuideClient {
  name: string;
  store_url?: string;
  download_url?: string;
  homepage_url?: string;
  recommended?: boolean;
  paid?: boolean;
  builtin?: boolean;
  steps?: Record<string, string[]>; // localized steps: { 'en-US': [...], 'zh-CN': [...] }
  note?: Record<string, string>;
}

export interface GuidePlatform {
  name: string;
  store_url?: string;
  download_url?: string;
  steps?: string[];                  // legacy flat steps
  clients?: GuideClient[];           // preferred: multiple apps with download links
  notes?: Record<string, string>;    // localized platform-level tip
}

export interface TemplateGuide {
  setup?: Record<string, string>;
  usage?: Record<string, string>;
  platforms?: GuidePlatform[];
}

export interface TemplateShare {
  supports: boolean;
  per_user?: boolean;
  share_content?: string[];
}

export interface UsersCapability {
  supported: boolean;
  kick_supported: boolean;
  fields?: { key: string; type: string; label: Record<string, string>; required?: boolean; default?: unknown }[];
}

export interface MetricsCapability {
  supported: boolean;
  per_user: boolean;
  interval: string;
}

export interface TemplateDetail extends TemplateSummary {
  version: string;
  guide?: TemplateGuide;
  clients?: TemplateClients;
  share?: TemplateShare;
  source?: { url?: string; license?: string };
  limitations?: string[];
  users?: UsersCapability;
  metrics?: MetricsCapability;
}

export interface ClientConfigResponse {
  type: 'file_per_user' | 'credentials' | 'url';
  qr?: boolean;
  files?: { index: number; name: string }[];
  fields?: { key: string; label: Record<string, string>; value: string; secret?: boolean }[];
  urls?: { name: string; scheme: string; qr?: boolean }[];
  import_urls?: Record<string, string>;
  share_supported: boolean;
  share_token?: string;
  share_tokens?: Record<number, string>;
}

export interface ShareConfigResponse {
  type: 'file_per_user' | 'credentials' | 'url';
  qr?: boolean;
  files?: { index: number; name: string }[];
  fields?: { key: string; label: Record<string, string>; value: string; secret?: boolean }[];
  urls?: { name: string; scheme: string; qr?: boolean }[];
  import_urls?: Record<string, string>;
  remote_groups?: {
    node_name: string;
    node_id?: string;
    node_country?: string;
    app_id?: string;
    urls?: { name: string; scheme: string; qr?: boolean }[];
    files?: { index: number; name: string }[];
    qr?: boolean;
  }[];
  guide?: TemplateGuide;
  limitations?: string[];
  template_name?: string;
  template_category?: string;
  template_description?: Record<string, string>;
  template_icon?: string;
}

export interface SettingOptionInfo {
  value: unknown;
  label: Record<string, string>;
}

export interface SettingInfo {
  key: string;
  type: string;
  label: Record<string, string>;
  default?: unknown;
  min?: number;
  max?: number;
  options?: SettingOptionInfo[];
  advanced?: boolean;
}

export interface AppResponse {
  id: string;
  template: string;
  settings: Record<string, unknown>;
  status: string;
  container_id: string;
  deployed_at: string;
  updated_at: string;
}

export type AppImageUpdateStatus =
  | 'idle' | 'check_failed' | 'available' | 'current'
  | 'queued' | 'preparing' | 'switching' | 'verifying' | 'rolling_back'
  | 'installed' | 'failed' | 'deferred' | 'restored' | 'rollback_failed' | 'manual_review';

export interface AppImageUpdatePolicy {
  auto_install: boolean;
  window_hour_utc: number;
}

export interface AppImageUpdate extends AppImageUpdatePolicy {
  policy_explicit?: boolean;
  running_version?: string;
  running_image?: string;
  running_image_id?: string;
  target_version?: string;
  target_image?: string;
  last_checked?: string;
  status: AppImageUpdateStatus;
  detail?: string;
  history?: {
    id: string;
    status: AppImageUpdateStatus;
    version?: string;
    image?: string;
    detail?: string;
    old_container?: string;
    old_image?: string;
    candidate?: string;
    created_at: string;
  }[];
}

export interface Task {
  id: string;
  type: string;
  target: string;
  payload: string;
  status: string;
  result: string;
  retries: number;
  max_retries: number;
  created_at: string;
  finished_at: string;
}

export interface SSLStatus {
  mode: string;
  valid: boolean;
  domain: string;
  expires_at: string;
  issuer?: string;
}

export interface VersionInfo {
  version: string;
  commit: string;
  build_time: string;
}

export interface UpdateInfo {
  current: string;
  latest: string;
  available: boolean;
  changelog?: string;
  published_at?: string;
  prerelease?: boolean;
}

// WebAuthn types for browsers that don't have full type definitions
export interface PublicKeyCredentialRequestOptionsJSON {
  challenge: string;
  timeout?: number;
  rpId?: string;
  allowCredentials?: { id: string; type: string }[];
  userVerification?: string;
}

export interface RemoteNode {
  id: string;
  name: string;
  address: string;
  status: 'connecting' | 'connected' | 'disconnected';
  version?: string;
  country?: string;
  latitude?: number;
  longitude?: number;
  last_seen?: string;
  created_at: string;
  skip_tls_verify?: boolean;
  metrics?: {
    cpu_percent: number;
    memory_percent: number;
    disk_percent: number;
    net_bytes_sent: number;
    net_bytes_recv: number;
    containers: { running: number; total: number };
  };
  containers?: Array<{ name: string; state: string; image: string }>;
}

export interface ConnectionInfo {
  id: string;
  remote_ip: string;
  connected_at: string;
}

export interface InviteToken {
  token: string;
  note: string;
  expires_at: number;
  created_at: number;
  revoked_at?: number | null;
}

export interface InviteCreateResponse extends InviteToken {
  hub_address: string;
  install_cmd: string;
  docker_cmd: string;
}

// Stack status values map 1:1 with backend stack.StatusXxx constants.
export type StackStatus = 'stopped' | 'deploying' | 'running' | 'error' | 'tearing_down';

export interface StackService {
  name: string;
  image?: string;
  container_id?: string;
  state?: string;  // running / exited / ...
  status?: string; // "Up 30 seconds (healthy)"
  health?: string; // healthy / unhealthy / starting / ""
  ports?: string[];
}

export interface Stack {
  id: string;
  name: string;
  yaml_text: string;
  env_text: string;
  profiles: string[];
  status: StackStatus;
  last_error?: string;
  created_at: string;
  updated_at: string;
  /** Populated only by GET /api/stacks/:id, not by list. */
  services?: StackService[];
}

export interface StackWarning {
  code: string;
  message: string;
}

export interface StackValidateResponse {
  ok: true;
  name: string;
  services: string[];
  warnings: StackWarning[];
}

// 4xx responses from the stack API include { code, message } — captured by
// ApiError.message; UI can look up the code in i18n for localized text.

export interface AppUser {
  id: string;
  username: string;
  enabled: boolean;
  quota_bytes: number;
  connection_uri?: string;
  share_url?: string;
  used_bytes?: number;
  online_connections?: number;
  created_at: string;
}

export interface AppUsersResponse {
  users: AppUser[];
}

export interface TrafficNodeDetail {
  node: string;
  tx_bytes: number;
  rx_bytes: number;
  online_connections: number;
}

export interface TrafficUserSummary {
  username: string;
  tx_bytes: number;
  rx_bytes: number;
  online_connections: number;
  nodes?: TrafficNodeDetail[];
}

export interface TrafficResponse {
  users: TrafficUserSummary[];
  total: { tx_bytes: number; rx_bytes: number };
  period: string;
}

export interface TrafficHistoryResponse {
  points: { time: string; tx: number; rx: number }[];
  granularity: string;
}

export interface PublicKeyCredentialCreationOptionsJSON {
  rp: { name: string; id: string };
  user: { id: string; name: string; displayName: string };
  challenge: string;
  pubKeyCredParams: { type: string; alg: number }[];
  timeout?: number;
  excludeCredentials?: { id: string; type: string }[];
  authenticatorSelection?: {
    authenticatorAttachment?: string;
    requireResidentKey?: boolean;
    residentKey?: string;
    userVerification?: string;
  };
  attestation?: string;
}
