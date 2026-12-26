import { useEffect, useRef, useState } from 'react';
import { Plus } from 'lucide-react';
import { Button, DialogActions, Empty, Field, Menu, Modal, Notice, Pill, Toggle } from './components/ui';
import { errorText, isCancelled } from './api';
import { capacityError, capacityUsage, formatTime, hiddenPatch, isCapacityConflict, nodePath, userForm, userPath, userPayload, type HiddenLibraries, type Library, type LibraryGroup, type MutationResult, type Upstream, type User, type UserPasswordMode } from './model';
import { reportMutation, usePanel } from './state';

export function Users() {
  const { data, session, busy, confirm, mutate, notify, refresh } = usePanel();
  const [editor, setEditor] = useState<{ user?: User } | null>(null);
  const [libraries, setLibraries] = useState<{ user?: User } | null>(null);
  const nodes = data.upstream ?? [];
  async function change(user: User, remove: boolean) {
    await mutate(async () => {
      try {
        const result = await session.api<MutationResult>(userPath(user), remove ? { method: 'DELETE' } : { method: 'PUT', body: { enabled: !user.enabled } });
        reportMutation(result, notify, remove ? '用户已删除' : '用户状态已更新');
      } finally {
        await refresh('users', 'upstream');
      }
    });
  }
  return <>
    <div className="toolbar justify-end"><Button variant="primary" disabled={busy} onClick={() => setEditor({})}><Plus />添加用户</Button></div>
    <section className="card table-scroll"><table className="data-table user-table"><thead><tr>
      <th>用户名</th><th>授权节点</th><th>状态</th><th>续播保留</th><th>创建时间</th><th>操作</th>
    </tr></thead><tbody>
      <tr><td><div className="pills"><strong>管理员（我）</strong><Pill tone="accent">Admin</Pill></div>
        {data.settings?.adminUsername && <p className="muted mt-1">{data.settings.adminUsername}</p>}</td>
        <td>全部节点</td><td><Pill tone="good">启用</Pill></td><td className="mono muted" title="管理员继续播放由上游服务端维护" aria-label="管理员继续播放由上游服务端维护">—</td><td className="mono muted">—</td>
        <td><Button variant="ghost" disabled={busy || !data.upstream} onClick={() => setLibraries({})}>首页库显示</Button></td>
      </tr>
      {data.users?.map(user => <tr key={user.id}><td><strong>{user.username}</strong></td>
        <td><div className="pills">{user.allowedServers?.length ? user.allowedServers.map(id => <Pill key={id}>{nodes.find(node => node.id === id)?.name ?? id}</Pill>)
          : <span className="muted">无权限</span>}</div></td>
        <td><Pill tone={user.enabled ? 'good' : 'neutral'}>{user.enabled ? '启用' : '禁用'}</Pill></td>
        <td>{user.resumeRetentionDays && user.resumeRetentionDays > 0 ? <Pill>{user.resumeRetentionDays} 天</Pill> : <span className="muted">不限</span>}</td>
        <td className="mono muted whitespace-nowrap">{formatTime(user.createdAt)}</td><td><div className="row-actions">
          <Button variant="ghost" disabled={busy || !data.upstream} onClick={() => setEditor({ user })}>编辑</Button>
          <Button variant="ghost" disabled={busy || !data.upstream} onClick={() => setLibraries({ user })}>首页库</Button>
          <Menu name={user.username + '的操作'}>
            <Button disabled={busy} onClick={() => void change(user, false).catch(error => { if (!isCancelled(error)) notify(errorText(error), 'bad'); })}>{user.enabled ? '禁用' : '启用'}</Button>
            <Button className="danger-text" disabled={busy} onClick={() => confirm({
              title: '删除用户', message: '确认删除「' + user.username + '」？', run: () => change(user, true)
            })}>删除</Button>
          </Menu>
        </div></td></tr>)}
    </tbody></table>{!data.users?.length && <Empty>{data.users ? '尚无普通用户' : '正在读取普通用户…'}</Empty>}</section>
    {editor && <UserEditor user={editor.user} close={() => setEditor(null)} />}
    {libraries && <LibraryEditor user={libraries.user} close={() => setLibraries(null)} />}
  </>;
}

