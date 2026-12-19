import { useEffect, useMemo, useRef, useState } from 'react';
import { Copy, Download, Pause, Play, RefreshCw, Trash2 } from 'lucide-react';
import { Button, Empty, Notice, Pill, SearchBox, Toggle } from './components/ui';
import { combineSignals, errorText, isCancelled } from './api';
import { logLimit, logLine, logsPath, parseLogFrames, reconnectDelay, streamPath } from './log-stream';
import type { Log } from './model';
import { copyText, usePanel } from './state';

const levels = ['ALL', 'INFO', 'WARN', 'ERROR', 'DEBUG'];
export function Logs() {
  const { session, data, mutate, busy, notify, confirm } = usePanel();
  const [entries, setEntries] = useState<Log[]>(() => data[logsPath] ?? []);
  const [mode, setMode] = useState<'connecting' | 'live' | 'poll'>('connecting');
  const [paused, setPaused] = useState(false);
  const [wrap, setWrap] = useState(true);
  const [level, setLevel] = useState('ALL');
  const [query, setQuery] = useState('');
  const [error, setError] = useState('');
  const [revision, restart] = useState(0);
  const [downloading, setDownloading] = useState(false);
  const downloadLock = useRef(false);
  const feed = useRef<AbortController | null>(null);
  const view = useRef<HTMLDivElement>(null);
  const visible = useMemo(() => entries.filter(entry => (level === 'ALL' || entry.level.toUpperCase() === level)
    && logLine(entry).toLowerCase().includes(query.trim().toLowerCase())), [entries, level, query]);
  const tail = useRef(true);

  useEffect(() => {
    if (paused) return;
    const controller = new AbortController();
    feed.current = controller;
    const signal = controller.signal;
    let timer: ReturnType<typeof setTimeout>;
    let retryAt = 0;
    let failures = 0;
    function schedule(ms: number) { timer = setTimeout(() => void cycle(), ms); }
    async function cycle() {
      if (signal.aborted) return;
      if (Date.now() >= retryAt) {
        const attempt = new AbortController();
        const { signal: combined, cleanup: cleanupCombined } = combineSignals(signal, attempt.signal);
        let watchdog = setTimeout(() => attempt.abort(), 8_000);
        function heartbeat() {
          clearTimeout(watchdog);
          watchdog = setTimeout(() => attempt.abort(), 45_000);
        }
        let connectedAt: number | undefined;
        try {
          const response = await session.raw(streamPath, { signal: combined, accept: 'text/event-stream' });
          if (!response.ok || !response.headers.get('content-type')?.includes('text/event-stream') || !response.body) {
            await response.body?.cancel();
            throw new Error('日志流不可用');
          }
          const parse = parseLogFrames(value => {
            if (combined.aborted) return;
            connectedAt ??= Date.now();
            setMode('live');
            setError('');
            setEntries(previous => Array.isArray(value) ? value : [...previous, value].slice(-logLimit));
          });
          heartbeat();
          const reader = response.body.getReader();
          const decoder = new TextDecoder();
          try {
            while (true) {
              const chunk = await reader.read();
              if (chunk.done) break;
              heartbeat();
              parse(decoder.decode(chunk.value, { stream: true }));
            }
          } finally {
            await reader.cancel().catch(() => undefined);
            reader.releaseLock();
          }
        } catch (error) {
          if (signal.aborted || isCancelled(error) && !attempt.signal.aborted) return;
        } finally {
          clearTimeout(watchdog);
          cleanupCombined();
        }
        if (signal.aborted) return;
        if (connectedAt !== undefined && Date.now() - connectedAt > 20_000) failures = 0;
        retryAt = Date.now() + reconnectDelay(failures++);
      }
      setMode('poll');
      try {
        const snapshot = await session.api<Log[] | null>(logsPath, { signal });
        if (!signal.aborted) {
          setEntries(snapshot ?? []);
          setError('');
        }
      } catch (error) {
        if (signal.aborted || isCancelled(error)) return;
        setError(errorText(error));
      }
      if (!signal.aborted) schedule(Math.max(250, Math.min(3_000, retryAt - Date.now())));
    }
    setMode('connecting');
    void cycle();
    return () => {
      controller.abort();
      clearTimeout(timer);
      if (feed.current === controller) feed.current = null;
    };
  }, [paused, revision, session]);

  useEffect(() => {
    if (tail.current && view.current) view.current.scrollTop = view.current.scrollHeight;
  }, [visible]);

  async function download() {
    if (downloadLock.current) return;
    downloadLock.current = true;
    setDownloading(true);
    const signal = session.active();
    try {
      const response = await session.raw('/admin/api/logs/download');
      if (!response.ok) throw new Error('HTTP ' + response.status);
      const blob = await response.blob();
      if (signal.aborted) return;
      const url = URL.createObjectURL(blob);
      try {
        const anchor = document.createElement('a');
        anchor.href = url;
        anchor.download = 'emby-in-one.log';
        anchor.click();
      } finally {
        setTimeout(() => URL.revokeObjectURL(url), 1_000);
      }
    } catch (error) {
      if (!isCancelled(error)) notify('下载失败 · ' + errorText(error), 'bad');
    } finally {
      downloadLock.current = false;
      setDownloading(false);
    }
  }

  return <>
    <div className="toolbar"><div className="segments" aria-label="日志级别">{levels.map(value =>
      <Button key={value} aria-pressed={value === level} onClick={() => setLevel(value)}>{value}</Button>)}</div>
      <div className="tools"><SearchBox value={query} onChange={setQuery} label="搜索日志" />
        <Button onClick={() => setPaused(!paused)}>{paused ? <Play /> : <Pause />}{paused ? '恢复' : '暂停'}</Button>
        <Button disabled={paused} onClick={() => restart(value => value + 1)}><RefreshCw />刷新</Button>
        <Button disabled={!visible.length} onClick={() => void copyText(visible.map(logLine).join('\n'), notify, '筛选日志')}><Copy />复制</Button>
        <Button disabled={downloading} onClick={() => void download()}><Download />{downloading ? '下载中…' : '下载'}</Button>
        <Button disabled={busy} onClick={() => confirm({ title: '清空日志', message: '确认清空应用日志及轮转备份？此操作无法撤销。', label: '清空日志', run: async () => {
          await mutate(async () => {
            await session.api('logs', { method: 'DELETE' });
            feed.current?.abort();
            setEntries([]);
            restart(value => value + 1);
            notify('日志已清空');
          });
        } })}><Trash2 />清空</Button>
      </div>
    </div>
    {error && <Notice tone="bad">日志读取失败 · {error}</Notice>}
    <section className="card terminal"><div className="terminal-heading">
      <Pill tone={paused ? 'neutral' : mode === 'live' ? 'good' : 'warn'}><span className="dot" />
        {paused ? '已暂停' : mode === 'live' ? '实时流已连接' : mode === 'poll' ? '轮询模式' : '连接中'}</Pill>
      <code className="muted">{visible.length} / {entries.length} 条</code>
      <Toggle label="自动换行" checked={wrap} onChange={setWrap} />
    </div>
      <div className={'terminal-body mono' + (wrap ? ' log-wrap' : '')} tabIndex={0} aria-label="日志输出" ref={view}
        onScroll={event => {
          const element = event.currentTarget;
          tail.current = element.scrollHeight - element.scrollTop - element.clientHeight < 35;
        }}>
        {!visible.length && <Empty>{entries.length ? '没有匹配的日志' : '暂无日志'}</Empty>}
        {visible.map((entry, index) => <div className="log-line" key={index}>
          <time>{entry.timestamp}</time> <span data-level={entry.level.toUpperCase()}>[{entry.level.toUpperCase()}]</span> {entry.message}
        </div>)}
      </div>
    </section>
  </>;
}
