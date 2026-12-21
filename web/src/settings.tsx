import { useEffect, useState } from 'react';
import { Check, KeyRound, Save, Send } from 'lucide-react';
import { Button, Empty, Field, Modal, Notice, Pill, Section, Toggle } from './components/ui';
import { errorText, isCancelled } from './api';
import { parseChatIdsText, passwordValid, type Settings as SettingsData } from './model';
import { usePanel } from './state';

const timeFields = [
  ['api', 'API 请求超时', '单次上游 API 请求的最长等待时间。', 1, 3_600_000],
  ['global', '全局请求超时', '整个聚合请求的最长等待时间。', 1, 3_600_000],
  ['login', '登录超时', '连接上游并验证凭据的最长等待时间。', 1, 3_600_000],
  ['healthCheck', '健康检查超时', '单次上游健康探测的最长等待时间。', 1, 3_600_000],
  ['healthInterval', '健康检查间隔', '两轮上游健康探测之间的间隔。', 1, 86_400_000],
  ['searchGracePeriod', '搜索聚合宽限期', '搜索已有结果后，继续等待慢节点的时间。', 0, 60_000],
  ['metadataGracePeriod', '元数据聚合宽限期', '元数据已有结果后，继续等待慢节点的时间。', 0, 60_000],
  ['latestGracePeriod', '最新添加宽限期', '首页最新添加聚合等待慢节点的时间。', 0, 60_000],
  ['streamIdle', '媒体流空闲超时', '中断长时间没有数据的代理媒体流。', 0, 3_600_000]
] as const;

type Draft = {
  serverName?: string;
  playbackMode?: SettingsData['playbackMode'];
  enabled?: boolean;
  botToken?: string;
  clearBotToken?: boolean;
  chatIdsText?: string;
  proxyId?: string;
  timeouts?: Record<string, string>;
};

type TestResult = { chatId: string; success: boolean; error?: string };

