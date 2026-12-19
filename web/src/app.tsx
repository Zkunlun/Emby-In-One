import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { ArrowRight, Command, Layers3, LayoutDashboard, LogOut, Menu as MenuIcon, Moon, Network as NetworkIcon, Plus, RefreshCw, Server, Settings as SettingsIcon, Sun, Terminal, Users as UsersIcon, X } from 'lucide-react';
import { createSession, errorText, isCancelled, type Api } from './api';
import { Button, Field, IconButton, Modal, Notice, Pill } from './components/ui';
import { parseHash, nodeKey, type NetworkTab, type Page, type Status, type Upstream } from './model';
import { PanelContext, createOperationLock, useResources, type Confirmation, type Resource, type Tone } from './state';
import { Overview } from './overview';
import { Logs } from './logs';
import { Upstreams, UpstreamEditor, type UpstreamFilter } from './upstreams';
import { Network } from './network';
import { Users } from './users';
import { Credentials, Settings } from './settings';

const sections = [
  { title: '监控', pages: ['overview', 'logs'] },
  { title: '路由', pages: ['upstreams', 'network'] },
  { title: '系统', pages: ['users', 'settings'] }
] as const;
const pageInfo = {
  overview: { name: '概览', icon: LayoutDashboard, subtitle: '查看上游健康、活跃播放和近期异常。' },
  logs: { name: '运行日志', icon: Terminal, subtitle: '查看实时服务日志并按级别或关键词筛选。' },
  upstreams: { name: '上游节点', icon: Server, subtitle: '管理连接、播放路由和聚合顺序。' },
  network: { name: 'UA 与代理', icon: NetworkIcon, subtitle: '管理常驻客户端标识和 HTTP 网络代理。' },
  users: { name: '用户与媒体库', icon: UsersIcon, subtitle: '管理上游授权与首页媒体库显示。' },
  settings: { name: '全局设置', icon: SettingsIcon, subtitle: '配置播放默认值、超时和保活提醒。' }
} satisfies Record<Page, { name: string; icon: typeof Server; subtitle: string }>;
const resources: Record<Page, Resource[]> = {
  overview: ['upstream', 'upstream-activity', 'logs?limit=500'],
  logs: [],
  upstreams: ['upstream', 'upstream-activity', 'ua-library', 'proxies'],
  network: ['ua-library', 'proxies', 'client-info', 'upstream'],
  users: ['users', 'upstream', 'settings'],
  settings: ['settings']
};

function Brand() { return <span className="brand"><span className="brand-mark"><Layers3 aria-hidden="true" /></span><strong>Emby-In-One</strong></span>; }
type Theme = 'dark' | 'light';
function ThemeButton({ theme, toggle }: { theme: Theme; toggle: () => void }) {
  return <Button variant="ghost" aria-label={theme === 'dark' ? '切换至浅色主题' : '切换至深色主题'} onClick={toggle}>
    {theme === 'dark' ? <Moon /> : <Sun />}{theme === 'dark' ? '深色' : '浅色'}
  </Button>;
}

export function App() {
  const [status, setStatus] = useState<Status | null | undefined>(undefined);
  const [loginError, setLoginError] = useState('');
  const [generation, setGeneration] = useState(0);
  const [theme, setTheme] = useState<Theme>(() => localStorage.getItem('eio_theme') === 'light' ? 'light' : 'dark');
  const [session] = useState(() => createSession(localStorage, () => {
    setStatus(null);
    setLoginError('');
    setGeneration(value => value + 1);
  }));
  useEffect(() => {
    document.documentElement.dataset.theme = theme;
    localStorage.setItem('eio_theme', theme);
  }, [theme]);
  useEffect(() => {
    if (!session.hasToken()) { setStatus(null); return; }
    void session.api<Status>('status').then(setStatus).catch(error => {
      if (isCancelled(error)) return;
      setStatus(null);
      setLoginError('暂时无法验证管理会话 · ' + errorText(error));
    });
  }, [session]);
  const toggle = useCallback(() => setTheme(theme => theme === 'dark' ? 'light' : 'dark'), []);
  if (status === undefined) return <main className="login-layout"><div className="login-card card"><Brand /><p role="status" className="muted">正在验证会话…</p></div></main>;
  if (!status) return <Login key={generation} session={session} error={loginError} setError={setLoginError} authenticated={setStatus} theme={theme} toggle={toggle} />;
  return <Panel initialStatus={status} session={session} theme={theme} toggle={toggle} />;
}

