import { useId, useRef, useState } from 'react';
import { Copy, Plus, Radio, Smartphone } from 'lucide-react';
import { Button, DialogActions, Empty, Field, IconButton, Modal, Notice, Pill, Section } from './components/ui';
import { errorText, isCancelled } from './api';
import { type Identity, type MutationResult, type NetworkTab, type Proxy, type ProxyResult } from './model';
import { copyText, reportMutation, usePanel } from './state';

type UAForm = Identity & { name: string };
const fields = [
  ['name', '名称', 100], ['userAgent', 'User-Agent', 512], ['client', '客户端', 128],
  ['clientVersion', '客户端版本', 64], ['deviceName', '设备名称', 128], ['deviceId', '设备 ID', 128]
] as const;
const proxyDefault = 'https://www.google.com';
const proxyPath = (id: string) => 'proxies/' + encodeURIComponent(id);
const uaPath = (id: string) => 'ua-library/' + encodeURIComponent(id);

export function uaForm(identity?: Partial<UAForm>): UAForm {
  return {
    name: identity?.name ?? (identity?.deviceName || identity?.client || ''), userAgent: identity?.userAgent ?? '',
    client: identity?.client ?? '', clientVersion: identity?.clientVersion ?? '', deviceName: identity?.deviceName ?? '',
    deviceId: identity?.deviceId ?? ''
  };
}

