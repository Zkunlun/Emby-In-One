import { useState } from 'react';
import { Check, KeyRound, Save } from 'lucide-react';
import { Button, Empty, Field, Modal, Notice, Pill, Section, Toggle } from './components/ui';
import { errorText, isCancelled } from './api';
import { passwordValid, type Settings as SettingsData } from './model';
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
type Draft = { serverName?: string; playbackMode?: SettingsData['playbackMode']; enabled?: boolean; thresholdDays?: string; timeouts?: Record<string, string> };

export function Settings({ openCredentials }: { openCredentials: () => void }) {
  const { data, notify, mutate, refresh, busy, session } = usePanel();
  const [draft, setDraft] = useState<Draft>({});
  const [saved, setSaved] = useState(false);
  const [error, setError] = useState('');
  const settings = data.settings;
  if (!settings) return <div className="card"><Empty>正在读取全局设置…</Empty></div>;
  const serverName = draft.serverName ?? settings.serverName;
  const playbackMode = draft.playbackMode ?? settings.playbackMode;
  const enabled = draft.enabled ?? settings.keepalive.enabled;
  const threshold = draft.thresholdDays ?? String(settings.keepalive.thresholdDays);
  const time = (key: string) => draft.timeouts?.[key] ?? String(settings.timeouts[key] ?? "");
  const timeouts = timeFields.filter(([key]) => settings.timeouts[key] != null);
  const dirty = Number(serverName !== settings.serverName) + Number(playbackMode !== settings.playbackMode)
    + Number(enabled !== settings.keepalive.enabled) + Number(threshold !== String(settings.keepalive.thresholdDays))
    + timeouts.filter(([key]) => time(key) !== String(settings.timeouts[key])).length;
  const unusual = Number(time('global')) > 0 && Number(time('global')) < Number(time('api'));
  async function save() {
    if (!dirty) return;
    setError('');
    try {
      await mutate(async () => {
        await session.api('settings', { method: 'PUT', body: {
          serverName, playbackMode, keepalive: { enabled, thresholdDays: Number(threshold) },
          timeouts: Object.fromEntries(timeouts.map(([key]) => [key, Number(time(key))]))
        } });
        await refresh('settings', 'status');
        setDraft({});
        setSaved(true);
        notify('全局设置已保存');
      });
    } catch (error) { if (!isCancelled(error)) setError(errorText(error)); }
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
    <Section title="被动观影保活提醒"><div className="section-body reminder-row">
      <Toggle label="启用观影提醒" checked={enabled} onChange={value => setDraft({ ...draft, enabled: value })} />
      <Field label="提醒阈值"><span className="input-unit"><input type="number" className="mono" required min="1" max="365" step="1" value={threshold}
        onChange={event => setDraft({ ...draft, thresholdDays: event.target.value })} /><span>天</span></span></Field>
    </div></Section>
    {dirty > 0 && <div className="dirty-bar"><p><code>{dirty}</code> 项未保存</p><div className="tools">
      <Button disabled={busy} onClick={() => { setDraft({}); setError(''); setSaved(false); }}>放弃更改</Button>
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