function Login({ session, error, setError, authenticated, theme, toggle }: {
  session: Api; error: string; setError: (value: string) => void; authenticated: (status: Status) => void; theme: Theme; toggle: () => void;
}) {
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [pending, setPending] = useState(false);
  const lock = useRef(createOperationLock());
  async function login() {
    if (!lock.current.acquire()) return;
    setPending(true);
    setError('');
    try {
      await session.login(username, password);
      try { authenticated(await session.api<Status>('status')); }
      catch {
        if (session.hasToken()) void session.logout();
        setError('无法验证管理员权限，请确认登录账户或稍后重试。');
      }
    } catch (error) {
      if (!isCancelled(error)) setError(errorText(error));
    } finally {
      setPassword('');
      setPending(false);
      lock.current.release();
    }
  }
  return <main className="login-layout">
    <div className="login-theme"><ThemeButton theme={theme} toggle={toggle} /></div>
    <form className="login-card card fields" onSubmit={event => { event.preventDefault(); void login(); }}>
      <Brand /><div><h1>登录管理面板</h1></div>
      {error && <Notice tone="bad">{error}</Notice>}
      <Field label="用户名"><input required autoComplete="username" value={username} disabled={pending} onChange={event => setUsername(event.target.value)} /></Field>
      <Field label="密码"><input type="password" autoComplete="current-password" value={password} disabled={pending} onChange={event => setPassword(event.target.value)} /></Field>
      <Button type="submit" variant="primary" disabled={pending}>{pending ? '登录中…' : '登录'}<ArrowRight /></Button>
    </form>
  </main>;
}

