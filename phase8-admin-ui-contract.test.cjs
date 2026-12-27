const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { createRequire, Module } = require('node:module');
const { join } = require('node:path');
const { test } = require('node:test');

const web = join(__dirname, 'web');
const webRequire = createRequire(join(web, 'package.json'));
const { buildSync } = webRequire('esbuild');
const React = webRequire('react');
const { renderToStaticMarkup } = webRequire('react-dom/server');
const [{ text }] = buildSync({
  stdin: {
    contents: [
      'export * from "./src/api";', 'export * from "./src/model";', 'export * from "./src/state";',
      'export * from "./src/log-stream";', 'export * from "./src/upstreams";', 'export * from "./src/network";',
      'export * from "./src/users";', 'export * from "./src/overview";', 'export * from "./src/settings";'
    ].join('\n'),
    resolveDir: web
  },
  jsx: 'automatic', bundle: true, packages: 'external', platform: 'node', format: 'cjs', write: false
}).outputFiles;
const modulePath = join(web, 'panel-contracts.cjs');
const fixtureModule = new Module(modulePath);
fixtureModule.filename = modulePath;
fixtureModule.paths = Module._nodeModulePaths(web);
fixtureModule._compile(text, modulePath);
const {
  createSession, tokenKey, capacityUsage, upstreamForm, upstreamPayload, withPlayback, proxyDisabled, redirectProxyHelp,
  userForm, userPayload, followRedirectsLabel, parseHash, hiddenPatch, loadLibraryGroups, capacityError,
  createLatestReads, createOperationLock, parseLogFrames, reconnectDelay, streamPath, sanitizeUser,
  PanelContext, Upstreams, Network, Overview, Users, Settings, Credentials, uaForm
} = fixtureModule.exports;

const node = { id: 'a', name: 'Alpha', index: 0, url: 'https://alpha.example', username: 'test', online: true, assignedUsers: 2, maxConcurrent: 3 };
const secondNode = { ...node, id: 'b', name: 'Beta', index: 1, online: false, assignedUsers: 0, maxConcurrent: 0 };
const user = { id: 'u', username: 'alice', password: 'unused-fixture-password', enabled: true, allowedServers: [] };
const log = { timestamp: '2026-01-01 12:00:00', message: 'fixture', level: 'warn' };
const settings = { serverName: 'Emby-In-One', adminUsername: 'admin', playbackMode: 'proxy', keepalive: { enabled: true, hasBotToken: false, chatIds: [], proxyId: '' },
  timeouts: { api: 30000, global: 15000, searchGracePeriod: 0, streamIdle: 90000 } };
const identity = { name: 'Fixture', userAgent: 'Fixture/1', deviceId: 'demo', deviceName: 'Living room', client: 'Client', clientVersion: '1' };
function session(fetcher, onReset = () => {}) {
  const storage = new Map([[tokenKey, 'fixture-session']]);
  const adapter = { getItem: key => storage.get(key) ?? null, setItem: storage.set.bind(storage), removeItem: storage.delete.bind(storage) };
  return { storage, client: createSession(adapter, onReset, fetcher) };
}
function render(Component, props, data) {
  return renderToStaticMarkup(React.createElement(PanelContext.Provider, {
    value: { data, busy: false, notify() {} }
  }, React.createElement(Component, props)));
}

