import { ApiError, errorText } from './api';

export const pages = ['overview', 'logs', 'upstreams', 'network', 'users', 'settings'] as const;
export type Page = typeof pages[number];
export type NetworkTab = 'ua' | 'proxies';
export function parseHash(hash: string): { page: Page; tab: NetworkTab } {
  const match = /^#\/([a-z]+)(?:\/([a-z]+))?\/?$/.exec(hash);
  const page = pages.find(page => page === match?.[1]) ?? 'overview';
  return { page, tab: page === 'network' && match?.[2] === 'proxies' ? 'proxies' : 'ua' };
}

export type PlaybackMode = '' | 'proxy' | 'redirect';
export type Spoof = 'none' | 'resident' | 'passthrough' | 'infuse' | 'hills' | 'capyplayer' | 'custom';
export const spoofNames: Record<Spoof, string> = {
  none: '不使用', resident: '常驻 UA', passthrough: '客户端透传', infuse: 'Infuse', hills: 'Hills', capyplayer: 'CapyPlayer', custom: '自定义'
};
export const followRedirectsLabel = '跟随上游重定向';
export const redirectProxyHelp = '直连模式下媒体流由客户端直接访问源服务器，不能使用 EIO 的 HTTP 网络代理';
export const customFields = [
  ['customUserAgent', 'User-Agent'], ['customClient', 'X-Emby-Client'],
  ['customClientVersion', 'X-Emby-Client-Version'], ['customDeviceName', 'X-Emby-Device-Name'],
  ['customDeviceId', 'X-Emby-Device-Id']
] as const;
export type CustomFields = Partial<Record<typeof customFields[number][0], string>>;

export interface Upstream extends CustomFields {
  id: string;
  index: number;
  name: string;
  url: string;
  online: boolean;
  authType?: 'apiKey' | 'password';
  username?: string;
  password?: string;
  apiKey?: string;
  playbackMode?: PlaybackMode;
  spoofClient?: Spoof;
  residentProfileId?: string;
  followRedirects?: boolean;
  priorityMetadata?: boolean;
  proxyId?: string | null;
  assignedUsers?: number;
  maxConcurrent?: number;
  latencyMs?: number | null;
  lastCheckAt?: string | null;
  lastError?: string;
  streamingUrl?: string;
  streamingUrls?: string[] | null;
  streamingUrlStates?: { url: string; state: 'alive' | 'dead' | 'unknown' }[];
  keepaliveEnabled?: boolean;
  keepaliveDays?: number;
}
export type UpstreamForm = {
  name: string; url: string; authType: 'apiKey' | 'password'; username: string; password: string; apiKey: string;
  playbackMode: PlaybackMode; proxyId: string | null; spoofClient: Spoof; residentProfileId: string; followRedirects: boolean;
  priorityMetadata: boolean; maxConcurrent: string; streamingUrlsText: string;
  keepaliveEnabled: boolean; keepaliveDays: string;
} & Required<CustomFields>;