function Panel({ session, initialStatus, theme, toggle }: { session: Api; initialStatus: Status; theme: Theme; toggle: () => void }) {
  const [route, setRoute] = useState(() => parseHash(window.location.hash));
  const [filter, setFilter] = useState<UpstreamFilter>('全部');
  const [editor, setEditor] = useState<{ source?: Upstream } | null>(null);
  const [credentials, setCredentials] = useState(false);
  const [palette, setPalette] = useState(false);
  const [mobile, setMobile] = useState(false);
  const [confirmation, setConfirmation] = useState<Confirmation | null>(null);
  const [toasts, setToasts] = useState<{ id: number; message: string; tone: Tone }[]>([]);
  const [busy, setBusy] = useState(false);
  const [refreshing, setRefreshing] = useState(false);
  const locks = useRef(createOperationLock());
  const toastIDs = useRef(0);
  const toastTimers = useRef(new Map<number, ReturnType<typeof setTimeout>>());
  const heading = useRef<HTMLHeadingElement>(null);
  const { data, errors, refresh, invalidate, set } = useResources(session);
  const { page, tab } = route;
  const pageDetails = pageInfo[page];

  useEffect(() => { set('status', initialStatus); }, [set, initialStatus]);
  useEffect(() => { void refresh(...resources[page]); }, [page, refresh]);
  useEffect(() => {
    function update() { setRoute(parseHash(window.location.hash)); }
    if (!window.location.hash) window.history.replaceState(null, '', '#/overview');
    window.addEventListener('hashchange', update);
    return () => window.removeEventListener('hashchange', update);
  }, []);
  useEffect(() => {
    window.scrollTo(0, 0);
    heading.current?.focus({ preventScroll: true });
  }, [page]);
  useEffect(() => {
    let done = false;
    let timer: ReturnType<typeof setTimeout>;
    async function poll() {
      if (!document.hidden) await refresh('playback/active');
      if (!done) timer = setTimeout(() => void poll(), 5_000);
    }
    void poll();
    return () => { done = true; clearTimeout(timer); };
  }, [refresh]);
  useEffect(() => {
    function key(event: KeyboardEvent) {
      if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 'k' && !document.querySelector('dialog[open]')) {
        event.preventDefault();
        setPalette(true);
      }
    }
    window.addEventListener('keydown', key);
    return () => window.removeEventListener('keydown', key);
  }, []);
  useEffect(() => {
    const timers = toastTimers.current;
    return () => { timers.forEach(timer => clearTimeout(timer)); timers.clear(); };
  }, []);

  function navigate(target: Page, nextTab: NetworkTab = 'ua') {
    window.location.hash = '#/' + target + (target === 'network' && nextTab === 'proxies' ? '/proxies' : '');
    setRoute({ page: target, tab: nextTab });
    setMobile(false);
  }
  function openUpstream(source?: Upstream) {
    navigate('upstreams');
    setEditor({ source });
  }
  function dismiss(id: number) {
    clearTimeout(toastTimers.current.get(id));
    toastTimers.current.delete(id);
    setToasts(previous => previous.filter(toast => toast.id !== id));
  }
  const notify = useCallback((message: string, tone: Tone = 'good') => {
    const id = ++toastIDs.current;
    setToasts(previous => [...previous, { id, message, tone }].slice(-5));
    toastTimers.current.set(id, setTimeout(() => dismiss(id), tone === 'good' ? 4_500 : 8_000));
  }, []);
  const mutate = useCallback(async <T,>(task: () => Promise<T>) => {
    if (!locks.current.acquire()) return;
    invalidate();
    setBusy(true);
    try { return await task(); }
    finally {
      locks.current.release();
      setBusy(false);
    }
  }, [invalidate]);
  const services = useMemo(() => ({ session, data, refresh, busy, mutate, notify, confirm: setConfirmation }), [session, data, refresh, busy, mutate, notify]);
  async function refreshPage() {
    setRefreshing(true);
    await refresh('status', 'playback/active', ...resources[page]);
    setRefreshing(false);
  }
  const version = data.status?.version;
  const offline = data.upstream?.filter(node => !node.online).length ?? 0;
  const active = data['playback/active']?.count ?? 0;
  const failed = [...resources[page], 'status', 'playback/active'].filter(key => errors[key as Resource]);
  function navItems() {
    return <nav className="sidebar-nav" aria-label="管理面板导航">
      <button type="button" className="palette-trigger" onClick={() => { setMobile(false); setPalette(true); }}><Command /><span>快速跳转</span><kbd>Ctrl K</kbd></button>
      {sections.map(section => <div className="nav-group" key={section.title}><p>{section.title}</p>{section.pages.map(target => {
        const item = pageInfo[target];
        return <a key={target} href={'#/' + target} aria-current={page === target ? 'page' : undefined}
          onClick={event => {
            if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
            event.preventDefault();
            if (target === 'upstreams') setFilter('全部');
            navigate(target);
          }}><item.icon aria-hidden="true" /><span>{item.name}</span>
          {target === 'overview' && active > 0 && <Pill tone="good"><code>{active}</code></Pill>}
          {target === 'upstreams' && offline > 0 && <Pill tone="bad"><code>{offline}</code></Pill>}
        </a>;
      })}</div>)}
    </nav>;
  }
  function navFooter() {
    return <div className="sidebar-footer">
      <div className="sidebar-meta">{version && <Pill title={version}><code>{/^\d/.test(version) ? 'v' + version : version}</code></Pill>}<ThemeButton theme={theme} toggle={toggle} /></div>
      <Button variant="ghost" className="logout" onClick={() => void session.logout()}><LogOut />退出登录</Button>
    </div>;
  }
  const views: Record<Page, ReactNode> = {
    overview: <Overview offline={() => { setFilter('离线'); navigate('upstreams'); }} upstreams={() => { setFilter('全部'); navigate('upstreams'); }} logs={() => navigate('logs')} />,
    logs: <Logs />, upstreams: <Upstreams filter={filter} onFilter={setFilter} edit={openUpstream} />,
    network: <Network tab={tab} navigate={next => navigate('network', next)} />, users: <Users />,
    settings: <Settings openCredentials={() => setCredentials(true)} />
  };
  return <PanelContext.Provider value={services}>
    <div className="app-shell">
      <aside className="sidebar"><Brand />{navItems()}{navFooter()}</aside>
      <div className="mobile-bar"><IconButton label="打开导航" onClick={() => setMobile(true)}><MenuIcon /></IconButton><Brand />
        <IconButton label="快速跳转" onClick={() => setPalette(true)}><Command /></IconButton></div>
      <main className="main-content">
        <header className="page-heading"><div><h1 ref={heading} tabIndex={-1}>{pageDetails.name}</h1><p>{pageDetails.subtitle}</p></div>
          {page === 'overview' && <div className="tools">
            <Button disabled={refreshing} onClick={() => void refreshPage()}><RefreshCw className={refreshing ? 'spinner' : undefined} />刷新</Button>
            <Button variant="primary" onClick={() => { setFilter('全部'); openUpstream(); }}><Plus />添加节点</Button>
          </div>}
        </header>
        {failed.length > 0 && <Notice>部分管理信息读取失败。 <Button variant="ghost" disabled={refreshing} onClick={() => void refreshPage()}>重试刷新</Button></Notice>}
        {views[page]}
      </main>
    </div>
    {mobile && <Modal title="Emby-In-One" drawer onClose={() => setMobile(false)} label="管理面板导航">
      {navItems()}{navFooter()}
    </Modal>}
    {editor && <UpstreamEditor key={editor.source ? nodeKey(editor.source) : 'new'} source={editor.source} close={() => setEditor(null)} />}
    {credentials && data.settings && <Credentials username={data.settings.adminUsername} close={() => setCredentials(false)} />}
    {palette && <Palette close={() => setPalette(false)} navigate={navigate} toggle={toggle} nodes={data.upstream ?? []} edit={openUpstream} />}
    {confirmation && <Modal title={confirmation.title} onClose={() => setConfirmation(null)}>
      <div className="dialog-content">{confirmation.message}</div><div className="dialog-actions">
        <Button data-initial-focus onClick={() => setConfirmation(null)}>取消</Button>
        <Button variant="danger" disabled={busy} onClick={() => {
          const operation = confirmation.run;
          setConfirmation(null);
          void operation().catch(error => { if (!isCancelled(error)) notify(errorText(error), 'bad'); });
        }}>{confirmation.label ?? '删除'}</Button>
      </div>
    </Modal>}
    <div className="toast-stack">{toasts.map(toast => <div className={'toast notice-' + toast.tone} key={toast.id}>
      <span role={toast.tone === 'bad' ? 'alert' : 'status'}>{toast.message}</span>
      <IconButton label="关闭通知" onClick={() => dismiss(toast.id)}><X /></IconButton>
    </div>)}</div>
  </PanelContext.Provider>;
}