export async function loadLibraryGroups(nodes: Pick<Upstream, 'id' | 'index' | 'name'>[], hidden: HiddenLibraries,
  fetchLibraries: (path: string) => Promise<Library[]>, publish: (group: LibraryGroup) => void, signal: AbortSignal) {
  await Promise.all(nodes.map(async node => {
    const stored = hidden[node.id] ?? [];
    let group: LibraryGroup;
    try {
      const libraries = await fetchLibraries(nodePath(node) + '/libraries');
      group = { serverId: node.id, name: node.name, available: true, libraries, hiddenIds: stored.filter(id => libraries.some(library => library.id === id)) };
    } catch (error) {
      if (isCancelled(error)) return;
      group = { serverId: node.id, name: node.name, available: false, libraries: [], hiddenIds: stored };
    }
    if (!signal.aborted) publish(group);
  }));
}

function useLibraries(scope: Upstream[], initial: HiddenLibraries, administrator = false) {
  const { session } = usePanel();
  const hidden = useRef<HiddenLibraries>({ ...initial });
  const baselineLoaded = useRef(!administrator);
  const scopeKey = JSON.stringify(scope.map(({ id, index, name }) => ({ id, index, name })));
  const [state, setState] = useState<{ key: string; groups: LibraryGroup[]; loading: boolean; error: string }>({ key: '', groups: [], loading: true, error: '' });
  const [dirty, setDirty] = useState(false);
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    const controller = new AbortController();
    const signal = controller.signal;
    const nodes: Pick<Upstream, 'id' | 'index' | 'name'>[] = JSON.parse(scopeKey);
    setState({ key: scopeKey, groups: [], loading: true, error: '' });
    async function load() {
      try {
        if (!baselineLoaded.current) {
          const result = await session.api<{ hidden?: HiddenLibraries }>('home-libraries', { signal });
          if (signal.aborted) return;
          hidden.current = result.hidden ?? {};
          baselineLoaded.current = true;
        }
        await loadLibraryGroups(nodes, hidden.current, path => session.api<Library[]>(path, { signal }), group => {
          setState(previous => ({ ...previous, groups: [...previous.groups, group] }));
        }, signal);
      } catch (error) {
        if (!signal.aborted && !isCancelled(error)) setState(previous => ({ ...previous, error: errorText(error) }));
      } finally {
        if (!signal.aborted) setState(previous => ({ ...previous, loading: false }));
      }
    }
    void load();
    return () => controller.abort();
  }, [session, scopeKey, attempt]);

  const current = state.key === scopeKey;
  const groups = current ? scope.flatMap(node => state.groups.filter(group => group.serverId === node.id)) : [];
  function update(id: string, hiddenIds: string[]) {
    hidden.current[id] = hiddenIds;
    setDirty(true);
    setState(previous => ({ ...previous, groups: previous.groups.map(group => group.serverId === id ? { ...group, hiddenIds } : group) }));
  }
  return { groups, loading: !current || state.loading, error: state.error, update, dirty, retry: () => setAttempt(value => value + 1) };
}