export function upstreamForm(source?: Upstream): UpstreamForm {
  return {
    name: source?.name ?? '', url: source?.url ?? '', authType: source?.authType ?? 'password',
    username: source?.username ?? '', password: source?.password ?? '', apiKey: source?.apiKey ?? '',
    playbackMode: source?.playbackMode ?? '', proxyId: proxyDisabled(source?.playbackMode) ? null : source?.proxyId ?? null,
    spoofClient: source?.spoofClient ?? 'none', residentProfileId: source?.residentProfileId ?? '',
    followRedirects: source?.followRedirects ?? true,
    priorityMetadata: source?.priorityMetadata ?? false, maxConcurrent: String(source?.maxConcurrent ?? 0),
    streamingUrlsText: (source?.streamingUrls?.length ? source.streamingUrls : source?.streamingUrl ? [source.streamingUrl] : []).join('\n'),
    keepaliveEnabled: source?.keepaliveEnabled ?? false,
    keepaliveDays: source?.keepaliveDays && source.keepaliveDays > 0 ? String(source.keepaliveDays) : '',
    customUserAgent: source?.customUserAgent ?? '', customClient: source?.customClient ?? '',
    customClientVersion: source?.customClientVersion ?? '', customDeviceName: source?.customDeviceName ?? '',
    customDeviceId: source?.customDeviceId ?? ''
  };
}
export function proxyDisabled(mode?: PlaybackMode) { return mode === 'redirect'; }
export function withPlayback(form: UpstreamForm, playbackMode: PlaybackMode) {
  return { ...form, playbackMode, proxyId: proxyDisabled(playbackMode) ? null : form.proxyId };
}
export function upstreamPayload(form: UpstreamForm, profiles: UAProfile[]) {
  const { streamingUrlsText, maxConcurrent, proxyId, keepaliveEnabled, keepaliveDays, ...fields } = form;
  if (!fields.name.trim() || !fields.url.trim()) throw new Error('请填写节点名称与 URL。');
  if (!/^\d+$/.test(maxConcurrent) || !Number.isSafeInteger(Number(maxConcurrent))) throw new Error('同播数量限制必须为非负整数，0 表示不限。');
  const parsedKeepaliveDays = keepaliveDays.trim() === '' ? 0 : Number(keepaliveDays);
  if (keepaliveEnabled && (!/^\d+$/.test(keepaliveDays.trim()) || parsedKeepaliveDays < 1 || parsedKeepaliveDays > 365)) {
    throw new Error('开启保号提醒时，保号周期必须为 1–365 的整数天。');
  }
  if (!keepaliveEnabled && keepaliveDays.trim() !== '' && (!/^\d+$/.test(keepaliveDays.trim()) || parsedKeepaliveDays < 0 || parsedKeepaliveDays > 365)) {
    throw new Error('保号周期必须为 0–365 的整数天。');
  }
  if (fields.authType === 'password' && !fields.username.trim()) throw new Error('请填写上游账号用户名。');
  if (fields.authType === 'apiKey' && !fields.apiKey.trim()) throw new Error('请填写 API Key。');
  if (fields.spoofClient === 'resident' && !profiles.some(profile => profile.id === fields.residentProfileId)) {
    throw new Error('请选择有效的常驻 UA 配置。');
  }
  return {
    ...fields,
    username: fields.authType === 'password' ? fields.username : '',
    password: fields.authType === 'password' ? fields.password : '',
    apiKey: fields.authType === 'apiKey' ? fields.apiKey : '',
    proxyId: proxyDisabled(fields.playbackMode) ? '' : proxyId ?? '',
    maxConcurrent: Number(maxConcurrent),
    keepaliveEnabled,
    keepaliveDays: parsedKeepaliveDays,
    streamingUrls: streamingUrlsText.split(/[\n,]/).map(value => value.trim()).filter(Boolean)
  };
}

export function capacityUsage({ assignedUsers, maxConcurrent }: Pick<Upstream, 'assignedUsers' | 'maxConcurrent'>) {
  return [capacityNumber(assignedUsers), maxConcurrent === 0 ? '不限' : capacityNumber(maxConcurrent)].join(' / ');
}
export function capacityNumber(value?: number) {
  return value !== undefined && Number.isSafeInteger(value) && value >= 0 ? value.toLocaleString() : '未知';
}
export function isCapacityConflict(error: unknown) {
  return error instanceof ApiError && error.status === 409 &&
    ['UPSTREAM_CAPACITY_FULL', 'UPSTREAM_CAPACITY_BELOW_ASSIGNED'].includes(error.details.code ?? '');
}
export function capacityError(error: unknown, upstreams: Upstream[]) {
  if (!(error instanceof ApiError) || !isCapacityConflict(error)) return errorText(error);
  const { serverId, assigned, limit, code } = error.details;
  const name = upstreams.find(node => node.id === serverId)?.name ?? '上游节点';
  const reason = code === 'UPSTREAM_CAPACITY_FULL' ? '授权容量已满' : '同播数量限制不能低于已授权用户数';
  return name + ' 的' + reason + '（已授权 ' + capacityNumber(assigned) + ' 人，上限 ' + capacityNumber(limit) + ' 人）。';
}