function Palette({ close, navigate, toggle, nodes, edit }: {
  close: () => void; navigate: (page: Page) => void; toggle: () => void; nodes: Upstream[]; edit: (node: Upstream) => void;
}) {
  const [query, setQuery] = useState('');
  const actions = [
    ...Object.entries(pageInfo).map(([key, item]) => ({ id: key, name: item.name, invoke: () => navigate(key as Page), icon: item.icon })),
    { id: 'theme', name: '切换主题', invoke: toggle, icon: Moon },
    ...nodes.map(node => ({ id: 'node-' + nodeKey(node), name: '编辑 · ' + node.name, invoke: () => edit(node), icon: Server }))
  ].filter(item => item.name.toLowerCase().includes(query.trim().toLowerCase()));
  function run(action: typeof actions[number]) { close(); action.invoke(); }
  return <Modal title="快速跳转" onClose={close}><div className="dialog-content fields">
    <input type="search" data-initial-focus aria-label="搜索页面和节点" placeholder="搜索页面和节点" value={query}
      onChange={event => setQuery(event.target.value)} onKeyDown={event => {
        if (event.key === 'Enter' && actions[0]) { event.preventDefault(); run(actions[0]); }
        if (event.key === 'ArrowDown') { event.preventDefault(); event.currentTarget.parentElement?.querySelector('button')?.focus(); }
      }} />
    <div className="palette-list">{actions.length ? actions.map(action => <Button key={action.id} variant="ghost" onClick={() => run(action)}><action.icon />{action.name}<ArrowRight /></Button>)
      : <p className="muted">没有匹配的命令</p>}</div>
  </div></Modal>;
}
