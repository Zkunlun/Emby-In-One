import { useEffect, useState } from 'react';
import { GripVertical, Plus, Radio, RefreshCw } from 'lucide-react';
import { Button, DialogActions, Empty, Field, IconButton, Menu, Modal, Notice, Pill, SearchBox, Toggle } from './components/ui';
import { capacityError, capacityNumber, capacityUsage, customFields, followRedirectsLabel, formatTime, isCapacityConflict, isKeepaliveAlert, nodeKey, nodePath, proxyDisabled, redirectProxyHelp, spoofNames, upstreamForm, upstreamPayload, withPlayback, type Activity, type MutationResult, type PlaybackMode, type Spoof, type Upstream } from './model';
import { errorText, isCancelled } from './api';
import { reportMutation, usePanel } from './state';

export const filters = ['全部', '在线', '离线', '保活预警', '已禁用聚合'] as const;
export type UpstreamFilter = typeof filters[number];
export function Keepalive({ activity, id }: { activity?: Activity; id: string }) {
  if (!activity) return <span className="muted">—</span>;
  const item = activity.items?.find(item => item.serverId === id);
  if (!item || !item.keepaliveEnabled || item.status === 'disabled') return <Pill>未启用</Pill>;
  const tip = item.lastWatchAt
    ? `上次确认观影：${formatTime(item.lastWatchAt)}（周期 ${item.keepaliveDays ?? '—'} 天）`
    : item.baselineAt
      ? `起始基准：${formatTime(item.baselineAt)}（周期 ${item.keepaliveDays ?? '—'} 天）`
      : undefined;
  if (item.status === 'expired') {
    const overdue = item.remainingDays != null ? Math.abs(item.remainingDays) : null;
    return <Pill tone="bad" title={tip}>{overdue != null ? <>已过期 <span className="mono">{overdue}</span> 天</> : '已过期'}</Pill>;
  }
  if (item.status === 'today') return <Pill tone="warn" title={tip}>今日到期</Pill>;
  if (item.status === 'warning') {
    return <Pill tone="warn" title={tip}>{item.remainingDays != null ? <>剩 <span className="mono">{item.remainingDays}</span> 天</> : '临期'}</Pill>;
  }
  if (item.status === 'healthy') {
    return <Pill tone="good" title={tip}>{item.remainingDays != null ? <>剩 <span className="mono">{item.remainingDays}</span> 天</> : '正常'}</Pill>;
  }
  return <Pill title={tip}>暂无记录</Pill>;
}
export function Health({ node }: { node: Upstream }) {
  return <Pill tone={node.online ? 'good' : 'bad'} title={node.lastError || undefined}>
    <span className="dot" />{node.online ? '在线' : '离线'}{node.latencyMs != null && node.online && <span className="mono">· {node.latencyMs}ms</span>}
  </Pill>;
}
export function RouteMode({ mode, fallback }: { mode?: PlaybackMode; fallback?: PlaybackMode }) {
  return (mode || fallback) === 'redirect' ? <Pill tone="accent">直连</Pill> : <Pill>代理模式</Pill>;
}
export function useUpstreamActions() {
  const { session, refresh, mutate, notify } = usePanel();
  async function reconnect(nodes: Upstream[]) {
    await mutate(async () => {
      let failed = 0;
      let offline = 0;
      for (const node of nodes) {
        try {
          const result = await session.api<{ online?: boolean }>(nodePath(node) + '/reconnect', { method: 'POST' });
          if (result.online === false) offline++;
        } catch (error) {
          if (isCancelled(error) || nodes.length === 1) throw error;
          failed++;
        }
      }
      await refresh('upstream', 'upstream-activity', 'status');
      if (failed || offline) notify('测活完成，' + failed + ' 个请求失败，' + offline + ' 个节点离线。', 'warn');
      else notify('测活完成');
    }).catch(error => { if (!isCancelled(error)) notify(errorText(error), 'bad'); });
  }
  return { reconnect };
}
export function Upstreams({ filter, onFilter, edit }: { filter: UpstreamFilter; onFilter: (value: UpstreamFilter) => void; edit: (node?: Upstream) => void }) {
  const { data, session, busy, refresh, mutate, confirm, notify } = usePanel();
  const { reconnect } = useUpstreamActions();
  const [query, setQuery] = useState('');
  const [drag, setDrag] = useState<string | null>(null);
  const nodes = data.upstream ?? [];
  const visible = nodes.filter(node => {
    const matchesFilter = {
      全部: true, 在线: node.online, 离线: !node.online,
      保活预警: !!data['upstream-activity']?.items?.some(item => item.serverId === node.id && isKeepaliveAlert(item.status)),
      已禁用聚合: node.aggregationDisabled
    };
    return matchesFilter[filter] && (node.name + ' ' + node.url).toLowerCase().includes(query.trim().toLowerCase());
  });
  async function action(path: string, options: Parameters<typeof session.api>[1], message: string) {
    await mutate(async () => {
      try {
        reportMutation(await session.api<MutationResult>(path, options), notify, message);
      } finally {
        await refresh('upstream', 'upstream-activity', 'status', 'ua-library');
      }
    }).catch(error => { if (!isCancelled(error)) notify(errorText(error), 'bad'); });
  }
  function reorder(fromIndex: number, toIndex: number) {
    if (fromIndex < 0 || toIndex < 0 || toIndex >= nodes.length || fromIndex === toIndex) return;
    void action('upstream/reorder', { method: 'POST', body: { fromIndex, toIndex } }, '节点顺序已更新');
  }
  return <>
    <div className="toolbar"><div className="segments" aria-label="筛选节点">{filters.map(value =>
      <Button key={value} aria-pressed={value === filter} onClick={() => onFilter(value)}>{value}</Button>)}</div>
      <div className="tools"><SearchBox value={query} onChange={setQuery} label="搜索上游节点" />
        <Button disabled={busy || !nodes.length} onClick={() => void reconnect(nodes)}><Radio />全部测活</Button>
        <Button variant="primary" onClick={() => edit()}><Plus />添加节点</Button>
      </div>
    </div>
    <section className="card table-scroll"><table className="data-table upstream-table"><thead><tr>
      <th>节点</th><th>路由与伪装</th><th>并发 / 授权</th><th>健康与保活</th><th>操作</th>
    </tr></thead><tbody>{visible.map(node => {
      const index = nodes.indexOf(node);
      const profile = data['ua-library']?.find(profile => profile.id === node.residentProfileId);
      const proxy = data.proxies?.find(proxy => proxy.id === node.proxyId);
      const playing = data['playback/active']?.sessions?.filter(item => item.serverId === node.id).length;
      return <tr key={nodeKey(node)} data-dragging={drag === nodeKey(node)} onDragOver={event => { if (drag && !busy) event.preventDefault(); }}
        onDrop={event => { if (!drag) return; event.preventDefault(); reorder(nodes.findIndex(item => nodeKey(item) === drag), index); setDrag(null); }}>
        <td><div className="node-cell"><span className="drag-handle" draggable={!busy} title="拖动调整顺序，也可从操作菜单上移或下移"
          onDragStart={event => { event.dataTransfer.setData('text/plain', nodeKey(node)); event.dataTransfer.effectAllowed = 'move'; setDrag(nodeKey(node)); }}
          onDragEnd={() => setDrag(null)}><GripVertical aria-hidden="true" /></span>
          <div className="min-w-0"><div className="pills"><strong>{node.name}</strong>
            {node.priorityMetadata && <Pill tone="accent">元数据优先</Pill>}{node.aggregationDisabled && <Pill>不参与聚合</Pill>}
            {node.streamingUrlStates?.map((state, index) => <span key={index} className="stream-dot" data-state={state.state}
              title={state.url + ' · ' + ({ alive: '在线', dead: '离线', unknown: '待检查' }[state.state] ?? '待检查')} />)}
          </div><div className="mono truncate muted mt-1" title={node.url}>{node.url}</div></div>
        </div></td>
        <td><div className="pills"><RouteMode mode={node.playbackMode} fallback={data.status?.playbackMode} />
          {node.proxyId && <Pill>{proxy?.name ?? '已绑定代理'}</Pill>}
          <Pill>{profile?.name ?? spoofNames[node.spoofClient ?? 'none']}</Pill></div></td>
        <td><div className="mono whitespace-nowrap">{capacityUsage(node)}</div>
          {playing !== undefined && <small className="muted"><span className="mono">{playing}</span> 路播放</small>}</td>
        <td><Health node={node} /><div className="mt-1"><Keepalive activity={data['upstream-activity']} id={node.id} /></div></td>
        <td><div className="row-actions"><IconButton label="测活" disabled={busy} onClick={() => void reconnect([node])}><RefreshCw /></IconButton>
          <Button variant="ghost" disabled={busy} onClick={() => edit(node)}>编辑</Button>
          <Menu name={node.name + '的操作'}>
            <Button disabled={busy} onClick={() => void action(nodePath(node) + '/aggregation', { method: 'PATCH', body: { aggregationDisabled: !node.aggregationDisabled } }, '聚合设置已更新')}>
              {node.aggregationDisabled ? '启用聚合' : '禁用聚合'}</Button>
            {node.keepaliveEnabled && <Button disabled={busy} onClick={() => confirm({
              title: '标记已保号',
              message: '确认将「' + node.name + '」的保号计时重置为当前时间？这会暂缓该节点近期的提醒。',
              run: () => action(nodePath(node) + '/keepalive-reset', { method: 'POST' }, '已重置该节点保号计时')
            })}>标记已保号</Button>}
            <Button disabled={busy || index === 0} onClick={() => reorder(index, index - 1)}>上移</Button>
            <Button disabled={busy || index === nodes.length - 1} onClick={() => reorder(index, index + 1)}>下移</Button>
            <Button disabled={busy} className="danger-text" onClick={() => confirm({
              title: '删除上游节点', message: '确认删除「' + node.name + '」？',
              run: () => action(nodePath(node), { method: 'DELETE' }, '节点已删除')
            })}>删除</Button>
          </Menu>
        </div></td>
      </tr>;
    })}</tbody></table>{!visible.length && <Empty>{nodes.length ? '没有匹配的节点' : data.upstream ? '尚未添加上游节点' : '正在读取上游节点…'}</Empty>}</section>
  </>;
}

