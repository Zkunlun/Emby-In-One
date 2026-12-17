const { createApp } = Vue;

function renderIcon(element, { value, oldValue }) {
  if (typeof document === 'undefined' || typeof lucide === 'undefined' || !lucide.icons || typeof lucide.createElement !== 'function' || value === oldValue) return;
  const icon = lucide.icons[value];
  if (icon) element.replaceChildren(lucide.createElement(icon, { width: '1em', height: '1em' }));
}

createApp({
  directives: { icon: { mounted: renderIcon, updated: renderIcon } },
  data() {
    return {
      isLoggedIn: false, loginForm: { user: '', pass: '' }, loginError: '',
      showSidebar: false,
      clientInfo: null,
      currentPage: 'dashboard', pageGroups: [
        { name: '运行监控', pages: [
          { id:'dashboard', name:'系统概览', icon:'LayoutDashboard', description:'查看上游连接、映射存储和实时播放情况。' },
          { id:'logs', name:'运行日志', icon:'Terminal', description:'按级别或关键词筛选服务端日志。' }
        ] },
        { name: '资源配置', pages: [
          { id:'servers', name:'上游节点', icon:'Server', description:'管理 Emby 连接、聚合顺序和播放路由。' },
          { id:'ua-library', name:'常驻 UA 库', icon:'Fingerprint', description:'保存客户端标识，供多个上游节点复用。' },
          { id:'proxies', name:'网络代理', icon:'Network', description:'管理上游使用的 HTTP 代理并测试连通性。' }
        ] },
        { name: '系统与权限', pages: [
          { id:'users', name:'用户管理', icon:'Users', description:'管理用户账户、上游访问范围和首页媒体库。' },
          { id:'settings', name:'全局设置', icon:'Settings', description:'配置系统默认行为、管理员账户与请求时限。' }
        ] }
      ],
      stats: { upstreamCount: 0, upstreamOnline: 0, idMappings: { mappingCount: 0, persistent: true }, upstream: [] },
      activePlayback: [],
      upstreamActivity: { enabled: false, items: [] },
      upstreamList: [], proxyList: [],
      uaProfiles: [], uaProfileForm: {}, showUAProfileModal: false, editUAProfileId: null,
      settings: { serverName: '', playbackMode: 'proxy', adminUsername: '', adminPassword: '', currentPassword: '', keepalive: { enabled: false, thresholdDays: 7 }, timeouts: { api: 30000, global: 15000, login: 10000, healthCheck: 10000, healthInterval: 60000, searchGracePeriod: 3000, metadataGracePeriod: 3000, latestGracePeriod: 0 } },
      adminUsernameOriginal: '',   // 服务端当前的管理员用户名，用于判断这次保存是否真的改了用户名
      logs: [], isLoadingLogs: false, downloadingLogs: false, saveSuccess: false,
      mutationPending: false, deletingServerId: null, refreshVersions: {}, readFailures: {}, readError: '', loginPending: false,
      logLevelFilter: 'ALL', logSearch: '', logWrap: true,
      showModal: false, editID: null, editIndex: null, serverForm: {},
      showProxyModal: false, proxyForm: { name: '', url: '' },
      proxyTestState: { loading: false, result: null },
      proxyResults: {},
      toasts: [], toastSequence: 0, confirmDialog: null,
      userList: [], showUserModal: false, editUserId: null, userForm: { username: '', password: '', enabled: true, allowedServers: [] },
      userLibraryGroups: [], adminHomeOpen: false, adminLibraryGroups: [], libraryGroupsLoading: false,
      adminLibraryGroupsLoading: false, userLibraryDirty: false, userPasswordMode: 'keep'
    };
  },
  computed: {
    pageInfo() { return this.pageGroups.flatMap(group => group.pages).find(page => page.id === this.currentPage); },
    activeDialog() {
      if (this.confirmDialog) return 'confirmDialog';
      return ['showModal', 'showUserModal', 'adminHomeOpen', 'showUAProfileModal', 'showProxyModal'].find(key => this[key]);
    },
    versionLabel() {
      const version = this.stats.version;
      return version && (/^\d/.test(version) ? 'v' + version : version);
    },
    dashStats() { return [
      { label:'上游服务器', val:this.stats.upstreamCount, icon:'Server', detail:'已配置节点' },
      { label:'在线节点', val:this.stats.upstreamOnline, icon:'Activity', detail:this.stats.upstreamCount ? `${this.stats.upstreamOnline} / ${this.stats.upstreamCount} 个节点可用` : '暂无节点' },
      { label:'ID 映射数', val:this.stats.idMappings.mappingCount, icon:'Link2', detail:'已登记的媒体标识' },
      { label:'存储引擎', val:this.stats.idMappings.persistent ? 'SQLite' : 'Memory', icon:'Database', detail:this.stats.idMappings.persistent ? '持久化存储' : '内存存储' }
    ];},
    filteredLogs() {
      const query = this.logSearch.trim().toLowerCase();
      return this.logs.filter(l => {
        if (this.logLevelFilter !== 'ALL' && l.level.toUpperCase() !== this.logLevelFilter) return false;
        if (query && !l.message.toLowerCase().includes(query)) return false;
        return true;
      });
    }
  },
  watch: {
    currentPage(v) { if(v !== 'dashboard') this.cancelActivePlaybackPolling(); if(this._refreshTimer) clearTimeout(this._refreshTimer); this._refreshTimer = setTimeout(() => this.refresh(), 50); },
    activeDialog(next, previous) {
      if (typeof document === 'undefined') return;
      if (next) {
        if (!previous) this._dialogTrigger = document.activeElement;
        this.$nextTick(() => this.$refs.dialog?.focus());
      } else if (!this.mutationPending) {
        this.$nextTick(this.restoreDialogFocus);
      }
    },
    'serverForm.playbackMode'(v) { if(v === 'redirect' && this.serverForm) this.serverForm.proxyId = null; }
  },
  mounted() {
    if (typeof window !== 'undefined') window.addEventListener('keydown', this.handleKeydown);
    const token = localStorage.getItem('eio_token');
    if (token) this.checkAuth();
  },
  beforeUnmount() {
    if (typeof window !== 'undefined') window.removeEventListener('keydown', this.handleKeydown);
    clearTimeout(this._refreshTimer);
    clearTimeout(this._settingsSuccessTimer);
    this.cancelActivePlaybackPolling();
    this.clearToasts();
    this.finishConfirm(false);
  },
  methods: {
    restoreDialogFocus() {
      const trigger = this._dialogTrigger;
      if (!trigger || this.activeDialog || this.mutationPending) return;
      this._dialogTrigger = null;
      if (trigger.isConnected && !trigger.disabled) trigger.focus();
      else this.$refs.pageHeading?.focus({ preventScroll: true });
    },
    handleKeydown(event) {
      const drawer = this.showSidebar && this.$refs.drawerClose?.getClientRects().length;
      if (event.key === 'Escape') {
        if (this.confirmDialog) this.finishConfirm(false);
        else if (this.activeDialog) this.closeDialog(this.activeDialog);
        else if (drawer) this.closeSidebar();
        else return;
        event.preventDefault();
      }
      const dialog = this.$refs.dialog || (drawer ? this.$refs.sidebar : null);
      if (event.key !== 'Tab' || !dialog || typeof document === 'undefined') return;
      const controls = [...dialog.querySelectorAll('button, input, select, textarea, summary, a[href]')]
        .filter(control => !control.disabled && control.getClientRects().length);
      const first = controls[0];
      const last = controls[controls.length - 1];
      const current = document.activeElement;
      if (!controls.includes(current) || (event.shiftKey ? current === first : current === last)) {
        event.preventDefault();
        (event.shiftKey ? last || dialog : first || dialog).focus();
      }
    },
    openSidebar() {
      this.showSidebar = true;
      this.$nextTick(() => this.$refs.drawerClose?.focus());
    },
    closeSidebar() {
      this.showSidebar = false;
      this.$nextTick(() => this.$refs.menuButton?.focus());
    },
    closeDialog(key) {
      if (!this.mutationPending) this[key] = false;
    },
    notify(message, type = 'info') {
      const icon = { success:'CircleCheck', info:'Info', warning:'TriangleAlert', error:'CircleAlert' }[type] || 'Info';
      while (this.toasts.length >= 5) this.dismissToast(this.toasts[0].id);
      const toast = { id: ++this.toastSequence, message, type, icon };
      if (typeof window !== 'undefined') {
        toast.timer = window.setTimeout(() => this.dismissToast(toast.id), type === 'error' ? 7000 : 4500);
      }
      this.toasts.push(toast);
    },
    notifyError(message) {
      this.notify(message, 'error');
      if (typeof window === 'undefined') alert(message);
    },
    notifyWarning(message) {
      this.notify(message, 'warning');
      if (typeof window === 'undefined') alert(message);
    },
    dismissToast(id) {
      const index = this.toasts.findIndex(toast => toast.id === id);
      if (index < 0) return;
      clearTimeout(this.toasts[index].timer);
      this.toasts.splice(index, 1);
    },
    clearToasts() {
      for (const toast of this.toasts) clearTimeout(toast.timer);
      this.toasts = [];
    },
    requestConfirm(title, message, confirmLabel = '删除') {
      if (typeof window === 'undefined') return confirm(message);
      return new Promise(resolve => {
        this.confirmDialog = { title, message, confirmLabel, resolve };
      });
    },
    finishConfirm(accepted) {
      const dialog = this.confirmDialog;
      if (!dialog) return;
      this.confirmDialog = null;
      dialog.resolve(accepted);
    },
    confirmMutation(title, message, task, confirmLabel) {
      if (this.mutationPending || this.confirmDialog) return;
      const confirmed = this.requestConfirm(title, message, confirmLabel);
      // Synchronous confirmation must acquire the mutation lock before returning.
      if (typeof confirmed === 'boolean') return confirmed ? this.runMutation(task) : undefined;
      return confirmed.then(accepted => accepted ? this.runMutation(task) : undefined);
    },
    async copyText(value, label = 'UA') {
      if (!value) return;
      try {
        if (typeof navigator === 'undefined' || !navigator.clipboard) throw new Error('Clipboard unavailable');
        await navigator.clipboard.writeText(value);
        this.notify(label + ' 已复制到剪贴板', 'success');
      } catch {
        this.notifyError('无法访问剪贴板，请手动复制。');
      }
    },
    formatTimestamp(value) {
      if (value == null || value === '') return '—';
      const date = new Date(value);
      return Number.isNaN(date.getTime()) ? '—' : date.toLocaleString();
    },
    playbackModeLabel(mode) {
      return { proxy:'代理模式', redirect:'直连模式' }[mode] || '全局默认';
    },
    navigateTo(id) {
      if (id !== this.currentPage) {
        this.readFailures = {};
        this.readError = '';
        if (typeof window !== 'undefined') window.scrollTo(0, 0);
      }
      if (id !== 'dashboard') this.cancelActivePlaybackPolling();
      this.currentPage = id;
      if (this.showSidebar) {
        this.showSidebar = false;
        this.$nextTick(() => this.$refs.pageHeading?.focus({ preventScroll: true }));
      }
    },
    invalidateReads() {
      for (const key of Object.keys(this.refreshVersions)) this.refreshVersions[key]++;
    },
    async readLatest(key, path, apply) {
      const version = (this.refreshVersions[key] || 0) + 1;
      this.refreshVersions[key] = version;
      try {
        const data = await this.api(path);
        if (this.refreshVersions[key] !== version) return false;
        apply(data);
        delete this.readFailures[key];
        this.readError = Object.keys(this.readFailures).length ? '部分管理信息刷新失败；已保留现有数据，可再次刷新。' : '';
        return true;
      } catch (e) {
        if (this.refreshVersions[key] === version && e.message !== 'Unauthorized') {
          this.readFailures[key] = true;
          this.readError = '部分管理信息刷新失败；已保留现有数据，可再次刷新。';
        }
        return false;
      }
    },
    async runMutation(task) {
      if (this.mutationPending) return;
      this.mutationPending = true;
      this.invalidateReads();
      try { return await task(); }
      finally {
        this.mutationPending = false;
        if (this._dialogTrigger && !this.activeDialog) this.$nextTick(this.restoreDialogFocus);
      }
    },
    endSession() {
      this.isLoggedIn = false;
      this.loginForm.pass = '';
      clearTimeout(this._refreshTimer);
      this._refreshTimer = null;
      this.showSidebar = false;
      this.showModal = this.showUserModal = this.adminHomeOpen = this.showUAProfileModal = this.showProxyModal = false;
      this.finishConfirm(false);
      this.clearToasts();
      this.proxyResults = {};
      this.cancelActivePlaybackPolling();
      this.activePlayback = [];
      this.upstreamList = [];
      this.proxyList = [];
      this.userList = [];
      this.uaProfiles = [];
      this.logs = [];
      this.clientInfo = null;
      this.serverForm = {};
      this.userForm = { username: '', password: '', enabled: true, allowedServers: [] };
      this.userLibraryGroups = [];
      this.adminLibraryGroups = [];
      this.settings.adminPassword = '';
      this.settings.currentPassword = '';
      localStorage.removeItem('eio_token');
      this.invalidateReads();
      this.readFailures = {}; this.readError = '';
    },
    async api(path, opts = {}) {
      const t = localStorage.getItem('eio_token');
      const h = { 'Content-Type': 'application/json' };
      if(t) h['X-Emby-Token'] = t;
      const r = await fetch(path, { ...opts, headers: h });
      if(r.status === 401) { this.endSession(); throw new Error('Unauthorized'); }
      if(r.ok && (r.status === 204 || r.headers.get('content-length') === '0')) return { success: true };
      let data;
      try { data = await r.json(); } catch(e) { if(r.ok) throw e; data = {}; }
      if(!r.ok) {
        const error = new Error(data?.error || data?.message || ('HTTP ' + r.status));
        Object.assign(error, { status:r.status, code:data?.code, serverId:data?.serverId, limit:data?.limit, assigned:data?.assigned });
        throw error;
      }
      return data;
    },
    async checkAuth() {
      try {
        const s = await this.api('/admin/api/status');
        if (!s || s.error) { this.endSession(); return; }
        this.stats = s;
        this.isLoggedIn = true; this.refresh(); this.refreshClientInfo();
      } catch (e) {
        if (e.message === 'Unauthorized') this.endSession();
        else this.loginError = '暂时无法验证管理会话，请检查网络后重试';
      }
    },
    async doLogin() {
      if (this.loginPending) return;
      this.loginPending = true;
      try {
        const r = await fetch('/Users/AuthenticateByName', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify({Username:this.loginForm.user, Pw:this.loginForm.pass}) });
        if(!r.ok) throw new Error();
        const data = await r.json();
        localStorage.setItem('eio_token', data.AccessToken);
        try { this.stats = await this.api('/admin/api/status'); }
        catch(e) { localStorage.removeItem('eio_token'); this.loginError = '需要管理员权限'; return; }
        this.loginForm.pass = '';
        this.isLoggedIn = true; this.loginError = '';
        this.refresh(); this.refreshClientInfo();
      } catch(e) { this.loginError = '用户名或密码错误'; }
      finally { this.loginPending = false; }
    },
    async logout() {
      // Issue the revocation request before clearing the local token. Session
      // state clears immediately; a failed server request cannot trap the UI.
      const request = this.api('/admin/api/logout', { method:'POST' }).catch(() => {});
      this.endSession();
      await request;
    },
    async copyClientUA() {
      await this.copyText(this.clientInfo?.userAgent);
    },
    refresh() {
      if (!this.isLoggedIn) return;
      if(this.currentPage === 'dashboard') {
        this.refreshDashboard();
        this.refreshActivePlayback();
      }
      if(this.currentPage === 'servers') this.refreshServers();
      if(this.currentPage === 'ua-library') this.refreshUAProfiles();
      if(this.currentPage === 'users') this.refreshUsers();
      if(this.currentPage === 'proxies') {
        this.refreshProxies();
        this.readLatest('upstream','/admin/api/upstream', s => { this.upstreamList = s; });
      }
      if(this.currentPage === 'settings') this.refreshSettings();
      if(this.currentPage === 'logs') this.refreshLogs();
    },
    async refreshDashboard() {
      await this.readLatest('status','/admin/api/status', s => { this.stats = s; });
      this.refreshClientInfo();
    },
    cancelActivePlaybackPolling() {
      clearTimeout(this._activePlaybackTimer);
      this._activePlaybackTimer = null;
      this._activePlaybackRun = (this._activePlaybackRun || 0) + 1;
      if (this.refreshVersions['active-playback']) this.refreshVersions['active-playback']++;
    },
    async refreshActivePlayback() {
      this.cancelActivePlaybackPolling();
      if (!this.isLoggedIn || this.currentPage !== 'dashboard') return;
      const run = this._activePlaybackRun;
      if (typeof document === 'undefined' || !document.hidden) {
        await this.readLatest('active-playback', '/admin/api/playback/active', data => { this.activePlayback = data.sessions; });
      }
      if (this._activePlaybackRun === run && this.isLoggedIn && this.currentPage === 'dashboard') {
        this._activePlaybackTimer = setTimeout(() => this.refreshActivePlayback(), 5000);
      }
    },
    async refreshClientInfo() {
      await this.readLatest('client-info','/admin/api/client-info', s => { this.clientInfo = s; });
    },
    async refreshServers() {
      await Promise.all([
        this.readLatest('upstream','/admin/api/upstream', s => { this.upstreamList = s; }),
        this.readLatest('upstream-activity', '/admin/api/upstream-activity', data => {
          if (Array.isArray(data?.items)) this.upstreamActivity = data;
        }),
        this.refreshUAProfiles(),
        this.refreshProxies()
      ]);
    },
    async refreshProxies() {
      await this.readLatest('proxies','/admin/api/proxies', p => { this.proxyList = p; });
    },
    upstreamActivityLabel(serverId) {
      if (!this.upstreamActivity.enabled) return '';
      const status = this.upstreamActivity.items.find(item => item.serverId === serverId)?.status;
      return { unknown: '暂无观影记录', healthy: '近期有观影', due: '待观影' }[status] || '';
    },
    async refreshUAProfiles() {
      await this.readLatest('ua-library', '/admin/api/ua-library', profiles => {
        if (Array.isArray(profiles)) this.uaProfiles = profiles;
      });
    },
    openUAProfile(profile = null) {
      this.editUAProfileId = profile?.id || null;
      this.uaProfileForm = {
        name: profile?.name || '', userAgent: profile?.userAgent || '', client: profile?.client || '',
        clientVersion: profile?.clientVersion || '', deviceName: profile?.deviceName || '', deviceId: profile?.deviceId || ''
      };
      this.showUAProfileModal = true;
    },
    importUAProfile() {
      if (!this.clientInfo) return;
      this.openUAProfile({ ...this.clientInfo, name: this.clientInfo.deviceName || this.clientInfo.client });
    },
    async saveUAProfile() { return this.runMutation(async () => {
      if (Object.values(this.uaProfileForm).some(value => !value.trim())) {
        this.notifyError('请填写常驻 UA 配置的全部字段'); return;
      }
      const id = this.editUAProfileId;
      try {
        await this.api('/admin/api/ua-library' + (id ? '/' + encodeURIComponent(id) : ''), {
          method: id ? 'PUT' : 'POST', body: JSON.stringify(this.uaProfileForm)
        });
        this.showUAProfileModal = false;
        this.notify('常驻 UA 配置已保存', 'success');
        await this.refreshUAProfiles();
      } catch(e) { this.notifyError(e.message); }
    }); },
    async deleteUAProfile(profile) {
      if (profile.usedBy?.length) return;
      return this.confirmMutation('删除常驻 UA 配置', '删除常驻 UA 配置「' + profile.name + '」？', async () => {
        try {
          await this.api('/admin/api/ua-library/' + encodeURIComponent(profile.id), { method:'DELETE' });
          this.notify('常驻 UA 配置已删除', 'success');
          await this.refreshUAProfiles();
        } catch(e) {
          this.notifyError(e.code === 'UA_PROFILE_IN_USE' ? '仍有上游使用此常驻 UA 配置' : e.message);
        }
      });
    },
    async refreshSettings() {
      await this.readLatest('settings','/admin/api/settings', s => {
        this.settings = { ...this.settings, ...s, adminPassword: '', currentPassword: '', timeouts: s.timeouts || this.settings.timeouts, keepalive: s.keepalive || this.settings.keepalive };
        this.adminUsernameOriginal = s.adminUsername || '';
      });
    },
    async saveSettings() { return this.runMutation(async () => {
      const threshold = this.settings.keepalive?.thresholdDays;
      if (threshold !== undefined && (!Number.isInteger(threshold) || threshold < 1 || threshold > 365)) {
        this.notifyError('观影提醒阈值必须为 1 至 365 天的整数'); return;
      }
      const nextUsername = (this.settings.adminUsername || '').trim();
      const usernameChanged = !!nextUsername && nextUsername !== this.adminUsernameOriginal;
      const passwordChanged = !!this.settings.adminPassword;
      if ((usernameChanged || passwordChanged) && !this.settings.currentPassword) { this.notifyError('修改管理员用户名或密码时，必须输入当前密码'); return; }
      if (passwordChanged && (this.settings.adminPassword.length < 8 || this.settings.adminPassword.length > 128)) { this.notifyError('密码长度必须介于 8 和 128 之间'); return; }
      try {
        await this.api('/admin/api/settings', { method:'PUT', body:JSON.stringify(this.settings) });
        this.saveSuccess = true;
        this.adminUsernameOriginal = this.settings.adminUsername || this.adminUsernameOriginal;
        this.settings.adminPassword = ''; this.settings.currentPassword = '';
        clearTimeout(this._settingsSuccessTimer);
        this._settingsSuccessTimer = setTimeout(() => this.saveSuccess = false, 3000);
      } catch(e) { this.notifyError('保存失败：' + (e.message || '未知错误')); }
    }); },
    async refreshLogs() {
      const request = this._logsLoadingRequest = (this._logsLoadingRequest || 0) + 1;
      this.isLoadingLogs = true;
      await this.readLatest('logs','/admin/api/logs?limit=500', entries => {
        this.logs = entries;
        this.$nextTick(() => { const b=this.$refs.logBox; if(b) b.scrollTop=b.scrollHeight; });
      });
      if (request === this._logsLoadingRequest) this.isLoadingLogs = false;
    },
    async downloadLogs() {
      if (this.downloadingLogs || typeof document === 'undefined') return;
      this.downloadingLogs = true;
      let objectUrl;
      try {
        const t = localStorage.getItem('eio_token');
        const res = await fetch('/admin/api/logs/download', { headers: t ? { 'X-Emby-Token': t } : {} });
        if (res.status === 401) { this.endSession(); return; }
        if (!res.ok) throw new Error('HTTP ' + res.status);
        const blob = await res.blob();
        const a = document.createElement('a');
        objectUrl = URL.createObjectURL(blob);
        a.href = objectUrl;
        a.download = 'emby-in-one.log';
        a.click();
      } catch(e) { this.notifyError('下载失败：' + (e.message || '网络异常')); }
      finally {
        if (objectUrl) {
          if (typeof window === 'undefined') URL.revokeObjectURL(objectUrl);
          else { const urlToRevoke = objectUrl; window.setTimeout(() => URL.revokeObjectURL(urlToRevoke), 1000); }
        }
        this.downloadingLogs = false;
      }
    },
    async clearLogs() {
      return this.confirmMutation('清空日志', '确认清空所有日志？此操作无法撤销。', async () => {
        try {
          await this.api('/admin/api/logs', { method:'DELETE' });
          this.invalidateReads();
          this.logs = [];
          this.notify('日志已清空', 'success');
        } catch(e) { this.notifyError('清空失败：' + (e.message || '未知错误')); }
      }, '清空日志');
    },
    getProxyName(id) { const p = this.proxyList.find(x => x.id === id); return p ? p.name : '不使用'; },
    capacityUsage(s) {
      const assigned = Number.isInteger(s.assignedUsers) && s.assignedUsers >= 0 ? s.assignedUsers : '未知';
      const limit = s.maxConcurrent === 0 ? '不限' : s.maxConcurrent;
      return `${assigned} / ${limit}`;
    },
    serverAssignedUsers() {
      const target = this.editID ?? this.editIndex;
      if(target === null || target === undefined) return 0;
      const server = this.upstreamList.find(s => (s.id || s.index) === target);
      return server && Number.isInteger(server.assignedUsers) ? server.assignedUsers : '未知';
    },
    isCapacityConflict(e) { return e.status === 409 && ['UPSTREAM_CAPACITY_FULL','UPSTREAM_CAPACITY_BELOW_ASSIGNED'].includes(e.code); },
    capacityErrorMessage(e) {
      if(!this.isCapacityConflict(e)) return e.message || '未知错误';
      const server = this.upstreamList.find(s => s.id === e.serverId);
      const name = server?.name || e.serverId || '上游服务器';
      if(!Number.isInteger(e.assigned) || !Number.isInteger(e.limit)) return e.message || '授权容量冲突，请刷新后重试';
      if(e.code === 'UPSTREAM_CAPACITY_FULL') return `${name} 的授权容量已满（已授权 ${e.assigned} 人，上限 ${e.limit} 人）。请取消其他用户授权或提高同播数量限制。`;
      return `${name} 的同播数量限制不能低于已授权用户数（已授权 ${e.assigned} 人，提交上限 ${e.limit} 人）。请先减少授权或提高限制。`;
    },
    async refreshCapacity() { await this.readLatest('upstream','/admin/api/upstream', s => { this.upstreamList = s; }); },
    async toggleServerAggregation(server) { return this.runMutation(async () => {
      try {
        await this.api('/admin/api/upstream/' + (server.id || server.index) + '/aggregation', {
          method:'PATCH', body:JSON.stringify({aggregationDisabled: !server.aggregationDisabled})
        });
        await Promise.all([this.refreshServers(), this.refreshDashboard()]);
      } catch(e) { this.notifyError(e.message); }
    }); },
    openAddServer() { this.editID = null; this.editIndex = null; this.serverForm = { name:'', url:'', streamingUrlsText:'', authType:'password', spoofClient:'none', residentProfileId:'', followRedirects:true, aggregationDisabled:false, proxyId:null, priorityMetadata:false, maxConcurrent:0, customUserAgent:'', customClient:'', customClientVersion:'', customDeviceName:'', customDeviceId:'' }; this.showModal = true; },
    editServer(s) { this.editID = s.id || s.index; this.editIndex = s.index; this.serverForm = { ...s, residentProfileId: s.residentProfileId || '', maxConcurrent: s.maxConcurrent || 0, streamingUrlsText: (s.streamingUrls && s.streamingUrls.length ? s.streamingUrls : (s.streamingUrl ? [s.streamingUrl] : [])).join('\n'), customUserAgent: s.customUserAgent || '', customClient: s.customClient || '', customClientVersion: s.customClientVersion || '', customDeviceName: s.customDeviceName || '', customDeviceId: s.customDeviceId || '' }; this.showModal = true; },
    async saveServer() { return this.runMutation(async () => {
      if(!Number.isSafeInteger(this.serverForm.maxConcurrent) || this.serverForm.maxConcurrent < 0) { this.notifyError('同播数量限制必须为非负整数，0 表示不限'); return; }
      if (this.serverForm.spoofClient === 'resident' && !this.uaProfiles.some(profile => profile.id === this.serverForm.residentProfileId)) {
        this.notifyError('请选择有效的常驻 UA 配置'); return;
      }
      const target = this.editID !== null && this.editID !== undefined ? this.editID : this.editIndex;
      const m = target === null || target === undefined ? 'POST' : 'PUT';
      const payload = { ...this.serverForm, streamingUrls: (this.serverForm.streamingUrlsText || '').split(/[\n,]/).map(x => x.trim()).filter(x => x !== '') };
      delete payload.streamingUrlsText;
      delete payload.assignedUsers;
      try {
        const res = await this.api('/admin/api/upstream' + (target===null||target===undefined?'':'/'+target), { method:m, body:JSON.stringify(payload) });
        if (res.warning) this.notifyWarning('提示：' + res.warning);
        else this.notify('上游节点已保存', 'success');
        this.showModal = false;
        await Promise.all([this.refreshServers(), this.refreshDashboard()]);
      } catch (e) {
        if(this.isCapacityConflict(e)) await this.refreshCapacity();
        this.notifyError('保存失败：' + this.capacityErrorMessage(e));
      }
    }); },
    async deleteServer(id) { return this.confirmMutation('删除上游节点', '删除服务器？此操作无法撤销。', async () => {
      this.deletingServerId = id;
      try {
        await this.api('/admin/api/upstream/'+id, { method:'DELETE' });
        this.upstreamList = this.upstreamList.filter(s => (s.id || s.index) !== id);
        this.notify('上游节点已删除', 'success');
        await Promise.all([this.refreshServers(),this.refreshDashboard()]);
      } catch(e) { this.notifyError('删除失败：' + (e.message || '未知错误')); }
      finally { this.deletingServerId = null; }
    }); },
    async reconnectServer(id) { return this.runMutation(async () => {
      try { await this.api('/admin/api/upstream/'+id+'/reconnect', { method:'POST' }); this.notify('已触发节点重连', 'success'); await this.refreshServers(); }
      catch(e) { this.notifyError('重连失败：' + (e.message || '未知错误')); }
    }); },
    async reorder(from, to) { return this.runMutation(async () => {
      try {
        await this.api('/admin/api/upstream/reorder', { method:'POST', body:JSON.stringify({fromIndex:from, toIndex:to}) });
        const list = this.upstreamList.slice();
        if(from>=0 && to>=0 && from<list.length && to<list.length) {
          list.splice(to,0,list.splice(from,1)[0]); this.upstreamList = list;
        }
        await this.refreshServers();
      } catch(e) { this.notifyError('排序失败：' + (e.message || '未知错误')); }
    }); },
    openAddProxy() { this.proxyForm = { name:'', url:'' }; this.proxyTestState = { loading: false, result: null }; this.showProxyModal = true; },
    async testProxy(proxyUrl, targetUrl) {
      try {
        const res = await this.api('/admin/api/proxies/test', { method:'POST', body:JSON.stringify({ proxyUrl, targetUrl }) });
        return res;
      } catch(e) {
        return { success: false, latency: 0, error: (e && e.message) ? e.message : '请求失败' };
      }
    },
    async testProxyById(proxyId, targetUrl) {
      try {
        const res = await this.api('/admin/api/proxies/test', { method:'POST', body:JSON.stringify({ proxyId, targetUrl }) });
        return res;
      } catch(e) {
        return { success: false, latency: 0, error: (e && e.message) ? e.message : '请求失败' };
      }
    },
    async testProxyModal() {
      if(this.proxyTestState.loading) return;
      if (!this.proxyForm.url) { this.notifyError('请先填写代理 URL'); return; }
      const state = this.proxyTestState;
      const url = this.proxyForm.url;
      state.loading = true;
      state.result = null;
      try {
        const result = await this.testProxy(url, 'https://www.google.com');
        if (this.proxyForm.url === url) state.result = result;
      } finally { state.loading = false; }
    },
    async testProxyCard(p) {
      if(p.testing || this.proxyResults[p.id]?.loading) return;
      p.testing = true;
      this.proxyResults[p.id] = { loading: true, checks: [] };
      const state = this.proxyResults[p.id];
      const bound = this.upstreamList.find(s => s.proxyId === p.id);
      try {
        const external = await this.testProxyById(p.id, 'https://www.google.com');
        state.checks.push({ label:'Google', ...external });
        if (bound) {
          const upstream = await this.testProxyById(p.id, bound.url);
          state.checks.push({ label:bound.name, ...upstream });
        }
      } finally {
        state.loading = false;
        p.testing = false;
      }
    },
    async saveProxy() { return this.runMutation(async () => {
      try {
        await this.api('/admin/api/proxies', { method:'POST', body:JSON.stringify(this.proxyForm) });
        this.showProxyModal = false;
        this.notify('网络代理已添加', 'success');
        await this.refreshProxies();
      }
      catch(e) { this.notifyError('添加失败：' + (e.message || '未知错误')); }
    }); },
    async deleteProxy(id) { return this.confirmMutation('删除网络代理', '删除代理？请确认绑定的上游仍可连接。', async () => {
      try {
        await this.api('/admin/api/proxies/'+id, { method:'DELETE' });
        this.proxyList = this.proxyList.filter(p => p.id !== id);
        delete this.proxyResults[id];
        this.notify('网络代理已删除', 'success');
        await this.refreshProxies();
      }
      catch(e) { this.notifyError('删除失败：' + (e.message || '未知错误')); }
    }); },
    async refreshUsers() {
      await Promise.all([
        this.readLatest('users','/admin/api/users', u => { this.userList = u; }),
        this.readLatest('upstream','/admin/api/upstream', s => { this.upstreamList = s; })
      ]);
    },
    openAddUser() { this._userLibraryRequest = (this._userLibraryRequest || 0) + 1; this._userHiddenLibraries = {}; this.editUserId = null; this.userPasswordMode = 'set'; this.userLibraryDirty = false; this.userForm = { username:'', password:'', enabled:true, allowedServers:[] }; this.userLibraryGroups = []; this.libraryGroupsLoading = false; this.showUserModal = true; },
    async editUser(u) {
      this.editUserId = u.id;
      this.userForm = { username:u.username, password:'', enabled:u.enabled, allowedServers: u.allowedServers ? [...u.allowedServers] : [] };
      this.userPasswordMode = 'keep';
      this.userLibraryDirty = false;
      this.showUserModal = true;
      this.userLibraryGroups = [];
      this._userHiddenLibraries = { ...(u.hiddenLibraries || {}) };
      await this.refreshUserLibraryGroups();
    },
    async refreshUserLibraryGroups() {
      if(!this.editUserId || !this.showUserModal) return;
      const request = this._userLibraryRequest = (this._userLibraryRequest || 0) + 1;
      const userId = this.editUserId;
      this._userHiddenLibraries ||= {};
      for(const g of this.userLibraryGroups) this._userHiddenLibraries[g.serverId] = g.hiddenIds.slice();
      const scope = this.upstreamList.filter(s => this.userForm.allowedServers.includes(s.id));
      this.libraryGroupsLoading = true;
      try {
        const valid = () => request === this._userLibraryRequest && userId === this.editUserId && this.showUserModal;
        const groups = await this.loadLibraryGroups(scope, this._userHiddenLibraries, partial => {
          if(valid()) this.userLibraryGroups = partial;
        });
        if(valid()) this.userLibraryGroups = groups;
      } finally {
        if(request === this._userLibraryRequest) this.libraryGroupsLoading = false;
      }
    },
    async saveUser() { return this.runMutation(async () => {
      if(this.editUserId && this.libraryGroupsLoading && this.userLibraryDirty) {
        this.notifyError('媒体库显示设置仍在加载，请等待完成后保存，避免丢失勾选修改');
        return;
      }
      try {
        if (this.editUserId) {
          const body = {};
          if (this.userForm.username) body.username = this.userForm.username;
          if (this.userPasswordMode === 'set') {
            if (this.userForm.password.length < 8 || this.userForm.password.length > 128) { this.notifyError('密码长度必须介于 8 和 128 之间'); return; }
            body.password = this.userForm.password;
          } else if (this.userPasswordMode === 'clear') {
            body.password = '';
          }
          body.enabled = this.userForm.enabled;
          body.allowedServers = [...this.userForm.allowedServers];
          // 离线服务器不提交 key（后端保持原配置），在线服务器提交勾选结果（含空数组 = 全部显示）。
          if (!this.libraryGroupsLoading) {
            body.hiddenLibraries = this.groupHiddenPayload(this.userLibraryGroups.filter(g => this.userForm.allowedServers.includes(g.serverId)));
          }
          await this.api('/admin/api/users/' + this.editUserId, { method:'PUT', body:JSON.stringify(body) });
        } else {
          if (!this.userForm.username) { this.notifyError('用户名不能为空'); return; }
          if (this.userForm.password !== '' && (this.userForm.password.length < 8 || this.userForm.password.length > 128)) { this.notifyError('密码长度必须介于 8 和 128 之间'); return; }
          const body = { username:this.userForm.username, password:this.userForm.password, allowedServers: [...this.userForm.allowedServers] };
          await this.api('/admin/api/users', { method:'POST', body:JSON.stringify(body) });
        }
        this._userLibraryRequest = (this._userLibraryRequest || 0) + 1;
        this.showUserModal = false;
        this.notify('用户已保存', 'success');
        await this.refreshUsers();
      } catch(e) {
        if(this.isCapacityConflict(e)) await this.refreshCapacity();
        this.notifyError('保存失败：' + this.capacityErrorMessage(e));
      }
    }); },
    async loadLibraryGroups(servers, hidden, onPartial) {
      hidden = hidden || {};
      const groups = new Array(servers.length);
      await Promise.all(servers.map(async (s, i) => {
        const stored = (hidden[s.id] || []).slice();
        try {
          const libraries = await this.api('/admin/api/upstream/' + (s.id || s.index) + '/libraries');
          // 在线服务器只保留仍存在的库 ID：上游已删除的库在保存时自然清除。
          groups[i] = { serverId: s.id, name: s.name, online: true, libraries: libraries, hiddenIds: stored.filter(id => libraries.some(l => l.id === id)) };
        } catch (e) {
          // 离线服务器保留已存 ID 供显示计数；保存时不提交该组 key。
          groups[i] = { serverId: s.id, name: s.name, online: false, libraries: [], hiddenIds: stored };
        }
        if (onPartial) onPartial(groups.filter(Boolean));
      }));
      return groups;
    },
    markUserLibrariesDirty() { this.userLibraryDirty = true; },
    toggleGroupAll(g, val) { g.hiddenIds = val ? g.libraries.map(l => l.id) : []; if (this.userLibraryGroups.includes(g)) this.userLibraryDirty = true; },
    isGroupAllHidden(g) { return g.libraries.length > 0 && g.libraries.every(l => g.hiddenIds.includes(l.id)); },
    groupHiddenPayload(groups) {
      const payload = {};
      for (const g of groups) {
        if (!g.online) continue; // 离线组不提交 key，后端不触碰其已存配置
        payload[g.serverId] = g.hiddenIds.slice();
      }
      return payload;
    },
    async openAdminHome() {
      this.adminHomeOpen = true;
      this.adminLibraryGroups = [];
      const request = this._adminHomeRequest = (this._adminHomeRequest || 0) + 1;
      this.adminLibraryGroupsLoading = true;
      try {
        const hidden = (await this.api('/admin/api/home-libraries')).hidden || {};
        const valid = () => request === this._adminHomeRequest && this.adminHomeOpen;
        if (!valid()) return;
        const groups = await this.loadLibraryGroups(this.upstreamList, hidden, partial => {
          if (valid()) this.adminLibraryGroups = partial;
        });
        if (valid()) this.adminLibraryGroups = groups;
      } catch(e) {
        if (this.adminHomeOpen && request === this._adminHomeRequest) this.notifyError('读取首页媒体库失败：' + e.message);
      } finally {
        if (request === this._adminHomeRequest) this.adminLibraryGroupsLoading = false;
      }
    },
    async saveAdminHome() { if(this.adminLibraryGroupsLoading) return;
      return this.runMutation(async () => {
        try {
          await this.api('/admin/api/home-libraries', { method:'PUT', body:JSON.stringify({ hidden: this.groupHiddenPayload(this.adminLibraryGroups) }) });
          this._adminHomeRequest = (this._adminHomeRequest || 0) + 1;
          this.adminHomeOpen = false;
          this.notify('首页媒体库设置已保存', 'success');
        } catch(e) { this.notifyError('保存失败：' + (e.message || '未知错误')); }
      });
    },
    async toggleUser(u) { return this.runMutation(async () => {
      try { const enabled = !u.enabled; await this.api('/admin/api/users/' + u.id, { method:'PUT', body:JSON.stringify({enabled}) }); u.enabled = enabled; await this.refreshUsers(); }
      catch(e) { this.notifyError('操作失败：' + (e.message || '未知错误')); }
    }); },
    async deleteUser(id) { return this.confirmMutation('删除用户', '删除用户？该操作不可撤销。', async () => {
      try {
        await this.api('/admin/api/users/' + id, { method:'DELETE' });
        this.userList = this.userList.filter(u => u.id !== id);
        this.notify('用户已删除', 'success');
        await this.refreshUsers();
      }
      catch(e) { this.notifyError('删除失败：' + (e.message || '未知错误')); }
    }); }
  }
}).mount('#app');