export function Settings({ openCredentials }: { openCredentials: () => void }) {
  const { data, notify, mutate, refresh, busy, session } = usePanel();
  const [draft, setDraft] = useState<Draft>({});
  const [saved, setSaved] = useState(false);
  const [error, setError] = useState('');
  const [testing, setTesting] = useState(false);
  const [testNotice, setTestNotice] = useState<{ tone: 'good' | 'bad' | 'warn'; text: string } | null>(null);
  useEffect(() => {
    if (data.proxies === undefined) void refresh('proxies');
  }, [data.proxies, refresh]);
  const settings = data.settings;
  if (!settings) return <div className="card"><Empty>正在读取全局设置…</Empty></div>;
  const serverName = draft.serverName ?? settings.serverName;
  const playbackMode = draft.playbackMode ?? settings.playbackMode;
  const enabled = draft.enabled ?? settings.keepalive.enabled;
  const botToken = draft.botToken ?? '';
  const clearBotToken = draft.clearBotToken ?? false;
  const savedChatIds = (settings.keepalive.chatIds ?? []).join('\n');
  const chatIdsText = draft.chatIdsText ?? savedChatIds;
  const savedProxyId = settings.keepalive.proxyId ?? '';
  const proxyId = draft.proxyId ?? savedProxyId;
  const time = (key: string) => draft.timeouts?.[key] ?? String(settings.timeouts[key] ?? '');
  const timeouts = timeFields.filter(([key]) => settings.timeouts[key] != null);
  const chatIdsDirty = parseChatIdsText(chatIdsText).join('\n') !== (settings.keepalive.chatIds ?? []).join('\n');
  const dirty = Number(serverName !== settings.serverName)
    + Number(playbackMode !== settings.playbackMode)
    + Number(enabled !== settings.keepalive.enabled)
    + Number(botToken.trim() !== '')
    + Number(clearBotToken && settings.keepalive.hasBotToken)
    + Number(chatIdsDirty)
    + Number(proxyId !== savedProxyId)
    + timeouts.filter(([key]) => time(key) !== String(settings.timeouts[key])).length;
  const unusual = Number(time('global')) > 0 && Number(time('global')) < Number(time('api'));

  async function save() {
    if (!dirty) return;
    setError('');
    setTestNotice(null);
    try {
      await mutate(async () => {
        const keepalive: Record<string, unknown> = {
          enabled,
          chatIds: parseChatIdsText(chatIdsText),
          proxyId
        };
        if (clearBotToken) keepalive.clearBotToken = true;
        if (botToken.trim() !== '') keepalive.botToken = botToken.trim();
        await session.api('settings', {
          method: 'PUT',
          body: {
            serverName,
            playbackMode,
            keepalive,
            timeouts: Object.fromEntries(timeouts.map(([key]) => [key, Number(time(key))]))
          }
        });
        await refresh('settings', 'status', 'upstream-activity');
        setDraft({});
        setSaved(true);
        notify('全局设置已保存');
      });
    } catch (error) { if (!isCancelled(error)) setError(errorText(error)); }
  }

  async function sendTest() {
    setTesting(true);
    setTestNotice(null);
    try {
      const body: Record<string, unknown> = {
        chatIds: parseChatIdsText(chatIdsText),
        proxyId
      };
      if (clearBotToken) body.clearBotToken = true;
      if (botToken.trim() !== '') body.botToken = botToken.trim();
      const resp = await session.api<{ success: boolean; results?: TestResult[] }>('keepalive/test', { method: 'POST', body });
      const results = resp.results ?? [];
      if (resp.success) {
        setTestNotice({ tone: 'good', text: `测试消息已发送（${results.length} 个目标全部成功）。` });
      } else {
        const failed = results.filter(item => !item.success).map(item => `${item.chatId}: ${item.error || '失败'}`).join('；');
        setTestNotice({ tone: 'bad', text: failed || '测试消息发送失败。' });
      }
    } catch (error) {
      if (!isCancelled(error)) setTestNotice({ tone: 'bad', text: errorText(error) });
    } finally {
      setTesting(false);
    }
  }

  return <form className="settings-form" onSubmit={event => { event.preventDefault(); void save(); }}>
    <div className="toolbar justify-end">
      <Button onClick={openCredentials} disabled={busy}><KeyRound />修改管理员凭据</Button>
      {!dirty && saved && <Pill tone="good"><Check />已保存</Pill>}
      <Button variant="primary" disabled={!dirty || busy} type="submit"><Save />保存</Button>
    </div>
    {error && <Notice tone="bad">{error}</Notice>}
    <Section title="基础与默认播放"><div className="section-body form-grid">
      <Field label="系统名称"><input value={serverName} placeholder="Emby-In-One" required onChange={event => setDraft({ ...draft, serverName: event.target.value })} /></Field>
      <Field label="默认播放模式"><select value={playbackMode} onChange={event => setDraft({ ...draft, playbackMode: event.target.value as SettingsData['playbackMode'] })}>
        <option value="proxy">代理模式</option><option value="redirect">直连模式</option>
      </select></Field>
    </div></Section>
    <Section title="超时与聚合宽限期"><div className="section-body fields">
      {unusual && <Notice>全局超时短于 API 请求超时，聚合请求可能先结束。</Notice>}
      <div className="form-grid">{timeouts.map(([key, label, description, min, max]) => {
        const value = time(key);
        return <Field key={key} label={<span className="field-title">{label}<Pill><span className="mono">{value === '' ? '—' : Number(value) === 0 ? '= 0 · 关闭' : '= ' + (Number(value) / 1000).toLocaleString() + 's'}</span></Pill></span>} help={description}>
          <span className="input-unit"><input type="number" className="mono" required min={min} max={max} step="1" value={value}
            onChange={event => setDraft({ ...draft, timeouts: { ...draft.timeouts, [key]: event.target.value } })} /><span className="mono">ms</span></span>
        </Field>;
      })}</div>
    </div></Section>
    <Section title="Telegram 保号提醒推送"><div className="section-body fields">
      <Notice>每个上游的保号开关与周期在「上游节点」添加/编辑时独立设置。开启总开关后，每天北京时间 21:00 合并推送临期（剩 3 天内）、今日到期及已过期节点；无预警不发送。即使关闭总开关，已开启保号的上游仍会持续验证并记录观影时间。</Notice>
      {enabled && ((!(settings.keepalive.hasBotToken && !clearBotToken) && botToken.trim() === '') || parseChatIdsText(chatIdsText).length === 0) &&
        <Notice tone="warn">已开启 Telegram 推送总开关，但尚未配置 Bot Token 或 Chat ID，提醒消息暂不会发送。</Notice>}
      {testNotice && <Notice tone={testNotice.tone}>{testNotice.text}</Notice>}
      <div className="reminder-row">
        <Toggle label="启用 Telegram 推送" checked={enabled} onChange={value => setDraft({ ...draft, enabled: value })} />
        <Button type="button" disabled={busy || testing} onClick={() => void sendTest()}><Send />{testing ? '发送中…' : '发送测试消息'}</Button>
      </div>
      <div className="form-grid">
        <Field label={<span className="field-title">Bot Token{settings.keepalive.hasBotToken && !clearBotToken && <Pill tone="good">已保存 {settings.keepalive.botTokenMasked || ''}</Pill>}{clearBotToken && <Pill tone="warn">保存后将清空</Pill>}</span>}
          help="留空表示保留已保存的 Token；不会在页面回显明文。">
          <div className="fields">
            <input type="password" className="mono" autoComplete="new-password"
              placeholder={settings.keepalive.hasBotToken ? '留空保留现有 Token' : '123456789:AAH...'}
              value={botToken}
              onChange={event => setDraft({ ...draft, botToken: event.target.value, clearBotToken: false })} />
            {settings.keepalive.hasBotToken && <Toggle label="清空已保存 Token" checked={clearBotToken} onChange={value => setDraft({ ...draft, clearBotToken: value, botToken: value ? '' : draft.botToken })} />}
          </div>
        </Field>
        <Field label="网络代理" help="可选，复用「网络代理」中已配置的代理；留空直连 Telegram API。">
          <select value={proxyId} onChange={event => setDraft({ ...draft, proxyId: event.target.value })}>
            <option value="">直连（不使用代理）</option>
            {data.proxies?.map(proxy => <option value={proxy.id} key={proxy.id}>{proxy.name}</option>)}
          </select>
        </Field>
      </div>
      <Field label="接收目标 Chat ID" help="支持填写用户 ID、群组或频道 ID；多个 ID 用换行、逗号或空格分隔。">
        <textarea rows={3} className="mono" placeholder={'123456789\n-100987654321'} value={chatIdsText}
          onChange={event => setDraft({ ...draft, chatIdsText: event.target.value })} />
      </Field>
    </div></Section>
    {dirty > 0 && <div className="dirty-bar"><p><code>{dirty}</code> 项未保存</p><div className="tools">
      <Button disabled={busy} onClick={() => { setDraft({}); setError(''); setSaved(false); setTestNotice(null); }}>放弃更改</Button>
      <Button type="submit" variant="primary" disabled={busy}>{busy ? '保存中…' : '保存设置'}</Button>
    </div></div>}
  </form>;
}