export interface Status {
  version?: string;
  playbackMode?: PlaybackMode;
  idMappings?: { mappingCount: number; persistent: boolean };
}
export interface Playback {
  count: number;
  timeoutSeconds?: number;
  sessions: {
    playSessionId?: string; userId: string; username?: string; serverId: string; serverName?: string;
    client?: string; deviceName?: string; itemId?: string; itemTitle?: string; provisional?: boolean; startedAt?: string;
  }[] | null;
}
export type KeepaliveStatus = 'healthy' | 'warning' | 'today' | 'expired' | 'unknown' | 'disabled';
export interface ActivityItem {
  serverId: string;
  status: KeepaliveStatus;
  keepaliveEnabled?: boolean;
  keepaliveDays?: number;
  lastWatchAt?: string | null;
  baselineAt?: string | null;
  idleDays?: number | null;
  remainingDays?: number | null;
}
export interface Activity { enabled: boolean; lastRemindedDate?: string; items: ActivityItem[] | null }
export const isKeepaliveAlert = (status?: KeepaliveStatus) => status === 'warning' || status === 'today' || status === 'expired';
export function parseChatIdsText(text: string) {
  return Array.from(new Set(text.split(/[\s,;]+/).map(item => item.trim()).filter(Boolean)));
}
export interface Identity { userAgent: string; client: string; clientVersion: string; deviceName: string; deviceId: string }
export interface UAProfile extends Identity { id: string; name: string; usedBy?: { serverId: string; serverName: string }[] | null }
export interface Proxy { id: string; name: string; url: string }
export interface ProxyResult { success: boolean; latency?: number; statusCode?: number; error?: string }
export interface User { id: string; username: string; enabled: boolean; createdAt?: string | number; allowedServers?: string[] | null; hiddenLibraries?: HiddenLibraries; resumeRetentionDays?: number }
export type HiddenLibraries = Record<string, string[]>;
export interface Library { id: string; name: string; collectionType?: string }
export interface LibraryGroup { serverId: string; name: string; available: boolean; libraries: Library[]; hiddenIds: string[] }

export function hiddenPatch(groups: LibraryGroup[], scope: string[]) {
  return Object.fromEntries(groups.filter(group => group.available && scope.includes(group.serverId))
    .map(group => [group.serverId, group.hiddenIds]));
}

export type UserPasswordMode = 'keep' | 'set' | 'clear';
export function userForm(source?: User) {
  const retentionDays = source?.resumeRetentionDays && source.resumeRetentionDays > 0 ? source.resumeRetentionDays : 0;
  return {
    username: source?.username ?? '',
    password: '',
    enabled: source?.enabled ?? true,
    allowedServers: [...(source?.allowedServers ?? [])],
    resumeRetentionEnabled: retentionDays > 0,
    resumeRetentionDays: retentionDays > 0 ? String(retentionDays) : '30'
  };
}
export function passwordValid(value: string) { return value.length >= 8 && value.length <= 128; }
export function userPayload(form: ReturnType<typeof userForm>, editing: boolean, mode: UserPasswordMode, hiddenLibraries?: HiddenLibraries) {
  const { password, enabled, username, allowedServers, resumeRetentionEnabled, resumeRetentionDays } = form;
  if (!username.trim()) throw new Error('请填写用户名。');
  if ((!editing && password !== '' || editing && mode === 'set') && !passwordValid(password)) {
    throw new Error('密码长度必须介于 8 和 128 个字符之间。');
  }
  let parsedRetentionDays = 0;
  if (resumeRetentionEnabled) {
    const trimmed = resumeRetentionDays.trim();
    const value = Number(trimmed);
    if (!/^\d+$/.test(trimmed) || value < 1 || value > 3650) {
      throw new Error('开启自动清理时，保留天数必须为 1–3650 的整数天。');
    }
    parsedRetentionDays = value;
  }
  const base = { username, allowedServers, resumeRetentionDays: parsedRetentionDays };
  if (!editing) return { ...base, password };
  return {
    ...base, enabled, ...(mode === 'set' ? { password } : mode === 'clear' ? { password: '' } : {}),
    ...(hiddenLibraries ? { hiddenLibraries } : {})
  };
}
export interface KeepaliveSettings {
  enabled: boolean;
  hasBotToken: boolean;
  botTokenMasked?: string;
  chatIds: string[];
  proxyId?: string;
}
export interface Settings {
  serverName: string;
  adminUsername: string;
  playbackMode: 'proxy' | 'redirect';
  keepalive: KeepaliveSettings;
  timeouts: Record<string, number>;
}
export interface Log { timestamp: string; level: string; message: string }
export interface MutationResult { warning?: string; cleanupPending?: boolean }
export const nodeKey = (node: Pick<Upstream, 'id' | 'index'>) => node.id || String(node.index);
export const nodePath = (node: Pick<Upstream, 'id' | 'index'>) => 'upstream/' + encodeURIComponent(nodeKey(node));
export const userPath = (user: User) => 'users/' + encodeURIComponent(user.id);
export function formatTime(value?: string | number) {
  if (value == null) return '—';
  const time = new Date(value);
  return Number.isNaN(time.getTime()) ? '—' : time.toLocaleString();
}