function LibraryFields({ library, hasScope }: { library: ReturnType<typeof useLibraries>; hasScope: boolean }) {
  return <div className="fields">
    <p className="muted">勾选要从首页隐藏的上游媒体库。</p>
    {library.error && <Notice tone="bad">{library.error} <Button onClick={library.retry}>重试</Button></Notice>}
    {library.loading && <small className="muted" role="status">正在加载媒体库…</small>}
    {!hasScope && <p className="muted">未授权任何上游节点</p>}
    {library.groups.map(group => {
      const all = group.libraries.length > 0 && group.libraries.every(item => group.hiddenIds.includes(item.id));
      return <div className="form-card" key={group.serverId}><div className="form-card-header"><strong>{group.name}</strong>
        {group.available && group.libraries.length > 0 && <Button variant="ghost" onClick={() => library.update(group.serverId, all ? [] : group.libraries.map(item => item.id))}>{all ? '全不选' : '全选'}</Button>}</div>
        {group.available ? group.libraries.length ? group.libraries.map(item => <label className="checkbox-row" key={item.id}>
          <input type="checkbox" checked={group.hiddenIds.includes(item.id)} onChange={event => library.update(group.serverId,
            event.target.checked ? [...group.hiddenIds, item.id] : group.hiddenIds.filter(id => id !== item.id))} />
          <span>{item.name}</span>{item.collectionType && <small>{item.collectionType}</small>}</label>)
          : <p className="muted">暂无媒体库</p>
          : <p className="muted">媒体库不可用 · 已隐藏 <code>{group.hiddenIds.length}</code> 个库 <Button variant="ghost" disabled={library.loading} onClick={library.retry}>重试</Button></p>}
      </div>;
    })}
  </div>;
}

function UserEditor({ user, close }: { user?: User; close: () => void }) {
  const { session, data, refresh, notify, mutate, busy } = usePanel();
  const [form, setForm] = useState(() => userForm(user));
  const [mode, setMode] = useState<UserPasswordMode>(user ? 'keep' : 'set');
  const [error, setError] = useState('');
  const [errorSeq, setErrorSeq] = useState(0);
  const errorRef = useRef<HTMLDivElement>(null);
  useEffect(() => { if (error) errorRef.current?.scrollIntoView({ block: 'nearest' }); }, [error, errorSeq]);
  const nodes = data.upstream ?? [];
  const scope = user ? nodes.filter(node => form.allowedServers.includes(node.id)) : [];
  const library = useLibraries(scope, user?.hiddenLibraries ?? {});
  const blocked = Boolean(user && library.loading && library.dirty);
  async function save() {
    setError('');
    try {
      const hidden = user && !library.loading ? hiddenPatch(library.groups, form.allowedServers) : undefined;
      const body = userPayload(form, Boolean(user), mode, hidden);
      await mutate(async () => {
        const result = await session.api<MutationResult>(user ? userPath(user) : 'users', { method: user ? 'PUT' : 'POST', body });
        reportMutation(result, notify, '用户已保存');
        close();
        await refresh('users', 'upstream');
      });
    } catch (error) {
      if (isCancelled(error)) return;
      setError(capacityError(error, nodes));
      setErrorSeq(value => value + 1);
      if (isCapacityConflict(error) || (error instanceof Error && 'details' in error)) void refresh('users', 'upstream');
    }
  }
  return <Modal title={user ? '编辑用户' : '添加用户'} onClose={close} drawer busy={busy}>
    <form className="dialog-form" onSubmit={event => { event.preventDefault(); if (!blocked) void save(); }}>
      <div className="dialog-content fields">
        {error && <div ref={errorRef}><Notice tone="bad">{error}</Notice></div>}
        <Field label="用户名"><input value={form.username} autoComplete="off" maxLength={50} onChange={event => setForm({ ...form, username: event.target.value })} required /></Field>
        {user && <fieldset><legend>密码设置</legend><div className="password-options">
          {([['keep', '保持现有密码'], ['set', '设置新密码'], ['clear', '清空密码']] as const).map(([value, label]) =>
            <label key={value}><input type="radio" name="user-password-mode" value={value} checked={mode === value}
              onChange={() => { setMode(value); setForm({ ...form, password: '' }); }} />{label}</label>)}</div>
        </fieldset>}
        {(!user || mode === 'set') && <Field label={user ? '新密码' : '密码'} help={user ? '8–128 个字符' : '密码可留空。非空密码须为 8–128 个字符。'}>
          <input type="password" autoComplete="new-password" maxLength={128} value={form.password} onChange={event => setForm({ ...form, password: event.target.value })} />
        </Field>}
        {user && <Toggle label="启用用户" checked={form.enabled} onChange={enabled => setForm({ ...form, enabled })} />}
        <Toggle label="自动清理续播进度（关闭时不限）" checked={form.resumeRetentionEnabled} onChange={enabled => setForm({ ...form, resumeRetentionEnabled: enabled })} />
        {form.resumeRetentionEnabled && <Field label="保留天数" help="1–3650 天。超期将清除续播进度，保留已看和收藏状态。">
          <span className="input-unit"><input type="number" className="mono" min="1" max="3650" step="1" required value={form.resumeRetentionDays} onChange={event => setForm({ ...form, resumeRetentionDays: event.target.value })} /><span>天</span></span>
        </Field>}
        <fieldset className="form-card"><legend>授权节点</legend><p className="muted">不勾选任何节点时，用户无上游访问权限。</p>
          {nodes.map(node => {
            const full = Boolean(node.maxConcurrent && node.assignedUsers !== undefined && node.assignedUsers >= node.maxConcurrent);
            const originallyAssigned = user?.allowedServers?.includes(node.id);
            return <label className="checkbox-row" key={node.id}>
              <input type="checkbox" checked={form.allowedServers.includes(node.id)} onChange={event => setForm({ ...form, allowedServers: event.target.checked
                ? [...form.allowedServers, node.id] : form.allowedServers.filter(id => id !== node.id) })} />
              <span>{node.name}</span><code>{capacityUsage(node)}</code>{full && <Pill tone={originallyAssigned ? 'neutral' : 'warn'}>{originallyAssigned ? '已获授权' : '容量已满'}</Pill>}
            </label>;
          })}
        </fieldset>
        {user && <fieldset><legend>首页库显示</legend><LibraryFields library={library} hasScope={scope.length > 0} /></fieldset>}
        {blocked && <Notice>媒体库仍在加载。加载完成后可保存修改。</Notice>}
      </div>
      <div className="dialog-actions"><Button onClick={close} disabled={busy}>取消</Button>
        <Button type="submit" variant="primary" disabled={busy || blocked}>{busy ? '保存中…' : user ? '保存用户' : '创建用户'}</Button></div>
    </form>
  </Modal>;
}