export function Credentials({ username, close }: { username: string; close: () => void }) {
  const { session, mutate, refresh, busy, notify } = usePanel();
  const [adminUsername, setUsername] = useState(username);
  const [currentPassword, setCurrent] = useState('');
  const [adminPassword, setPassword] = useState('');
  const [error, setError] = useState('');
  const usernameChanged = adminUsername.trim() !== username;
  async function save() {
    setError('');
    if (!currentPassword) { setError('请输入当前密码。'); return; }
    if (adminPassword && !passwordValid(adminPassword)) { setError('新密码须为 8–128 个字符。'); return; }
    try {
      await mutate(async () => {
        await session.api('settings', { method: 'PUT', body: {
          currentPassword,
          ...(usernameChanged ? { adminUsername: adminUsername.trim() } : {}),
          ...(adminPassword ? { adminPassword } : {})
        } });
        if (adminPassword) session.reset();
        else {
          notify('管理员凭据已更新');
          close();
          await refresh('settings');
        }
      });
    } catch (error) { if (!isCancelled(error)) setError(errorText(error)); }
  }
  return <Modal title="修改管理员凭据" onClose={close} busy={busy}>
    <form className="dialog-form" onSubmit={event => { event.preventDefault(); if (usernameChanged || adminPassword) void save(); }}>
      <div className="dialog-content fields">
        <Notice>修改密码会撤销所有代理令牌，并返回登录页面。</Notice>
        {error && <Notice tone="bad">{error}</Notice>}
        <Field label="管理员用户名"><input autoComplete="username" value={adminUsername} maxLength={50} required onChange={event => setUsername(event.target.value)} /></Field>
        <Field label="当前密码"><input type="password" autoComplete="current-password" value={currentPassword} required onChange={event => setCurrent(event.target.value)} /></Field>
        <Field label="新密码" help="可选，8–128 个字符。"><input type="password" autoComplete="new-password" value={adminPassword} maxLength={128} onChange={event => setPassword(event.target.value)} /></Field>
      </div>
      <div className="dialog-actions"><Button disabled={busy} onClick={close}>取消</Button>
        <Button type="submit" variant="primary" disabled={busy || !(usernameChanged || adminPassword)}>{busy ? '保存中…' : '保存凭据'}</Button></div>
    </form>
  </Modal>;
}
