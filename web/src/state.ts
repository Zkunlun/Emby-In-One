import { useCallback, useRef, useState, createContext, useContext } from 'react';
import { type Api, errorText, isCancelled } from './api';
import { type Activity, type Identity, type Log, type MutationResult, type Playback, type Proxy, type Settings, type Status, type UAProfile, type Upstream, type User } from './model';

export interface Resources {
  status: Status;
  upstream: Upstream[];
  'upstream-activity': Activity;
  'playback/active': Playback;
  'client-info': Identity | null;
  'ua-library': UAProfile[];
  proxies: Proxy[];
  users: User[];
  settings: Settings;
  'logs?limit=500': Log[];
}
export type Resource = keyof Resources;
export type Tone = 'good' | 'warn' | 'bad';
export interface Confirmation { title: string; message: string; label?: string; run: () => Promise<unknown> }

export function createLatestReads() {
  const versions = new Map<string, number>();
  return {
    begin(key: string) {
      const version = (versions.get(key) ?? 0) + 1;
      versions.set(key, version);
      return () => versions.get(key) === version;
    },
    invalidate() {
      for (const [key, version] of versions) versions.set(key, version + 1);
    }
  };
}
export function createOperationLock() {
  let pending = false;
  return {
    acquire() {
      if (pending) return false;
      pending = true;
      return true;
    },
    release() { pending = false; }
  };
}

type SanitizedUser = { [K in keyof User & string]: User[K] };
export function sanitizeUser({
  id, username, enabled, allowedServers, hiddenLibraries, createdAt, resumeRetentionDays
}: User): SanitizedUser {
  return { id, username, enabled, allowedServers, hiddenLibraries, createdAt, resumeRetentionDays };
}

export function useResources(session: Api) {
  const [data, setData] = useState<Partial<Resources>>({});
  const [errors, setErrors] = useState<Partial<Record<Resource, string>>>({});
  const reads = useRef(createLatestReads());
  const set = useCallback(<K extends Resource>(key: K, value: Resources[K]) => {
    setData(data => ({ ...data, [key]: value }));
  }, []);
  const refresh = useCallback(async (...keys: Resource[]) => {
    if (!session.hasToken()) return;
    const signal = session.active();
    await Promise.all(keys.map(async key => {
      const latest = reads.current.begin(key);
      try {
        let value = await session.api<Resources[typeof key]>(key);
        if (key === 'users' && Array.isArray(value)) {
          // Only keep the fields needed by the UI, even when an older server returns passwords.
          value = (value as User[]).map(sanitizeUser);
        }
        if (!latest() || signal.aborted) return;
        set(key, value);
        setErrors(previous => {
          const result = { ...previous };
          delete result[key];
          return result;
        });
      } catch (error) {
        if (latest() && !signal.aborted && !isCancelled(error)) {
          setErrors(previous => ({ ...previous, [key]: errorText(error) }));
        }
      }
    }));
  }, [session, set]);
  const invalidate = useCallback(() => reads.current.invalidate(), []);
  return { data, errors, refresh, set, invalidate };
}

export interface PanelServices {
  session: Api;
  data: Partial<Resources>;
  refresh: (...keys: Resource[]) => Promise<void>;
  busy: boolean;
  mutate: <T>(task: () => Promise<T>) => Promise<T | undefined>;
  notify: (message: string, tone?: Tone) => void;
  confirm: (value: Confirmation) => void;
}
export const PanelContext = createContext<PanelServices | null>(null);
export function usePanel() {
  const panel = useContext(PanelContext);
  if (!panel) throw new Error('Panel context unavailable');
  return panel;
}

export function reportMutation(result: MutationResult, notify: PanelServices['notify'], message: string) {
  if (result.cleanupPending) notify('变更清理尚未完成，请刷新确认当前状态。', 'warn');
  if (result.warning) notify(result.warning, 'warn');
  if (!result.cleanupPending && !result.warning) notify(message);
}
export async function copyText(value: string, notify: PanelServices['notify'], label: string) {
  try {
    await navigator.clipboard.writeText(value);
    notify(label + '已复制');
  } catch {
    notify('无法访问剪贴板，请手动复制。', 'bad');
  }
}
