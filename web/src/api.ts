export const tokenKey = 'eio_token';

interface ErrorBody {
  error?: string;
  message?: string;
  code?: string;
  serverId?: string;
  limit?: number;
  assigned?: number;
  cleanupPending?: boolean;
}

export class ApiError extends Error {
  constructor(public status: number, public details: ErrorBody = {}) {
    super(details.error || details.message || (status === 401 ? 'Unauthorized' : 'HTTP ' + status));
  }
}

export interface RequestOptions {
  method?: string;
  body?: unknown;
  signal?: AbortSignal;
  accept?: string;
}

export type Api = ReturnType<typeof createSession>;

export function combineSignals(first: AbortSignal, second: AbortSignal): { signal: AbortSignal; cleanup: () => void } {
  if (typeof AbortSignal.any === 'function') {
    return { signal: AbortSignal.any([first, second]), cleanup: () => {} };
  }
  const merged = new AbortController();
  const onAbort = () => merged.abort(first.aborted ? first.reason : second.reason);
  if (first.aborted || second.aborted) {
    onAbort();
    return { signal: merged.signal, cleanup: () => {} };
  }
  first.addEventListener('abort', onAbort, { once: true });
  second.addEventListener('abort', onAbort, { once: true });
  return {
    signal: merged.signal,
    cleanup: () => {
      first.removeEventListener('abort', onAbort);
      second.removeEventListener('abort', onAbort);
    }
  };
}

export function createSession(storage: Pick<Storage, 'getItem' | 'setItem' | 'removeItem'>, onReset: () => void, fetcher = fetch) {
  let token = storage.getItem(tokenKey);
  let controller = new AbortController();

  function reset() {
    token = null;
    storage.removeItem(tokenKey);
    controller.abort();
    controller = new AbortController();
    onReset();
  }

  async function raw(path: string, options: RequestOptions = {}) {
    const current = controller;
    const combined = options.signal ? combineSignals(current.signal, options.signal) : { signal: current.signal, cleanup: () => {} };
    const { signal } = combined;
    const headers = new Headers();
    if (!token) {
      combined.cleanup();
      throw new ApiError(401);
    }
    headers.set('X-Emby-Token', token);
    if (options.accept) headers.set('Accept', options.accept);
    if (options.body !== undefined) headers.set('Content-Type', 'application/json');
    try {
      signal.throwIfAborted();
      const response = await fetcher(path, {
        method: options.method, headers, signal, cache: 'no-store',
        body: options.body === undefined ? undefined : JSON.stringify(options.body)
      });
      signal.throwIfAborted();
      if (response.status === 401) {
        reset();
        throw new ApiError(401);
      }
      return response;
    } finally {
      combined.cleanup();
    }
  }

  async function api<T>(path: string, options?: RequestOptions): Promise<T> {
    const response = await raw('/admin/api/' + path, options);
    const body = await response.text();
    let data;
    try {
      data = body.trim() ? JSON.parse(body) : undefined;
    } catch (error) {
      if (response.ok) throw error;
    }
    if (!response.ok) throw new ApiError(response.status, data ?? {});
    return data === undefined ? { success: true } as T : data;
  }

  async function login(username: string, password: string) {
    const current = controller;
    const response = await fetcher('/Users/AuthenticateByName', {
      method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ Username: username, Pw: password }), signal: current.signal
    });
    if (!response.ok) throw new Error('用户名或密码错误');
    const data = await response.json();
    current.signal.throwIfAborted();
    if (typeof data.AccessToken !== 'string' || !data.AccessToken) throw new Error('登录响应缺少令牌');
    token = data.AccessToken;
    storage.setItem(tokenKey, data.AccessToken);
  }

  function logout() {
    const revoked = token;
    reset();
    // Revocation must survive cancellation of the authenticated panel's requests.
    if (revoked) {
      return fetcher('/admin/api/logout', {
        method: 'POST', headers: { 'X-Emby-Token': revoked }, keepalive: true, cache: 'no-store'
      }).catch(() => undefined);
    }
  }

  return { api, raw, login, logout, reset, hasToken: () => Boolean(token), active: () => controller.signal };
}

export function isCancelled(error: unknown) {
  return (error instanceof Error && error.name === 'AbortError') || (error instanceof ApiError && error.status === 401);
}

export function errorText(error: unknown) {
  if (error instanceof ApiError && error.details.cleanupPending) {
    return '变更清理尚未完成，请刷新确认当前状态后再重试。' + error.message;
  }
  return error instanceof Error ? error.message : '请求失败';
}
