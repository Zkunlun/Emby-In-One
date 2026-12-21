import { useState, type ReactNode } from 'react';
import { Activity as ActivityIcon, ArrowRight, ChevronDown, ChevronUp, Database, HeartPulse, Play, RefreshCw } from 'lucide-react';
import { Button, Empty, IconButton, Pill, Section } from './components/ui';
import { capacityUsage, isKeepaliveAlert, nodeKey } from './model';
import { usePanel } from './state';
import { Health, Keepalive, RouteMode, useUpstreamActions } from './upstreams';

function Metric({ title, icon, value, detail, action }: { title: string; icon: ReactNode; value: ReactNode; detail: ReactNode; action?: () => void }) {
  return <section className="card metric"><div className="metric-label">{title}{icon}</div>
    <div className="metric-value mono">{value}</div>
    <div className="metric-detail">{detail}{action && <Button variant="ghost" onClick={action}>查看离线 <ArrowRight /></Button>}</div>
  </section>;
}
export function Overview({ offline, upstreams, logs }: { offline: () => void; upstreams: () => void; logs: () => void }) {
  const { data, busy } = usePanel();
  const { reconnect } = useUpstreamActions();
  const [expanded, setExpanded] = useState(false);
  const nodes = data.upstream ?? [];
  const activity = data['upstream-activity'];
  const playback = data['playback/active'];
  const sessions = playback?.sessions ?? [];
  const online = nodes.filter(node => node.online).length;
  const down = nodes.length - online;
  const latencies = nodes.flatMap(node => node.online && node.latencyMs != null ? [node.latencyMs] : []);
  const dueIds = new Set((activity?.items ?? []).filter(item => isKeepaliveAlert(item.status)).map(item => item.serverId));
  const due = dueIds.size;
  const anyKeepaliveEnabled = (activity?.items ?? []).some(item => item.keepaliveEnabled);
  const mappings = data.status?.idMappings;
  const recent = (data['logs?limit=500'] ?? []).filter(log => /^(WARN|ERROR)$/i.test(log.level)).slice(-4).reverse();
  const priority = (node: typeof nodes[number]) => {
    if (!node.online) return 0;
    if (node.lastError) return 1;
    if (dueIds.has(node.id)) return 2;
    return 3;
  };
  const health = [...nodes].sort((a, b) => priority(a) - priority(b));
  const issueCount = health.filter(node => priority(node) < 3).length;
  const previewCount = Math.min(health.length, Math.max(3, issueCount));
  const hiddenCount = health.length - previewCount;
  const visibleHealth = expanded ? health : health.slice(0, previewCount);
  return <>
    <div className="metrics">
      <Metric title="在线节点" icon={<ActivityIcon />} value={data.upstream ? <>{online}<span> / {nodes.length}</span></> : '—'}
        detail={<>{down > 0 && <Pill tone="bad"><span className="mono">{down}</span> 离线</Pill>}{latencies.length > 0 && <span>均值 <span className="mono">{Math.round(latencies.reduce((sum, item) => sum + item, 0) / latencies.length)}ms</span></span>}</>}
        action={down ? offline : undefined} />
      <Metric title="活跃播放" icon={<Play />} value={playback?.count ?? '—'} detail={playback?.timeoutSeconds != null ? <>会话租期 <span className="mono">{playback.timeoutSeconds}s</span></> : '实时会话'} />
      <Metric title="保活预警" icon={<HeartPulse />} value={activity ? due : '—'} detail={activity && <Pill tone={due ? 'warn' : anyKeepaliveEnabled ? 'good' : 'neutral'}>{due ? '待保号' : anyKeepaliveEnabled ? '无预警' : '未启用'}</Pill>} />
      <Metric title="ID 映射池" icon={<Database />} value={mappings?.mappingCount.toLocaleString() ?? '—'} detail={mappings && <Pill>{mappings.persistent ? 'SQLite' : 'Memory'}</Pill>} />
    </div>
    <div className="overview-grid">
      <Section title="上游健康速览" action={<Button variant="ghost" onClick={upstreams}>管理全部 <ArrowRight /></Button>}>
        {health.length === 0 && <Empty>{data.upstream ? '暂无上游节点' : '正在读取节点…'}</Empty>}
        {visibleHealth.length > 0 && <ul className="item-list">{visibleHealth.map(node => {
          const active = sessions.filter(session => session.serverId === node.id).length;
          const limit = node.maxConcurrent ?? 0;
          return <li key={nodeKey(node)} className="health-row">
            <div className="min-w-0"><div className="pills mb-1"><strong>{node.name}</strong><RouteMode mode={node.playbackMode} fallback={data.status?.playbackMode} /></div>
              <div className="mono muted truncate" title={node.url}>{node.url}</div>
              <div className="health-capacity"><span className="mono">{playback ? active : '—'} 活跃 · {capacityUsage(node)} 授权</span>
                {playback && limit > 0 && <progress value={Math.min(active, limit)} max={limit} aria-label={node.name + '播放容量'} />}</div>
            </div>
            <div className="health-state"><Health node={node} /><Keepalive activity={activity} id={node.id} /></div>
            <IconButton label={'测活 ' + node.name} disabled={busy} onClick={() => void reconnect([node])}><RefreshCw /></IconButton>
          </li>;
        })}</ul>}
        {hiddenCount > 0 && <div className="health-footer">
          <Button variant="ghost" aria-expanded={expanded} onClick={() => setExpanded(value => !value)}>
            {expanded ? <>收起其余节点 <ChevronUp /></> : <>展开其余 <span className="mono">{hiddenCount}</span> 个节点 <ChevronDown /></>}
          </Button>
          <span className="muted mono">{issueCount ? `${issueCount} 个异常优先` : `共 ${nodes.length} 个节点`}</span>
        </div>}
      </Section>
      <div className="overview-aside">
        <Section title="正在播放">
          {!sessions.length && <Empty>{playback ? '当前没有活跃会话' : '正在读取活跃会话…'}</Empty>}
          <ul className="item-list">{sessions.map((session, index) => <li className="play-row" key={(session.playSessionId || session.itemId || session.userId) + ':' + index}>
            <div className="play-icon"><Play /></div><div className="min-w-0"><strong>{session.itemTitle || '未知媒体'}</strong>
              <div className="muted mt-1">{[session.username, session.client, session.deviceName].filter(Boolean).join(' · ') || '未知设备'}</div></div>
            <div className="pills play-pills">{session.serverName && <Pill tone="accent">{session.serverName}</Pill>}{session.provisional && <Pill tone="warn">待确认</Pill>}</div>
          </li>)}</ul>
        </Section>
        <Section title="最近异常事件" action={<Button variant="ghost" onClick={logs}>查看日志 <ArrowRight /></Button>}>
          {!recent.length && <Empty>{data['logs?limit=500'] ? '暂无 WARN 或 ERROR 事件' : '正在读取日志…'}</Empty>}
          <ul className="item-list">{recent.map((log, index) => <li className="event-row" key={index}>
            <Pill tone={log.level.toUpperCase() === 'ERROR' ? 'bad' : 'warn'}>{log.level.toUpperCase()}</Pill>
            <div className="min-w-0"><p className="event-message mono" title={log.message}>{log.message}</p><time className="mono muted">{log.timestamp}</time></div>
          </li>)}</ul>
        </Section>
      </div>
    </div>
  </>;
}
