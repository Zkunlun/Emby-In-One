import type { Log } from './model';

export const logLimit = 500;
export const logsPath = 'logs?limit=500';
export const streamPath = '/admin/api/logs/stream?limit=500';

export function isLog(value: unknown): value is Log {
  return !!value && typeof value === 'object' && 'timestamp' in value && typeof value.timestamp === 'string'
    && 'level' in value && typeof value.level === 'string' && 'message' in value && typeof value.message === 'string';
}
export function parseLogFrames(onUpdate: (value: Log | Log[]) => void) {
  let pending = '';
  let type = '';
  let data: string[] = [];
  return (chunk: string) => {
    pending += chunk;
    let newline = pending.indexOf('\n');
    while (newline >= 0) {
      const line = pending.slice(0, newline).replace(/\r$/, '');
      pending = pending.slice(newline + 1);
      if (!line) {
        if (data.length) {
          const value: unknown = JSON.parse(data.join('\n'));
          if (type === 'snapshot' && (Array.isArray(value) || value === null)) onUpdate((value ?? []).filter(isLog).slice(-logLimit));
          if ((type === 'entry' || type === 'message' || !type) && isLog(value)) onUpdate(value);
        }
        type = '';
        data = [];
      } else if (line.startsWith('event:')) type = line.slice(6).trim();
      else if (line.startsWith('data:')) data.push(line.slice(5).replace(/^ /, ''));
      newline = pending.indexOf('\n');
    }
    if (pending.length > 1_000_000 || data.join('\n').length > 4_000_000) throw new Error('日志流帧超出大小限制');
  };
}
export function logLine(entry: Log) {
  return '[' + entry.timestamp + '] [' + entry.level.toUpperCase() + '] ' + entry.message;
}
export function reconnectDelay(failures: number) {
  return Math.min(30_000, 1_000 * 2 ** Math.min(failures, 5));
}