export function Network({ tab, navigate }: { tab: NetworkTab; navigate: (tab: NetworkTab) => void }) {
  const { data, session, busy, mutate, confirm, notify, refresh } = usePanel();
  const [ua, setUA] = useState<{ values?: UAForm; id?: string } | null>(null);
  const [proxyOpen, setProxyOpen] = useState(false);
  const identity = data['client-info'];
  const profiles = data['ua-library'] ?? [];
  const proxies = data.proxies ?? [];
  async function remove(path: string, resource: 'ua-library' | 'proxies', message: string) {
    await mutate(async () => {
      const result = await session.api<MutationResult>(path, { method: 'DELETE' });
      reportMutation(result, notify, message);
      await refresh(resource, 'upstream');
    });
  }
  return <>
    <div className="toolbar"><div className="segments" aria-label="网络配置分区">
      <Button aria-pressed={tab === 'ua'} onClick={() => navigate('ua')}>常驻 UA 库</Button>
      <Button aria-pressed={tab === 'proxies'} onClick={() => navigate('proxies')}>网络代理</Button>
    </div>
      {tab === 'ua' ? <Button variant="primary" disabled={busy} onClick={() => setUA({})}><Plus />添加 UA 配置</Button>
        : proxies.length > 0 && <Button variant="primary" disabled={busy} onClick={() => setProxyOpen(true)}><Plus />添加代理</Button>}
    </div>
    {tab === 'ua' ? <>
      <section className="capture-banner card"><div className="capture-icon"><Smartphone /></div>
        <div className="min-w-0"><h2>{identity ? '已捕获客户端身份' : '尚未捕获客户端身份'}</h2>
          {identity && <div className="muted truncate">{identity.deviceName || '未知设备'} · {identity.client} <span className="mono">{identity.clientVersion}</span></div>}
          {identity?.userAgent && <div className="mono muted truncate" title={identity.userAgent}>{identity.userAgent}</div>}
        </div>
        {identity && <div className="tools"><IconButton label="复制客户端 UA" disabled={!identity.userAgent} onClick={() => void copyText(identity.userAgent, notify, 'UA')}><Copy /></IconButton>
          <Button disabled={busy} onClick={() => setUA({ values: uaForm(identity) })}>存入 UA 库</Button></div>}
      </section>
      <section className="card table-scroll"><table className="data-table ua-table"><colgroup><col /><col className="ua-column" /><col /><col /></colgroup>
        <thead><tr><th>名称与客户端</th><th>User-Agent</th><th>使用节点</th><th>操作</th></tr></thead>
        <tbody>{profiles.map(profile => <tr key={profile.id}><td><strong>{profile.name}</strong><div className="muted">{profile.client} <span className="mono">{profile.clientVersion}</span></div></td>
          <td><div className="ua-cell"><code tabIndex={0} className="truncate" title={profile.userAgent}>{profile.userAgent}</code>
            <IconButton label={'复制 UA ' + profile.name} onClick={() => void copyText(profile.userAgent, notify, 'UA')}><Copy /></IconButton></div></td>
          <td><div className="pills">{profile.usedBy?.length ? profile.usedBy.map(node => <Pill key={node.serverId}>{node.serverName}</Pill>) : <span className="muted">未使用</span>}</div></td>
          <td><div className="row-actions"><Button variant="ghost" disabled={busy} onClick={() => setUA({ values: uaForm(profile), id: profile.id })}>编辑</Button>
            <span title={profile.usedBy?.length ? '仍有上游节点使用此 UA 配置' : undefined} tabIndex={profile.usedBy?.length ? 0 : undefined}>
              <Button variant="ghost" disabled={busy || Boolean(profile.usedBy?.length)} onClick={() => confirm({
                title: '删除常驻 UA 配置', message: '确认删除「' + profile.name + '」？', run: () => remove(uaPath(profile.id), 'ua-library', 'UA 配置已删除')
              })}>删除</Button>
            </span></div></td></tr>)}</tbody></table>
        {!profiles.length && <Empty>{data['ua-library'] ? '尚无常驻 UA 配置' : '正在读取常驻 UA 库…'}</Empty>}
      </section>
    </> : proxies.length ? <div className="proxy-list">{proxies.map(proxy => <ProxyCard key={proxy.id} proxy={proxy} remove={() => confirm({
      title: '删除网络代理', message: '确认删除「' + proxy.name + '」？请确认绑定的上游节点仍可连接。',
      run: () => remove(proxyPath(proxy.id), 'proxies', '网络代理已删除')
    })} />)}</div> : <Section title="网络代理"><Empty><Radio /><p>{data.proxies ? '尚未添加网络代理' : '正在读取网络代理…'}</p>
      <Button variant="primary" disabled={busy} onClick={() => setProxyOpen(true)}><Plus />添加代理</Button></Empty></Section>}
    {ua && <UAEditor id={ua.id} values={ua.values} close={() => setUA(null)} />}
    {proxyOpen && <ProxyEditor close={() => setProxyOpen(false)} />}
  </>;
}
function UAEditor({ id, values, close }: { id?: string; values?: UAForm; close: () => void }) {
  const { session, refresh, busy, mutate, notify } = usePanel();
  const [form, setForm] = useState(() => values ?? uaForm());
  const [error, setError] = useState('');
  async function save() {
    setError('');
    if (Object.values(form).some(value => !value.trim())) { setError('请填写常驻 UA 配置的全部字段。'); return; }
    try {
      await mutate(async () => {
        await session.api(id ? uaPath(id) : 'ua-library', { method: id ? 'PUT' : 'POST', body: form });
        notify('UA 配置已保存');
        close();
        await refresh('ua-library', 'upstream');
      });
    } catch (error) { if (!isCancelled(error)) setError(errorText(error)); }
  }
  return <Modal title={id ? '编辑常驻 UA 配置' : '添加常驻 UA 配置'} onClose={close} busy={busy} drawer>
    <form className="dialog-form" onSubmit={event => { event.preventDefault(); void save(); }}>
      <div className="dialog-content fields">{error && <Notice tone="bad">{error}</Notice>}
        {fields.map(([key, label, maxLength]) => <Field key={key} label={label}>{key === 'userAgent'
          ? <textarea className="mono" rows={3} maxLength={maxLength} value={form[key]} onChange={event => setForm({ ...form, [key]: event.target.value })} required />
          : <input maxLength={maxLength} className={key === 'clientVersion' || key === 'deviceId' ? 'mono' : undefined}
            value={form[key]} onChange={event => setForm({ ...form, [key]: event.target.value })} required />}</Field>)}
      </div><DialogActions close={close} busy={busy} />
    </form>
  </Modal>;
}
function useProxyTest() {
  const { session } = usePanel();
  const [running, setRunning] = useState(false);
  const [result, setResult] = useState<ProxyResult | null>(null);
  const pending = useRef(false);
  async function test(body: { proxyId?: string; proxyUrl?: string; targetUrl: string }) {
    if (pending.current) return;
    pending.current = true;
    setRunning(true);
    setResult(null);
    try {
      setResult(await session.api<ProxyResult>('proxies/test', { method: 'POST', body }));
    } catch (error) {
      if (!isCancelled(error)) setResult({ success: false, error: errorText(error) });
    } finally {
      pending.current = false;
      setRunning(false);
    }
  }
  return { result, running, test, clear: () => setResult(null) };
}
function ProxyOutcome({ result }: { result: ProxyResult | null }) {
  if (!result) return null;
  return <Notice tone={result.success ? 'good' : 'bad'}>{result.success ? <>连接成功 · <code>{result.latency ?? '—'}ms</code> · <code>HTTP {result.statusCode ?? '—'}</code></>
    : <>连接失败 · {result.error || 'HTTP ' + (result.statusCode ?? '—')}</>}</Notice>;
}
function ProxyCard({ proxy, remove }: { proxy: Proxy; remove: () => void }) {
  const { data, busy } = usePanel();
  const test = useProxyTest();
  const [targetUrl, setTarget] = useState(proxyDefault);
  const id = useId();
  const nodes = data.upstream?.filter(node => node.proxyId === proxy.id) ?? [];
  return <Section title={proxy.name} action={<Button variant="ghost" disabled={busy || test.running} onClick={remove}>删除</Button>}>
    <div className="section-body fields"><div className="pills"><code className="break-all">{proxy.url}</code><Pill>绑定 <code>{nodes.length}</code> 个节点</Pill></div>
      <form className="proxy-test-form" onSubmit={event => { event.preventDefault(); void test.test({ proxyId: proxy.id, targetUrl }); }}>
        <Field label="测试目标 URL"><input className="mono" type="url" value={targetUrl} list={id} disabled={test.running}
          onChange={event => { setTarget(event.target.value); test.clear(); }} required /></Field>
        <datalist id={id}><option value={proxyDefault}>Google</option>{nodes.map(node => <option value={node.url} key={node.id}>{node.name}</option>)}</datalist>
        <Button type="submit" disabled={test.running}><Radio />{test.running ? '测试中…' : '测试连通性'}</Button>
      </form><ProxyOutcome result={test.result} />
    </div>
  </Section>;
}
function ProxyEditor({ close }: { close: () => void }) {
  const { session, refresh, busy, mutate, notify } = usePanel();
  const [name, setName] = useState('');
  const [url, setURL] = useState('');
  const [targetUrl, setTarget] = useState(proxyDefault);
  const [error, setError] = useState('');
  const test = useProxyTest();
  async function save() {
    setError('');
    try {
      await mutate(async () => {
        await session.api('proxies', { method: 'POST', body: { name, url } });
        notify('网络代理已添加');
        close();
        await refresh('proxies');
      });
    } catch (error) { if (!isCancelled(error)) setError(errorText(error)); }
  }
  return <Modal title="添加网络代理" onClose={close} busy={busy || test.running}>
    <form className="dialog-form" onSubmit={event => { event.preventDefault(); void save(); }}>
      <div className="dialog-content fields">{error && <Notice tone="bad">{error}</Notice>}
        <Field label="代理显示名称"><input value={name} onChange={event => setName(event.target.value)} required /></Field>
        <Field label="代理 URL"><input className="mono" type="url" placeholder="http://proxy.example.com:8080" value={url} disabled={test.running}
          onChange={event => { setURL(event.target.value); test.clear(); }} required /></Field>
        <Field label="测试目标 URL"><input className="mono" type="url" value={targetUrl} disabled={test.running}
          onChange={event => { setTarget(event.target.value); test.clear(); }} /></Field>
        <ProxyOutcome result={test.result} />
      </div>
      <DialogActions close={close} busy={busy || test.running} label="添加代理">
        <Button disabled={!url.trim() || !targetUrl.trim() || busy || test.running} onClick={() => void test.test({ proxyUrl: url, targetUrl })}>测试连接</Button>
      </DialogActions>
    </form>
  </Modal>;
}