function LibraryEditor({ user, close }: { user?: User; close: () => void }) {
  const { session, data, refresh, notify, mutate, busy } = usePanel();
  const nodes = (data.upstream ?? []).filter(node => !user || user.allowedServers?.includes(node.id));
  const library = useLibraries(nodes, user?.hiddenLibraries ?? {}, !user);
  const [error, setError] = useState('');
  async function save() {
    if (library.loading || library.error || !library.groups.some(group => group.available)) return;
    setError('');
    try {
      await mutate(async () => {
        const hidden = hiddenPatch(library.groups, nodes.map(node => node.id));
        const result = await session.api<MutationResult>(user ? userPath(user) : 'home-libraries', { method: 'PUT', body: user ? { hiddenLibraries: hidden } : { hidden } });
        reportMutation(result, notify, '首页库显示已保存');
        close();
        if (user) await refresh('users');
      });
    } catch (error) { if (!isCancelled(error)) setError(errorText(error)); }
  }
  return <Modal title="首页库显示" onClose={close} drawer busy={busy}>
    <form className="dialog-form" onSubmit={event => { event.preventDefault(); void save(); }}>
      <div className="dialog-content fields">{error && <Notice tone="bad">{error}</Notice>}
        <p className="muted">{user?.username ?? '管理员（我）'}</p><LibraryFields library={library} hasScope={nodes.length > 0} />
      </div><div className="dialog-actions"><Button onClick={close} disabled={busy}>取消</Button>
        <Button type="submit" variant="primary" disabled={busy || library.loading || Boolean(library.error) || !library.groups.some(group => group.available)}>{busy ? '保存中…' : '保存显示设置'}</Button></div>
    </form>
  </Modal>;
}