const drawerTabs = ['连接与路由', '伪装与代理', '并发与聚合'];
export function UpstreamEditor({ source, close }: { source?: Upstream; close: () => void }) {
  const { data, session, refresh, mutate, busy, notify } = usePanel();
  const [form, setForm] = useState(() => upstreamForm(source));
  const [tab, setTab] = useState(0);
  const [error, setError] = useState('');
  const update = <K extends keyof typeof form>(key: K, value: typeof form[K]) => setForm(previous => ({ ...previous, [key]: value }));
  const assigned = source ? (data.upstream ?? []).find(node => nodeKey(node) === nodeKey(source))?.assignedUsers : 0;
  const profiles = data['ua-library'] ?? [];
  const depsLoading = data['ua-library'] === undefined || data.proxies === undefined;
  useEffect(() => {
    const missing: ('ua-library' | 'proxies')[] = [];
    if (data['ua-library'] === undefined) missing.push('ua-library');
    if (data.proxies === undefined) missing.push('proxies');
    if (missing.length) void refresh(...missing);
  }, [data['ua-library'], data.proxies, refresh]);
  async function save() {
    setError('');
    if (form.spoofClient === 'resident' && data['ua-library'] === undefined) {
      setError('常驻 UA 库仍在加载中，请稍后再保存。');
      return;
    }
    try {
      const payload = upstreamPayload(form, profiles);
      await mutate(async () => {
        const result = await session.api<MutationResult>(source ? nodePath(source) : 'upstream', { method: source ? 'PUT' : 'POST', body: payload });
        reportMutation(result, notify, '节点已保存');
        close();
        await refresh('upstream', 'upstream-activity', 'status', 'ua-library');
      });
    } catch (error) {
      if (isCancelled(error)) return;
      setError(capacityError(error, data.upstream ?? []));
      if (isCapacityConflict(error) || (error instanceof Error && 'details' in error)) void refresh('upstream', 'status');
    }
  }
  return <Modal title={source ? '编辑上游节点' : '添加上游节点'} onClose={close} drawer busy={busy}>
    <form className="dialog-form" noValidate onSubmit={event => { event.preventDefault(); void save(); }}>
      <div className="dialog-content">
        <div className="segments mb-5" aria-label="节点配置分区">{drawerTabs.map((name, index) =>
          <Button key={name} aria-pressed={tab === index} onClick={() => setTab(index)}>{name}</Button>)}</div>
        {error && <Notice tone="bad">{error}</Notice>}
        <div className="fields" hidden={tab !== 0}>
          <Field label="节点名称"><input value={form.name} onChange={event => update('name', event.target.value)} /></Field>
          <Field label="上游地址"><input className="mono" type="text" inputMode="url" placeholder="https://emby.example.com" value={form.url} onChange={event => update('url', event.target.value)} /></Field>
          <Field label="媒体流地址" help="可选。每行一个 URL，按顺序尝试。"><textarea rows={3} className="mono" value={form.streamingUrlsText} onChange={event => update('streamingUrlsText', event.target.value)} /></Field>
          <div className="form-grid"><Field label="播放路由"><select value={form.playbackMode} onChange={event => setForm(previous => withPlayback(previous, event.target.value as PlaybackMode))}>
            <option value="">全局默认</option><option value="proxy">代理模式</option><option value="redirect">直连模式</option>
          </select></Field><Field label={followRedirectsLabel} help="控制 EIO 是否请求上游返回的重定向地址。"><select value={String(form.followRedirects)} onChange={event => update('followRedirects', event.target.value === 'true')}>
            <option value="true">跟随</option><option value="false">不跟随</option>
          </select></Field></div>
          <Field label="认证方式"><select value={form.authType} onChange={event => update('authType', event.target.value as typeof form.authType)}>
            <option value="password">用户名 / 密码</option><option value="apiKey">API Key</option>
          </select></Field>
          {form.authType === 'password' ? <div className="form-grid">
            <Field label="用户名"><input autoComplete="off" value={form.username} onChange={event => update('username', event.target.value)} /></Field>
            <Field label="密码" help="上游账号未设密码时可留空。"><input type="password" autoComplete="new-password" value={form.password} onChange={event => update('password', event.target.value)} /></Field>
          </div> : <Field label="API Key"><input type="password" className="mono" autoComplete="off" value={form.apiKey} onChange={event => update('apiKey', event.target.value)} /></Field>}
        </div>
        <div className="fields" hidden={tab !== 1}>
          <Field label="客户端伪装"><select value={form.spoofClient} onChange={event => update('spoofClient', event.target.value as Spoof)}>
            {Object.entries(spoofNames).map(([value, label]) => <option value={value} key={value}>{label}</option>)}
          </select></Field>
          {form.spoofClient === 'resident' && <Field label="常驻 UA 配置" help={depsLoading ? '正在加载常驻 UA 库…' : undefined}><select disabled={data['ua-library'] === undefined} value={form.residentProfileId} onChange={event => update('residentProfileId', event.target.value)}>
            <option value="">{data['ua-library'] === undefined ? '加载中…' : '选择常驻 UA 配置'}</option>{profiles.map(profile => <option value={profile.id} key={profile.id}>{profile.name}</option>)}
          </select></Field>}
          {form.spoofClient === 'custom' && <div className="form-grid">{customFields.map(([key, label]) =>
            <Field label={label} key={key}><input className="mono" value={form[key]} onChange={event => update(key, event.target.value)} /></Field>)}</div>}
          <Field label="网络代理" help={proxyDisabled(form.playbackMode) ? redirectProxyHelp : undefined}>
            <select disabled={proxyDisabled(form.playbackMode)} value={form.proxyId ?? ''} onChange={event => update('proxyId', event.target.value || null)}>
              <option value="">不使用</option>{data.proxies?.map(proxy => <option value={proxy.id} key={proxy.id}>{proxy.name}</option>)}
            </select>
          </Field>
        </div>
        <div className="fields" hidden={tab !== 2}>
          <Field label="同播数量限制" help={<>已授权 <span className="mono">{capacityNumber(assigned)}</span> 人。0 表示不限，管理员不占名额。</>}>
            <input type="number" className="mono" min="0" step="1" value={form.maxConcurrent} onChange={event => update('maxConcurrent', event.target.value)} />
          </Field>
          <Toggle label="元数据优先" checked={form.priorityMetadata} onChange={value => update('priorityMetadata', value)} />
          <Toggle label="不参与聚合" checked={form.aggregationDisabled} onChange={value => update('aggregationDisabled', value)} />
          <Toggle label="开启保号提醒" checked={form.keepaliveEnabled} onChange={value => setForm(previous => ({ ...previous, keepaliveEnabled: value }))} />
          {form.keepaliveEnabled && <Field label="保号周期" help="1–365 天。到期前 3 天起每天北京时间 21:00 通过 Telegram 提醒；过期仅提醒，不影响节点运行。">
            <span className="input-unit"><input type="number" className="mono" min="1" max="365" step="1" required placeholder="例如 20"
              value={form.keepaliveDays} onChange={event => update('keepaliveDays', event.target.value)} /><span>天</span></span>
          </Field>}
        </div>
      </div>
      <DialogActions close={close} busy={busy} label="保存节点" />
    </form>
  </Modal>;
}