test('capacity renders finite, unlimited and missing observations', () => {
  assert.equal(capacityUsage(node), '2 / 3');
  assert.equal(capacityUsage(secondNode), '0 / 不限');
  assert.equal(capacityUsage({ maxConcurrent: 3 }), '未知 / 3');
  assert.equal(capacityUsage({ assignedUsers: 5 }), '5 / 未知');
});
for (const code of ['UPSTREAM_CAPACITY_FULL', 'UPSTREAM_CAPACITY_BELOW_ASSIGNED']) {
  test('API preserves structured ' + code, async () => {
    const { client } = session(async () => Response.json({ code, message: 'capacity conflict', serverId: 'a', limit: 2, assigned: 3 }, { status: 409 }));
    await assert.rejects(client.api('upstream/a'), error => {
      assert.equal(error.status, 409);
      assert.deepEqual(error.details, { code, message: 'capacity conflict', serverId: 'a', limit: 2, assigned: 3 });
      assert.match(capacityError(error, [node]), /Alpha.*已授权 3 人，上限 2 人/);
      return true;
    });
  });
}
test('API retains cleanupPending before presenting a failed mutation', async () => {
  const { client } = session(async () => Response.json({ cleanupPending: true, error: 'fixture' }, { status: 503 }));
  await assert.rejects(client.api('users/u', { method: 'DELETE' }), error => error.details.cleanupPending === true);
});
for (const [status, body] of [[500, null], [502, 'gateway timeout']]) {
  test('empty or non-JSON error yields HTTP ' + status, async () => {
    const { client } = session(async () => new Response(body, { status }));
    await assert.rejects(client.api('status'), { message: 'HTTP ' + status, status });
  });
}
for (const status of [200, 204]) {
  test('empty HTTP ' + status + ' succeeds without needing Content-Length', async () => {
    const { client } = session(async () => new Response(null, { status }));
    assert.deepEqual(await client.api('status'), { success: true });
  });
}
test('requests authenticate using a header and keep successful arrays and null values', async () => {
  const { client } = session(async (path, options) => {
    assert.match(path, /^\/admin\/api\//);
    assert.equal(options.headers.get('X-Emby-Token'), 'fixture-session');
    assert.ok(!path.includes('fixture-session'));
    return Response.json(path.endsWith('client-info') ? null : [node]);
  });
  assert.deepEqual(await client.api('upstream'), [node]);
  assert.equal(await client.api('client-info'), null);
});
test('401 clears token, resets the panel and aborts active SSE and other requests', async () => {
  let streamSignal;
  let resets = 0;
  const { storage, client } = session(async (path, { signal }) => {
    if (path === streamPath) {
      streamSignal = signal;
      return new Response('stream', { headers: { 'Content-Type': 'text/event-stream' } });
    }
    return new Response(null, { status: 401 });
  }, () => resets++);
  const active = client.active();
  await client.raw(streamPath, { signal: new AbortController().signal });
  await assert.rejects(client.api('upstream'), { status: 401, message: 'Unauthorized' });
  assert.equal(resets, 1);
  assert.equal(storage.has(tokenKey), false);
  assert.equal(active.aborted, true);
  assert.equal(streamSignal.aborted, true);
  await assert.rejects(client.api('upstream'), { status: 401 });
  assert.equal(resets, 1);
});
test('logout revokes the prior token and resets immediately even when network revocation fails', async () => {
  let revocation;
  let resets = 0;
  const { storage, client } = session(async (path, options) => { revocation = { path, options }; throw new Error('offline'); }, () => resets++);
  const pending = client.logout();
  assert.equal(resets, 1);
  assert.equal(storage.has(tokenKey), false);
  await pending;
  assert.equal(revocation.path, '/admin/api/logout');
  assert.equal(revocation.options.method, 'POST');
  assert.equal(revocation.options.headers['X-Emby-Token'], 'fixture-session');
});
test('login sends an exact empty password to AuthenticateByName', async () => {
  const { storage, client } = session(async (path, options) => {
    assert.equal(path, '/Users/AuthenticateByName');
    assert.deepEqual(JSON.parse(options.body), { Username: 'admin', Pw: '' });
    return Response.json({ AccessToken: 'new-fixture-session' });
  });
  await client.login('admin', '');
  assert.equal(storage.get(tokenKey), 'new-fixture-session');
});
test('network errors preserve the session for retry', async () => {
  const { storage, client } = session(async () => { throw new TypeError('Network unavailable'); });
  await assert.rejects(client.api('status'), /Network unavailable/);
  assert.equal(storage.get(tokenKey), 'fixture-session');
});
test('redirect disables the proxy and sends an explicit empty binding to clear it', () => {
  const form = upstreamForm({ ...node, proxyId: 'proxy1', playbackMode: 'proxy' });
  const redirect = withPlayback(form, 'redirect');
  assert.equal(proxyDisabled(redirect.playbackMode), true);
  assert.equal(redirect.proxyId, null);
  assert.equal(upstreamPayload(redirect, []).proxyId, '');
  assert.equal(upstreamPayload({ ...form, playbackMode: 'redirect' }, []).proxyId, '');
  assert.equal(withPlayback(redirect, 'proxy').proxyId, null);
  assert.match(redirectProxyHelp, /直连模式下媒体流由客户端直接访问源服务器/);
});
test('upstream credentials refill verbatim, accept explicit blank and exclude the other auth mechanism', () => {
  const form = upstreamForm({ ...node, password: ' fixture with spaces ', apiKey: 'fixture-key' });
  assert.equal(form.password, ' fixture with spaces ');
  assert.equal(upstreamPayload(form, []).password, ' fixture with spaces ');
  assert.equal(upstreamPayload({ ...form, password: '' }, []).password, '');
  assert.equal(upstreamPayload(form, []).apiKey, '');
  assert.equal(upstreamPayload({ ...form, authType: 'apiKey' }, []).password, '');
  assert.equal(upstreamPayload({ ...form, authType: 'apiKey' }, []).apiKey, 'fixture-key');
});
test('upstream payload validates capacity and sends parsed stream URLs without observations', () => {
  const form = upstreamForm(node);
  for (const maxConcurrent of ['', '-1', '1.5', '9007199254740992', 'Infinity']) {
    assert.throws(() => upstreamPayload({ ...form, maxConcurrent }, []), /非负整数/);
  }
  const payload = upstreamPayload({ ...form, maxConcurrent: '0', streamingUrlsText: 'https://one.example\n https://two.example' }, []);
  assert.equal(payload.maxConcurrent, 0);
  assert.deepEqual(payload.streamingUrls, ['https://one.example', 'https://two.example']);
  assert.ok(!('assignedUsers' in payload) && !('streamingUrlsText' in payload));
  assert.throws(() => upstreamPayload({ ...form, spoofClient: 'resident', residentProfileId: 'missing' }, []), /常驻 UA/);
});
test('upstream redirect label identifies the initiator and direction', () => {
  assert.match(followRedirectsLabel, /跟随.*上游/);
  assert.doesNotMatch(followRedirectsLabel, /302/);
});
test('ordinary users start with blank passwords and explicit create/edit intents', () => {
  const original = userForm(user);
  assert.equal(original.password, '');
  assert.equal(original.resumeRetentionEnabled, false);
  assert.equal(original.resumeRetentionDays, '30');
  assert.deepEqual(userPayload(original, false, 'set'), { username: 'alice', password: '', allowedServers: [], resumeRetentionDays: 0 });
  assert.deepEqual(userPayload(original, true, 'keep'), { username: 'alice', enabled: true, allowedServers: [], resumeRetentionDays: 0 });
  assert.equal(userPayload(original, true, 'clear').password, '');
  assert.equal(userPayload({ ...original, password: 'new-fixture-pass' }, true, 'set').password, 'new-fixture-pass');
  assert.equal(userPayload({ ...original, resumeRetentionEnabled: true, resumeRetentionDays: '30' }, true, 'keep').resumeRetentionDays, 30);
  const configured = userForm({ ...user, resumeRetentionDays: 45 });
  assert.equal(configured.resumeRetentionEnabled, true);
  assert.equal(configured.resumeRetentionDays, '45');
  assert.equal(userPayload({ ...configured, resumeRetentionEnabled: false }, true, 'keep').resumeRetentionDays, 0);
  for (const invalidDays of ['', '0', '-1', '3651', '1.5']) {
    assert.throws(() => userPayload({ ...original, resumeRetentionEnabled: true, resumeRetentionDays: invalidDays }, true, 'keep'), /1–3650/);
  }
  assert.throws(() => userPayload(original, true, 'set'), /8 和 128/);
  assert.throws(() => userPayload({ ...original, password: 'short' }, false, 'set'), /8 和 128/);
});
test('library patch omits offline and revoked scopes and can explicitly clear online IDs', () => {
  assert.deepEqual(hiddenPatch([
    { serverId: 'a', available: true, hiddenIds: [] },
    { serverId: 'b', available: false, hiddenIds: ['old'] },
    { serverId: 'revoked', available: true, hiddenIds: ['stale'] }
  ], ['a', 'b']), { a: [] });
  assert.ok(!('hiddenLibraries' in userPayload(userForm(user), true, 'keep')));
  assert.deepEqual(userPayload(userForm(user), true, 'keep', {}).hiddenLibraries, {});
});
test('library groups publish fast results, retain unavailable hidden IDs and suppress outdated reads', async () => {
  const controller = new AbortController();
  const groups = [];
  let complete;
  const pending = loadLibraryGroups([node, secondNode], { a: ['current', 'stale'], b: ['keep'] },
    path => path.endsWith('/a/libraries') ? Promise.resolve([{ id: 'current' }]) : new Promise(resolve => { complete = resolve; }),
    group => groups.push(group), controller.signal);
  await Promise.resolve();
  assert.deepEqual(groups.map(group => group.hiddenIds), [['current']]);
  controller.abort();
  complete([{ id: 'keep' }]);
  await pending;
  assert.equal(groups.length, 1);
  await loadLibraryGroups([secondNode], { b: ['keep'] }, async () => { throw new Error('offline'); }, group => groups.push(group), new AbortController().signal);
  assert.equal(groups[1].available, false);
  assert.deepEqual(groups[1].hiddenIds, ['keep']);
});
test('overlapping reads invalidate stale results and unrelated reads remain independent', () => {
  const reads = createLatestReads();
  const firstUsers = reads.begin('users');
  const upstream = reads.begin('upstream');
  const currentUsers = reads.begin('users');
  assert.equal(firstUsers(), false);
  assert.equal(upstream(), true);
  assert.equal(currentUsers(), true);
  reads.invalidate();
  assert.equal(currentUsers(), false);
  assert.equal(upstream(), false);
});
test('parallel mutation attempts share one synchronous lock', () => {
  const lock = createOperationLock();
  assert.equal(lock.acquire(), true);
  assert.equal(lock.acquire(), false);
  lock.release();
  assert.equal(lock.acquire(), true);
});
test('hash routing recognizes all views and tabs with overview fallback', () => {
  for (const page of ['overview', 'logs', 'upstreams', 'network', 'users', 'settings']) {
    assert.equal(parseHash('#/' + page).page, page);
  }
  assert.deepEqual(parseHash('#/network/proxies'), { page: 'network', tab: 'proxies' });
  assert.deepEqual(parseHash('#/network/ua'), { page: 'network', tab: 'ua' });
  for (const hash of ['', '#', '#/control-tower', '#/overview?token=abc', '#/logs//']) assert.equal(parseHash(hash).page, 'overview');
});
test('SSE handles split UTF-8 text frames, CRLF, heartbeats, snapshots and bounded retry', () => {
  const updates = [];
  const parse = parseLogFrames(value => updates.push(value));
  parse(': ping\r\n\r\nevent: snapshot\r\ndata: [');
  parse(JSON.stringify(log) + ']\r');
  parse('\n\r\nevent: entry\ndata: ' + JSON.stringify({ ...log, message: '新日志' }) + '\n\n');
  assert.deepEqual(updates, [[log], { ...log, message: '新日志' }]);
  assert.equal(reconnectDelay(0), 1000);
  assert.equal(reconnectDelay(99), 30000);
});
test('network capture prefill strips metadata and UA usage locks the delete action', () => {
  const profile = { ...identity, id: 'p', usedBy: [{ serverId: 'a', serverName: 'Alpha' }] };
  assert.deepEqual(uaForm(profile), identity);
  const markup = render(Network, { tab: 'ua' }, { 'client-info': identity, 'ua-library': [profile] });
  assert.match(markup, /存入 UA 库/);
  assert.match(markup, /Fixture\/1/);
  assert.match(markup, /Alpha/);
  assert.match(markup, /<button[^>]*disabled=""[^>]*>删除<\/button>/);
  assert.match(render(Network, { tab: 'proxies' }, { proxies: [] }), /尚未添加网络代理.*添加代理/);
});
test('rendered rows show health, capacity and keyboard reordering boundaries', () => {
  const markup = render(Upstreams, { filter: '全部' }, {
    upstream: [node, { ...secondNode, streamingUrlStates: [{ url: 'fixture', state: 'dead' }] }],
    'upstream-activity': { enabled: true, items: [{ serverId: 'b', keepaliveEnabled: true, keepaliveDays: 20, status: 'warning', remainingDays: 2 }] }
  });
  assert.match(markup, /2 \/ 3/);
  assert.match(markup, /0 \/ 不限/);
  assert.match(markup, /剩.*2.*天/);
  assert.match(markup, /data-state="dead"/);
  assert.match(markup, /<button[^>]*disabled=""[^>]*>上移<\/button>/);
  assert.match(markup, /<button[^>]*disabled=""[^>]*>下移<\/button>/);
});
test('overview renders active playback and prioritizes offline nodes', () => {
  const extras = ['Gamma', 'Delta', 'Epsilon'].map((name, i) => ({ ...node, id: 'n' + i, name, index: i + 2 }));
  const markup = render(Overview, {}, { upstream: [node, secondNode, ...extras],
    'playback/active': { count: 1, sessions: [{ userId: 'u', serverId: 'a', username: 'alice', serverName: 'Alpha', itemTitle: 'Film', deviceName: 'Living room' }] },
    'logs?limit=500': [log], status: { idMappings: { mappingCount: 1234, persistent: true } } });
  assert.ok(markup.indexOf('Beta') < markup.indexOf('Alpha'));
  assert.doesNotMatch(markup, /Epsilon/);
  assert.match(markup, /展开其余.*2.*个节点/);
  assert.match(markup, /管理全部/);
  assert.match(markup, /Film.*alice.*Living room/);
  assert.match(markup, /SQLite/);
  assert.match(markup, /fixture/);
});
test('sanitizeUser preserves resumeRetentionDays across UI state, rendering, and edit round-trips while stripping extra fields', () => {
  const expectedKeys = ['allowedServers', 'createdAt', 'enabled', 'hiddenLibraries', 'id', 'resumeRetentionDays', 'username'];
  const rawConfigured = {
    id: 'u-30', username: 'carol', password: 'secret-fixture', enabled: true,
    allowedServers: ['a'], hiddenLibraries: { a: ['lib1'] }, createdAt: 1700000000000,
    resumeRetentionDays: 30, serverNames: ['Alpha']
  };
  const rawUnlimited = {
    id: 'u-0', username: 'dave', password: 'secret-fixture', enabled: true,
    allowedServers: [], hiddenLibraries: {}, createdAt: 1700000000001,
    resumeRetentionDays: 0, serverNames: ['Alpha']
  };
  const rawUndefined = {
    id: 'u-undef', username: 'eve', password: 'secret-fixture', enabled: true,
    allowedServers: [], serverNames: ['Alpha']
  };

  const [sanitizedConfigured, sanitizedUnlimited, sanitizedUndefined] = [rawConfigured, rawUnlimited, rawUndefined].map(sanitizeUser);
  assert.equal(sanitizedConfigured.resumeRetentionDays, 30);
  assert.equal(sanitizedUnlimited.resumeRetentionDays, 0);
  assert.equal(sanitizedUndefined.resumeRetentionDays, undefined);
  for (const item of [sanitizedConfigured, sanitizedUnlimited, sanitizedUndefined]) {
    assert.deepEqual(Object.keys(item).sort(), expectedKeys);
    assert.equal('password' in item, false);
    assert.equal('serverNames' in item, false);
  }

  const markup = render(Users, {}, { users: [sanitizedConfigured, sanitizedUnlimited], upstream: [node], settings });
  assert.match(markup, /30 天/);
  assert.match(markup, /不限/);
  assert.doesNotMatch(markup, /secret-fixture/);

  const reopened = userForm(sanitizedConfigured);
  assert.equal(reopened.resumeRetentionEnabled, true);
  assert.equal(reopened.resumeRetentionDays, '30');

  const unrelatedUpdate = userPayload({ ...reopened, enabled: false }, true, 'keep');
  assert.equal(unrelatedUpdate.enabled, false);
  assert.equal(unrelatedUpdate.resumeRetentionDays, 30);
});
test('user rows start with the administrator and do not display plaintext credentials', () => {
  const bob = { id: 'u2', username: 'bob', enabled: true, allowedServers: [], resumeRetentionDays: 30 };
  const markup = render(Users, {}, { users: [user, bob], upstream: [node], settings });
  assert.ok(markup.indexOf('管理员（我）') < markup.indexOf('alice'));
  assert.match(markup, /续播保留/);
  assert.match(markup, /title="管理员继续播放由上游服务端维护" aria-label="管理员继续播放由上游服务端维护">—/);
  assert.match(markup, /不限/);
  assert.match(markup, /30 天/);
  assert.match(markup, /无权限/);
  assert.doesNotMatch(markup, /unused-fixture-password/);
});
test('settings renders stream idle, telegram keepalive controls, and keeps admin credentials in their own dialog', () => {
  const markup = render(Settings, {}, { settings });
  assert.match(markup, /媒体流空闲超时/);
  assert.match(markup, /全局超时短于 API 请求超时/);
  assert.match(markup, /Telegram 保号提醒推送/);
  assert.match(markup, /Bot Token/);
  assert.match(markup, /Chat ID/);
  assert.doesNotMatch(markup, /current-password/);
  const credentials = render(Credentials, { username: 'admin' }, {});
  assert.match(credentials, /当前密码/);
  assert.match(credentials, /current-password/);
});
test('committed HTML and production assets obey strict CSP and the local entry point', () => {
  const read = path => readFileSync(join(__dirname, 'public', path), 'utf8');
  const html = read('admin.html');
  const js = read('admin.js');
  const css = read('vendor/panel.css');
  assert.match(html, /<title>Emby-In-One 管理面板<\/title>/);
  assert.doesNotMatch(html, /<style\b|\sstyle\s*=|\son[a-z]+\s*=/i);
  assert.deepEqual(html.match(/<script\b[^>]*>[\s\S]*?<\/script>/gi), ['<script src="admin.js" defer></script>']);
  assert.deepEqual(Array.from(html.matchAll(/\s(?:href|src)="([^"]+)"/g), item => item[1]).sort(),
    ['admin.js', 'vendor/favicon.svg', 'vendor/inter.css', 'vendor/panel.css']);
  assert.doesNotMatch(html + css, /https?:\/\//i);
  assert.doesNotMatch(js, /\beval\s*\(|\bnew\s+Function\s*\(|process\.env\.NODE_ENV|react(?:-dom-client)?\.development\.js/);
  assert.ok(css.includes('[data-theme=light]') || css.includes('[data-theme="light"]'));
});
