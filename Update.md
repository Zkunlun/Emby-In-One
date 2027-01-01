# Emby-In-One 更新日志

## V1.6.1

发布日期：以 GitHub Release 页面为准（V1.6.1）

> 新增按上游自适应的查询 `Limit` 降级与有界候选分页机制，修复部分上游拒绝大 `Limit`（如 `Limit > 500` 返回 HTTP 400）导致多源剧集缺少版本或筛选返回 `502` 的问题；同时允许显式第 `0` 集（`IndexNumber == 0`，含 `S1E0`、`S2E0`、`S0E0` 等）按普通剧集规则参与聚合，并修复 `NextUp` 中未编号剧集与第 `0` 集的零值碰撞问题。

### 按上游自适应查询 `Limit` 降级与有界候选分页

- **能力缓存与代数隔离**：
  - `UpstreamClient` 新增带 `10` 分钟 TTL、单调收紧与重连代次隔离（`Reconnect` / `ReconnectByID` 自动重置）的运行时 `maxQueryLimit` 能力缓存，避免重连前的在途请求回写旧上限。
  - 标准上游仍按原请求接收 `Limit=5000` 或 `2000`；仅在收到明确 HTTP `400` 时依次探测 `500`、`100` 并在成功后缓存生效上限。
- **剧集、季、容器筛选与未播放计数分页**：
  - 新增 `upstream_limit_fallback.go`，为剧集/季列表、全局用户列表、父容器筛选与季未播放计数提供自适应降级与最多 `10` 页的有界候选分页；续页严格使用实际生效 `Limit`，并兼容 `EnableTotalRecordCount=false`（`TotalRecordCount: 0`）。
  - 仅在首页错误时保留同服旧 ID 失效判定；保留缺失或零值 `TotalRecordCount`，避免不完整分页覆盖季未播放计数。
  - 探测请求前后均复核实时授权，撤权后立即中断且不污染能力缓存或泄漏载荷。
- **批量查询探测与冷启动动态分块**：
  - 普通小批量 `Ids=` 查询（`<= 500`）直接以 `Limit=500` 发起，仅在双端点均返回 HTTP `400` 且有效 `Limit > 500` 时才进一步探测更小上限；探测共享原请求预算并校验返回 `Ids` 归属。
  - `requestChunkedBatchItems` 与父容器/根范围精确筛选改为按实时能力动态分块，并在冷启动发现更低上限发生截断时自动补拉遗漏 ID（包含同服主解析 ID 别名展开）。

### 显式第 `0` 集聚合与 `NextUp` 零值碰撞修复

- **显式 `IndexNumber == 0` 按普通规则聚合**：
  - `media_merge_policy.go` 在候选比较、普通查找键与已保存父剧集查找键中接受显式有效 `IndexNumber == 0`（如 `S1E0`、`S2E0`、`S0E0`），仍须同剧、同季且无 Provider ID 冲突方可合并，并可自动归并历史拆分组、保留旧 ID 别名与观影进度。
  - 缺失、`null`、负数、非整数与字符串等非法集号仍严格拒绝，不会误聚。
- **`NextUp` 严格区分缺失值与显式第 `0` 集**：
  - `media_nextup.go` 改用 `playbackTicksFromBody` 与 `int64` `fallbackIndex` 解析 `ParentIndexNumber` / `IndexNumber`，防止缺失或 `null` 集号/季号被当成 `0` 而在在看或已看 `S1E0`/`S0E0` 时误匹配未编号剧集。

---

## V1.6.0

发布日期：以 GitHub Release 页面为准（V1.6.0）

> 新增每用户可配置继续播放自动清理（`resumeRetentionDays`），支持读时零写入过滤与后台分批索引清理并保留已看与收藏历史；同时新增同服失效旧 ID 自动回退与两阶段 ID 覆盖机制，解决上游切换 ID 规则（如纯数字迁移 UUID）后引发的 `PlaybackInfo` / 播放 `502` 与映射失效问题。

### 每用户继续播放自动清理（Resume Retention）

- **用户级配置与管理后台 UI**：
  - `users` 表启动时幂等迁移新增 `resume_retention_days` 列（`0` = 不限，`1–3650` 天），管理后台「用户管理」新增 `续播保留` 列与编辑抽屉开关/数值输入（沿用严格 CSP、支持 `1–3650` 校验及重复提交错误提示自动滚入可视区）。
  - 管理员账号继续播放由上游服务端维护、不受本地保留策略影响；仅修改普通用户的保留天数不会递增 `auth_revision`，不会吊销现有客户端登录态。
- **读时零写入过滤**：
  - `GetVisibleResumableItems`、`visibleResumeRows`、`GetVisibleNextUpSeries`、`GetVisibleNextUpForSeries`、`readVisibleWatchSQL` 与 `GetVisibleProgressBatch` 均在读时按用户保留截止线过滤超期续播（零写库，保留 `played`、`is_favorite` 与 `last_played` 状态）。
- **后台分批索引清理（Option A）**：
  - 复用现有 30 分钟维护周期，并在收紧保留阈值（`0 -> N` 或调小天数）时即时异步触发；每批处理 200 行（每用户每轮上限 10 批并附带独立兜底清扫），全部查询命中现有索引或主键（零全表扫描）。
  - 纯超期续播记录执行删除（若在规范合并组内覆盖或平齐较旧同组记录，则改为清零进度以防历史旧状态复活）；已看或收藏的超期记录仅清零 `position_ticks` 与 `hidden_from_resume`，不改写 `updated_at` 排序优先级。
  - 每批前均在生命周期读锁下实时复核用户最新保留策略（在线调宽/关闭立即生效）；停机 `Close()` 取消并等待维护协程安全退出后关闭 SQLite。

### 同服失效旧 ID 自动回退与两阶段 ID 覆盖机制

- **Phase A（同服新 ID 优先与跨服顺序保护）**：
  - 合并组在保留合法多版本与既有跨服 `ServerOrder` 优先级的前提下，让同服新观测 ID 优先于历史旧 ID 参与主路由，降低失效旧 ID 抢占导致的播放失败概率；不污染 `LegacyItems` 历史成员关系。
- **Phase B（严格确认后原子覆盖）**：
  - 仅在旧 ID 返回明确 HTTP `400`/`404`、且同服存活兄弟返回精确 HTTP `200` 与路由级有效可用载荷（拒绝非 200、残缺对象与尾随 JSON 垃圾）时触发覆盖；涉及 `SeasonId` / 数字 `Season` / `Episodes` / 过滤容器回退等歧义查询时，必须先经 3 秒有界直查 `GET /Users/{uid}/Items/{staleID}` 确认 `400`/`404`。
  - 变更前在全局锁序（`watchLifecycleMu -> watchPlayback.mu -> IDStore.mu -> WatchStore.mu -> db.withWriteTx`）下复核当前请求实时授权，原子移除失效旧 ID 及其无其他存活归属方的 `mergeSourceRoute` handle，并同步迁移 `user_watch_progress` 与活跃会话缓存中的系列元数据。
  - 保证 `PlaybackInfo` 与直接流请求回退时保留会话与目标版本，字幕/附件等辅助流请求不改写活跃路由或租约；统一脱敏 `PlaybackInfo` HTTP 与非 HTTP 传输错误日志，杜绝暴露上游路径与原始 ID。

---

## V1.5.3

发布日期：以 GitHub Release 页面为准（V1.5.3）

> 彻底修复普通用户观影进度/已看/收藏频繁上报失败、收藏列表与继续观看显示为空（含超过 5000 条媒体库截断以及不支持批量 `Ids=` 查询的第三方 Emby 上游）、管理后台新建/修改/删除用户突发性能毛刺，并彻底移除「不参与聚合（`aggregationDisabled`）」功能，确保所有上游节点统一参与聚合。

### 观影状态可靠性与保号隔离

- **普通用户本地优先可靠落库（Option A）与保号严格分离**：
  - 普通代理用户在 `Playing` / `Progress` / `Stopped` / `PlayedItems` / `FavoriteItems` / `UserData` 及 `HideFromResume` 链路下，仍会尝试转发上游（含跨服/同服合并条目回退与 401/403 同步恢复重试）；即使上游离线、超时或返回错误，仍可靠落盘本地 SQLite `WatchStore` 并返回 `204` 或本地合成的 Emby `UserItemDataDto` `200`。
  - **保号严格分离**：`scheduleKeepaliveVerification` 仅在上游明确返回 `2xx` 时触发，本地兜底绝不伪造保号成功。
  - **乱序与撤权防护**：引入全局单调写入序号、淘汰水位线、`played`/`position` 交叉定序及合并规范 ID 双轨校验，阻断迟到旧请求覆盖新状态；跨源回退与 401 重试响应体排空后均强制复核实时授权，管理员错误响应与日志统一脱敏。
- **客户端协议兼容**：
  - 兼容 `PlaybackInfo` 后跳过 `/Sessions/Playing` 的隐式启动（带代次与单源校验，防止被替代旧会话或多源缓存淘汰误抢写）。
  - 补齐 `Stopped` 与 `UserData` 浮点 Tick 规范化、空 JSON 请求体保留 `Content-Type`。
- **上游 401/403 同步单飞恢复重试**：
  - `UpstreamClient` 引入可等待的 `authDone` singleflight 恢复机制，在拿到全新非空 Token 且通过重放前授权复核后透明单次重试，消除上游会话过期引发的间歇 `502`/`503`。

### 收藏与继续观看查询修复

- **精确查询替代 5000 条截断扫描**：
  - `IsFavorite` / `IsPlayed` / `IsResumable` 等正向本地筛选改为直接查询本地 `WatchStore` 可见记录再按 `Ids=` 字节与数量分片回源拉取元数据，彻底消除超过 5000 条片库时的截断与收藏显示为空。
  - 严格保留 `ParentId` 容器归属（非递归校验直接父级、递归通过 `/Ancestors` 校验并在不可用时自动跨页分页回退，无 5000 条上限截断）、同服/跨服合并兄弟展开与回退、`IncludeItemTypes`/`ExcludeItemTypes`/`MediaTypes`/`Genres`/`Years`/`SearchTerm` 本地二次筛选及 `PersonIds` 跨分片保留。
- **兼容忽略 `Ids=` 批量参数的第三方上游**：
  - `requestBatchItems` / `requestBatchItemsManaged` 新增伪成功 `200` 检测（当上游忽略 `Ids=` 返回根媒体库文件夹等外来条目时，拒绝外来条目并自动回退逐条 `GET /Users/{uid}/Items/{id}`，受控 4 并发拉取并共享预算）。
  - 在 `UpstreamClient` 维护带 10 分钟 TTL 与重连代次隔离的 `detailOnly` 运行时能力缓存，首次探测后后续收藏与继续观看直走逐条详情接口；同时移除 `media_resume.go` 列表请求中的 `MediaSources` 字段并支持续播同服合并兄弟关联。

### 管理后台性能优化与功能清理

- **新建/修改/删除用户突发性能开销优化**：
  - 优化 `scrypt_local.go` 热循环实现零额外内存分配（`BenchmarkScryptKeyAuthParams` 实测分配次数 `-99.25%`、内存 `-68%`，RFC 7914 向量逐字节一致）。
  - 将 `HashPassword` 移出全局与存储锁；收窄用户生命周期锁集合（不再阻塞 `IDStore.mu` 与 `ActivityStore.mu`）；改为单锁内存原地同步替代全表重载，并在未变更时跳过 `captured-headers.json` 落盘。
- **彻底移除「不参与聚合（`aggregationDisabled`）」功能**：
  - 删除后端配置字段、YAML 序列化、`PATCH /admin/api/upstream/{id}/aggregation` 路由、`aggregatedClients` / `aggregatedWatchScopeLocked` / `resolveWatchBrowseRoute` 等全部关联逻辑，以及前端面板开关/筛选/徽章和对应文档（旧版 `config.yaml` 残留的 `aggregationDisabled` 行升级时自动安全忽略）。

---

## V1.5.2

发布日期：以 GitHub Release 页面为准（V1.5.2）

> 修复在管理界面删除高重合上游节点时因逐行 SQLite 清理、共享合并组重复重写与默认 2 MB 缓存导致服务假死近一分钟（DMIT 实测 `57.8s`）的问题，并将删除路径对齐 `V1.5.1` 定向摘除单客户端，避免无关上游全量重载与重连。

### 性能与架构修复

- **预编译语句复用与消除重复写入**：
  - `applyServerCleanupSQL` 先规划合并组变更，跳过 `mergeManagedIDs`（存活合并组 canonical 与 alias）在映射主循环中的重复 SQL 改写；对非合并保留条目，若主实例未变且无额外失效源剪枝，跳过逐行 SQL 写入；其余场景统一复用 `prepare` / `reset` 语句句柄。
  - 新增 `IDStore.writeMergeRemovalForSourceSQL`（保留 `writeMergeRemovalSQL` 兼容包装）：单条主键前缀 `DELETE FROM media_merge_members WHERE server_id = ?` 清理全部被删源成员；快速路径原地 `UPDATE media_merge_groups` 快照，跳过未变更的别名/成员写入与未变主实例的路由改写；回退路径复用全部预编译语句。
  - `cloneMergeGroup` 改为显式深拷贝（移除热路径 JSON 编解码克隆），`mergeGroupInstances` 改为 O(n) 去重并复用实例切片；`publishMergeRemovalLocked` 同步清理 `mergeState.Items` 空桶。
- **SQLite 缓存与索引补齐**：
  - 连接初始化增加 `PRAGMA cache_size = -65536;`（上限 64 MiB，按需分配），缓解大库（~300 MB）删除事务页抖动。
  - 新增 `idx_additional_server`（`id_additional_instances(server_id)`）与 `idx_watch_series_virtual`（`user_watch_progress(series_virtual_id)`），使相关删除与观看进度迁移命中索引（`MULTI-INDEX OR`）。
- **定向摘除单客户端（对齐 `V1.5.1`）**：
  - 新增 `UpstreamPool.RemoveUpstream` 替代删除路径中的全量 `Reload`，保留其余上游 `*UpstreamClient` 实例、会话、连接池与健康巡检定时器；在 `p.mu.Lock()` 内原子更新 `ServerIndex` 与 `p.clients`。
  - `serverIndexValue()` 改为受 `c.mu.RLock()` 保护；`refreshUserIDSnapshot` 在 `p.mu.RLock()` 内原子校验代数并发布快照；管理列表优先按稳定 `upstream.ID` 匹配；`handleAdminUpstreamReconnect` 仅在无稳定 ID 时才允许按 `index` 回退。

### 一致性与自愈

- 启动加载 `id_additional_instances` 与合并组时记录重复行与 persisted-only 路由不一致（`RoutingMismatch` / `RoutingMismatchSources`，不阻断启动）；删除相关上游时自动绕过快速路径执行全量重写自愈，提交后清除标记。
- 空移除计划组显式将 canonical 与全部 alias 纳入 `removedVirtualIDs` 去重删除，防止孤立映射与观看记录残留；合并组写入移至 `user_watch_progress` 迁移之前，并补齐过期第三方源观看定位符迁移（保留合法副源记录）。
- 新增/补强 13 项跨服共享删除、自愈、回滚、恢复、并发隔离与 SQLite 查询计划回归测试（4k 共享合并组 + 2k 独立 + 1k 单源夹具非 `-race` 约 `371ms`）。

---

## V1.5.1

发布日期：以 GitHub Release 页面为准（V1.5.1）

> 修复编辑或新增单个上游节点时触发全量 `LoginAll()` 导致其他上游频繁收到登录提醒、并在重载期间打断在途请求的问题。

### 修复

- **定向替换目标上游客户端（`UpstreamPool.ReplaceUpstream`）**：新增/编辑单个上游时，原样保留所有其他上游的 `*UpstreamClient` 实例、会话与在途请求（零重登、零退役、零打断）。
- **直接复用验证通过的认证会话**：`validateUpstreamConnectivity` 返回已登录的目标 `Client`，`ReplaceUpstream` 直接将其上线发布，避免编辑自身时产生“先离线再异步重登”的二次登录与竞态窗口；HTTP 响应中的 `online` 状态立即准确。
- **保护退避与 passthrough 延迟场景**：仅在未完成新验证（`validated == nil`）且 `carryKey` 一致时沿用旧会话与失败退避；验证通过的新会话不再继承旧失败退避，避免抑制后续异常恢复；发布后立即触发 `triggerStreamProbe()` 刷新新线路状态。
- 新增回归测试 `TestAdminUpstreamUpdateAndCreateOnlyReloginTarget`，覆盖编辑/新增隔离、原指针在途请求存活、退避清理与延迟场景会话保留。

---

## V1.5.0

发布日期：以 GitHub Release 页面为准（V1.5.0）

> 新增**上游保号提醒（Telegram）**功能：支持每个上游独立配置保号开关与保号周期、管理面板直接配置 Telegram `Bot Token` 与多目标 `Chat ID`、绕过本地 `WatchStore` 直查上游 `UserData` 确认有效观影进度，并在每天北京时间 21:00 合并推送临期/今日到期/已过期提醒（仅监测与提醒，绝不操作上游在线状态、启停或删除）。

### 新增功能

- **每上游独立保号规则**：删除全局默认 `thresholdDays`（7 天）；旧版 `config.yaml` 中的 `keepalive.thresholdDays` 解析时静默忽略，升级无缝启动。添加与编辑上游节点时均支持独立开启 `keepaliveEnabled` 并设置 `keepaliveDays`（1–365 天）；现有上游默认关闭，由管理员按需编辑开启。
- **管理面板 Telegram 推送配置**：在「设置 → Telegram 保号提醒推送」中直接填写总开关、`Bot Token`（API 永不回显明文，仅返回 `hasBotToken` 与掩码 `botTokenMasked`，留空保留原值、支持 `clearBotToken` 清空，强制格式校验并严格脱敏日志与错误）、多目标 `Chat ID`（用户/群组/频道）、可选复用现有网络代理（删除绑定代理自动清空 `keepalive.proxyId`）及「发送测试消息」按钮（`POST /admin/api/keepalive/test`）。
- **严格保号判定（直查上游 `UserData`）**：移除 `stream` / `redirect` / `playing` 宽泛触发，仅在客户端上报并获上游 2xx 确认的 `Progress` / `Stopped`（含旧版 `PlayingItems` 与 `/Delete` 兼容接口）后，异步节流直查上游 `GET /Users/{uid}/Items/{itemId}?Fields=UserData`（绕过本地 `WatchStore` 覆盖）。要求 `LastPlayedDate` 处于时钟偏差窗口内且严格新于既有记录；无 `LastPlayedDate` 时要求显式前置观测且 `ticks` 严格递增或 `Played` 从 `false → true`。按尝试时间限流（`Progress` 5 分钟、`Stopped` 1 分钟），慢速 `Progress` 期间队列保留最新 `Stopped`；同时提供带二次确认的手动「标记已保号」（`POST /admin/api/upstream/{id}/keepalive-reset`）。
- **固定北京时间 21:00 合并提醒**：独立后台协程每 10 分钟巡检，固定 `UTC+8`（不依赖宿主机 `tzdata`）`21:00–21:59` 窗口内将临期（剩余 ≤ 3 天）、今日到期（剩 0 天）及已过期 `X` 天的已启用上游合并为 1 条纯文本 TG 消息；无预警静默、逐目标即时落库送达状态（失败目标仅补发未送达者，不重发已送达者），64 KiB 响应读取上限并显式校验 JSON 解码；即使全局推送总开关关闭，已开启保号的上游仍持续验证并记录观影时间。

### 升级兼容与安全

- 启动时幂等为 `upstream_watch_activity` 增加 `baseline_at` 列，并清理旧版未验证事件行（`last_event_kind NOT LIKE 'verified_%'`）；新增 `keepalive_reminder_state` 存储 `last_reminded_date` 与逐目标送达状态。
- 开启保号时先持久化 `EnsureBaseline` / `ResetBaseline` 再发布配置，避免与调度器竞态误报；`watchLifecycleMu.RLock()` 保护快照与基准初始化；`stopKeepaliveWorkers()` 在关闭 SQLite 前统一取消并等待验证与调度协程退出。
- 前端预编译产物 `public/admin.js` 已同步更新，严格 CSP 无退化。

---

## V1.4.25

发布日期：以 GitHub Release 页面为准（V1.4.25）

> 修复 `proxy` 模式下跨域名 `302` 重定向流（如 `[UHD]` 等 302-to-CDN 源站）固定 `401` 播放失败、流请求头裁剪与失败流误锁租约 `429` 问题；同时完成 `/Items/Counts` 无缓存实时并发汇总瘦身重构与无生产调用死代码清理，净减 **3,400+ 行**代码。

### 播放代理修复（P0）

- **跨主机 `302` 重定向保留鉴权与原始查询参数**：为 `streamHTTPClient` 引入独立 `streamRedirectPolicy`，保留跳数上限、协议校验与 `upstreamSSRFPolicy.checkURLTarget`，移除流跳转上的 `stripRedirectCredentials`，完整保留上游 `302 Location` 自带的 `api_key` 等查询参数及请求头，并在跨域名跳转时从上一跳补回被 Go `net/http` 丢弃的 `Authorization`。
- **防止 CDN `401`/`403` 误触发源站重登**：`stream` 最终响应来自与本次上游 `base` 不同源的地址时，不再盲目触发 `onAuthError` 自动重登。
- **透传流请求端到端头并严格隔离身份与反代头**：`streamRequestHeaders` 改为透传客户端非逐跳头，仅排除 HTTP 逐跳头与 `Connection` 点名头（跳过空 token）、`Cookie`、入口反代头（`Forwarded` / `X-Forwarded-*` / `X-Real-Ip`）、浏览器来源头（`Origin` / `Referer`）、5 个客户端身份头（统一交由 `identityHeaders` + `applyHeaders` 处理，避免 `passthrough` 模式下播放引擎 UA 混写覆盖已捕获身份）及客户端本地鉴权头；`StreamWithMethod` 合并请求头改为保留多值。
- **主音视频流失败释放 fenced 播放租约**：在主音视频 `GET` 请求发出前捕获租约 revision（不依赖 `streamIdle`），硬传输失败（非取消/超时/准备错误）或返回 `>= 400`（排除 `416 Range Not Satisfiable`）时释放仍匹配的租约，防止单次失败将其他设备锁定 3 分钟返回 `429`；保留 `PlaybackInfo` 既有租约契约。

### 架构瘦身与清理（P1）

- **`/Items/Counts` 无缓存实时并发汇总**：将原 6 个 `media_counts_*` 文件（缓存、HMAC 签名键、三代版本号、后台双 worker 定时轮询及 14 个关联文件中的旧钩子）重构为单个精简的 `internal/backend/media_counts.go`（116 行）：
  - 兼容 `/Items/Counts` 与 `/emby/Items/Counts`（`GET` / `HEAD`、`Cache-Control: private, no-store`），严格保留权限过滤、`aggregationDisabled` 隔离、`UserId` 跨用户 `403`、14 个官方字段交集汇总、`*big.Int` 防溢出及飞行中撤权二次校验；
  - 消除单个上游缺快照导致整接口 `503` 的脆性（部分失败降级返回成功来源，全失败返回 `502`，无可用上游返回全 `0`）；放行无害客户端元数据与附加参数，不再硬拒绝 `400`。
  - 同步刷新 `docs/media-counts.md` 与 `docs/en/media-counts.md`。
- **死代码清理**：将无任何生产调用方的 `internal/backend/outbound_diagnostics.go` 原样迁至 `internal/backend/outbound_diagnostics_helpers_test.go`，从生产二进制中移除。

---

## V1.4.24

发布日期：以 GitHub Release 页面为准（V1.4.24）

> 将管理面板（`/admin/`）全面升级为 **Linear / Cloudflare 极客控制台风格**（React 19 + TypeScript + Vite + Tailwind CSS），补齐上游健康延迟/流状态明细与 SSE 实时日志流，并彻底移除 CSP `'unsafe-eval'`；Emby 客户端转发、聚合与虚拟 ID 主链路保持零回归。

### 管理面板重构（`web/` → `public/`）

- **全新设计体系与双主题**：深色默认 / 浅色切换（持久化至 `localStorage`），统一 `Emby-In-One` 品牌与「上游节点 / 添加节点」术语，全局 `tabular-nums` 等宽数字、自托管 SVG Favicon 与 `Ctrl+K` 快速跳转面板。
- **信息架构与 Hash 路由**：接入 `#/overview`、`#/logs`、`#/upstreams`、`#/network`、`#/users`、`#/settings`（支持浏览器前进/后退与刷新保留视图），重构 6 大核心页面：
  - **概览**：4 格核心 KPI（在线节点、活跃播放、保活预警、ID 映射池）+ 右栏实时播放与最近异常事件；「上游健康速览」默认折叠并按离线/错误/保活预警优先置顶，支持一键展开其余节点及「管理全部 →」跳转上游节点。
  - **运行日志**：类终端视口，通过认证头 `X-Emby-Token` 消费 SSE 实时流，断流自动回退轮询并支持暂停、过滤、复制、下载与确认清空。
  - **上游节点**：紧凑路由表、拖拽与键盘排序、状态筛选、一键测活、右侧分 Tab 编辑抽屉及 `···` 操作菜单。
  - **UA 与代理**：合并「常驻 UA 库」与「网络代理」双 Tab，固定列宽复制对齐、占用删除灰显保护、顶部已捕获客户端一键导入条及代理内联测速。
  - **用户与媒体库**：管理员作为列表首行与普通用户统一展示「首页库显示」入口，严格保留普通用户密码 `keep / set / clear` 三态契约。
  - **全局设置**：Sticky 未保存变更条、超时参数内置 `ms` 单位与实时秒数换算，并将「管理员账户安全」独立为弹窗且强制校验当前密码。
- **构建与安全收紧**：预编译产物提交入库（`public/admin.html`、`public/admin.js`、`public/vendor/panel.css`、`public/vendor/favicon.svg`），移除旧 `vue.global.prod.js`、`lucide.min.js` 及冗余 `tailwind.css`；`admin.js` gzip 体积降至约 83 KB，Go/Docker/Release 全程无需 Node。

### 后端管理 API 与 CSP 加固

- `GET /admin/api/status` 与 `GET /admin/api/upstream` 新增向后兼容只读字段 `latencyMs`、`lastCheckAt`、`lastError`（脱敏）及 `streamingUrlStates`（`unknown` / `alive` / `dead`，地址脱敏）。
- `UpstreamPool.Reload()` 保留诊断样本，手动 `Reconnect` 立即刷新延迟并清除陈旧错误；健康探测复用节点非凭据 UA 并排空响应体以复用 keep-alive 连接。
- 新增管理员鉴权 SSE 接口 `GET /admin/api/logs/stream`（`snapshot` + `entry` + 20s 心跳、绕过 gzip、防慢客户端阻塞，停机前主动关闭订阅避免拖慢优雅关闭）。
- 彻底移除管理面板 CSP 中的 `'unsafe-eval'`，`script-src` 收紧为纯 `'self'`；兼容无 `AbortSignal.any()` 的旧版浏览器，节点编辑抽屉自动补拉缺失的 UA 库/代理列表。

---

## V1.4.23

发布日期：以 GitHub Release 页面为准（V1.4.23）

> 全面重构管理面板（`/admin/`）为极简浅色现代控制台风格（Light Minimalist），重构全站信息架构、表单分组与交互反馈，同时保持零后端 API 变更、严格 CSP 自托管合规与既有管理契约 100% 兼容。

### 管理面板视觉与信息架构重构

- 全新极简浅色设计体系：采用低饱和柔和灰白表层（`#FAFAFA` / `#FFFFFF`）、极细边框与深墨黑主操作按钮，统一等宽数字（`tabular-nums`）、状态圆点胶囊、分段筛选器与现代滑块开关。
- 统一应用外壳与响应式导航：左侧分组侧边栏（运行监控 / 资源配置 / 系统与权限），将「已捕获客户端」收敛至侧边栏底部紧凑状态卡并支持一键复制 UA；7 个页面统一页头布局，移动端改为单吸顶顶栏避免压缩内容视口。
- 全页面与弹窗精细化升级：
  - **系统概览**：重构 4 格 KPI 卡片与「活跃播放会话」间距/脉动状态点/空状态展示；
  - **上游节点**：收敛节点名称与地址双行排版，防表头挤压，清晰分离在线态、聚合切换与保活状态；「添加/编辑上游」弹窗按功能分区组织；
  - **常驻 UA 库 / 用户管理 / 网络代理**：统一页头操作与标签列表展示，代理连通性测速结果改为卡片内联展示延迟与错误信息；
  - **全局设置 / 运行日志**：升级为双栏分节设置页；日志页新增分段级别过滤、匹配计数、换行切换与高对比终端视口。

### 交互体验与安全加固

- 新增应用内 Toast 通知队列（自动限流与关闭）与破坏性操作确认弹窗（支持 `Esc` 关闭与焦点恢复），替代浏览器原生 `alert`/`confirm` 弹窗。
- 强化管理会话清理：登录成功、主动退出登录及 `401` 会话过期时立即清空登录表单密码与前端内存中的会话敏感数据，并取消在途页面刷新定时器防止冗余请求。
- 继续严格遵守 `style-src 'self'` / `script-src 'self'` 自托管资源与零内联样式/脚本 CSP 规范，已完成前端契约测试、Go 面板资产测试及实机预览验收。

---

## V1.4.22

发布日期：以 GitHub Release 页面为准（V1.4.22）

> 汇总原生 Emby 客户端兼容增强、传输安全与性能稳定性加固，以及管理面板运维管控新特性；已完成全量回归测试、独立对抗审查及生产环境真实客户端 A/B 验收。

### 原生 Emby 客户端兼容

- 聚合列表支持更多原生排序字段，并在合并、筛选后统一分页。对拒绝批量 `Ids` 查询的上游提供有界回退。
- 支持表单登录、旧令牌头和原生客户端的 `/Users/Me`、`/Items/Prefixes`。显示偏好和用户设置按用户、目标与客户端持久化。
- 支持续播隐藏并保留原播放进度。修复代理播放与字幕地址中的媒体源标识，保持同一条目多版本可选。

### 传输与稳定性

- 加强代理响应的凭据隔离、管理令牌撤销和上游认证退避。上游认证遵守 `Retry-After`，普通业务流量限流与认证退避分开处理。
- 选择性压缩 JSON、为管理面板静态资源提供 `ETag`，批量处理 SQLite 映射与观看状态。主来源缺少海报时，从已授权的副本补齐。
- 可选的 `timeouts.streamIdle` 限制媒体流读空闲时长，默认关闭。

### 管理功能

- 可暂停单个上游参加首页、搜索、计数和续播等聚合列表。已授权的条目直达与播放继续可用。
- 新增当前播放面板、默认关闭的被动观影保活提醒，以及可复用的常驻 UA 配置。

---

## V1.4.21

发布日期：以 GitHub Release 页面为准（V1.4.21）

> 基于 V1.4.19 之后的演进提交，统一所有响应路径的媒体版本显示名称（纯结构化元数据提取 + 统一 `[来源]` 标记），并汇总包含海报墙多上游回退、剧集分集 `MediaSources` 保护与删除上游批量清理优化。严格保持零业务缓存、零外部依赖与既有鉴权/合并身份边界。

### 媒体版本显示名称统一化（纯结构化提取）

- 新增纯结构化格式化器 `formatMediaSourceDisplayName`，将 `MediaSources[].Name` 统一规范为紧凑格式 `分辨率 动态范围 码率 [来源]`（如 `4K HDR 8.2M [UHD]`、`1080p SDR 1.7M [终点站]`、`4K DV 52.6M [SNTP]`），彻底解决不同上游命名风格割裂、名称过长截断来源服务器的问题；单上游与多上游条目一律显示 `[来源]`。
- **零文件名猜词**：严格从上游 Emby API 返回的 `MediaStreams`（主视频流优先 `IsDefault: true`）与 `MediaSource` 结构化字段提取：
  - 分辨率按 `Width`/`Height` 联合判定（准确识别 `3840×1608`、`1920×800` 等宽银幕裁边）；
  - 动态范围按 `DV` > `HDR10+` > `HLG` > `HDR` > `SDR` 优先级判定，并结合 `ColorTransfer`（`smpte2084` / `arib-std-b67`）纠正部分上游 `VideoRange` 误标 `SDR` 的情况；
  - 码率优先取 `MediaSource.Bitrate`，依次回退视频流 `BitRate` 与 `Size/RunTimeTicks` 推算，采用十进制紧凑单位（如 `8.2M`、`950K`）；无视频流条目（如原盘 ISO）平滑降级，三项全空时幂等回退原始名 + `[来源]`。
- `mergeSourceDisplayMetadata` 补齐 `VideoRange`、`VideoRangeType`、`ExtendedVideoType`、`ExtendedVideoSubType`、`ExtendedVideoSubTypeDescription`、`ColorTransfer`、`ColorPrimaries`、`ColorSpace` 八项非空字符串只读展示字段，防止详情页按需水合出的多版本丢失动态范围。
- 统一覆盖 **Item Detail、PlaybackInfo、Items/Episodes/NextUp/Resume（含带 `ParentId` 的管理员 Resume）、ThemeMedia 与 Fallback Proxy** 全响应路径；格式化仅作用于响应投影克隆层，零污染 `IDStore` 与 `media_merge_*` 合并身份。

### 汇总包含自 V1.4.19 以来的既有修复与优化

- 海报墙图片代理在主上游返回任意 `4xx`/`5xx` 或传输错误时，按权限过滤后的在线上游自动串行回退（`V1.4.20` 源码已合入）。
- 剧集分集列表保留 `MediaSources` 并阻断上游 `LocationType: Virtual` 污染。
- 管理端删除上游时改为批量清理合并组与增量更新 `IDStore`，显著降低删除阻塞耗时。

### 回归测试与实机验收

- 新增单元与 HTTP 端到端回归测试覆盖实机样本、零文件名解析、宽银幕/ISO 降级、三路径虚拟 ID 精确映射一致性、水合字段保留、带 `ParentId` Resume、ThemeMedia 与 Fallback Proxy 旁路；`go vet ./...`、`-race` 定向回归、变异检查与独立对抗审查全部通过。
- DMIT 生产环境实机部署核验通过，并已完成真实客户端 A/B 验收。

---

## V1.4.19

发布日期：以 GitHub Release 页面为准（V1.4.19）

> 基于 V1.4.18，围绕首页海报墙图片加载、媒体库加载与 Proxy 模式起播速度实施 Go 源码层专项性能优化。严格保持零业务缓存、零外部依赖，不改变既有鉴权、隐藏库规则、Token 脱敏与 SSRF 安全边界。

### 图片加载与客户端缓存优化

- 透传客户端条件请求头 `If-None-Match` / `If-Modified-Since` 至上游，并单独处理 `304 Not Modified`（保留 `ETag`、`Last-Modified`、`Expires` 与正常 `Cache-Control`，不再误写 `no-store` 或响应体）。
- 规范化图片 `Cache-Control`：带 `tag` 参数的内容寻址图片下发 `public, max-age=2592000, immutable`（30 天），无 `tag` 图片保持 `public, max-age=86400`，确保 SenPlayer、VividPlayer、Hills 等客户端本地海报缓存生效。
- 新增纯标准库在途图片请求合并（Singleflight，请求结束即释放、零缓存留存），严格在鉴权通过后生效，带条件头与 `HEAD` 请求旁路，使用 `context.WithoutCancel` 隔离并发取消；修复 `HEAD` 请求不再强转 `GET` 拉取响应体，消除已认证请求重复查询 `IDStore`，并引入 32KB `sync.Pool` 缓冲池。

### 底层连接池、媒体库加载与起播链路优化

- 调大上游 `http.Transport` 连接池至 `MaxIdleConns: 256`、`MaxIdleConnsPerHost: 64`、`ReadBufferSize/WriteBufferSize: 64KB`；`validatingDialer` 校验后直接对已解析 IP 拨号，消除冷建连二次 DNS 查询；`UpstreamClient` 预建复用 `streamHTTPClient`；`UpstreamPool` 维护只读原子快照消除每请求 `Clients()` 深拷贝锁风暴。
- `IDStore.GetOrCreateVirtualID` 改为 `RLock` 快路径 + `Lock` 双检，初始化增加 SQLite `PRAGMA synchronous = NORMAL` 与 `temp_store = MEMORY`；移除 `handleUserViews` 冗余 `deepCloneMap` 并修复 `aggregation.go` 定时器释放。
- `PlaybackInfo` 放开 4 worker 并发上限并在首个有效源返回后启用 500ms 宽限期早退，POST 顶层浅拷贝替代对 `DeviceProfile` 的 JSON 深拷贝；流代理新增 `15s` `ResponseHeaderTimeout`、128KB `sync.Pool` 缓冲池与首包 `Flush()`，并合并 HLS `m3u8` 为单遍重写。

### 回归测试与实机验收

- 新增 7 项定向单元测试（覆盖图片 `tag`/无 `tag` 缓存头、`304` 透传、`HEAD`、Singleflight 合并与取消隔离、`IDStore` 并发读写、`PlaybackInfo` 早退、单遍 `m3u8` 重写）。
- 本地 `go vet ./...` 与定向回归测试全绿；GitHub Actions CI（`Go build, vet and test`、`Admin panel assets`、`Shell scripts`）全绿通过；DMIT 生产环境实机部署并通过 SenPlayer、VividPlayer、Hills 三端验收。

---

## V1.4.18

发布日期：以 GitHub Release 页面为准（V1.4.18）

> 基于 V1.4.17，修复多上游场景下首页媒体库（`/Users/{userId}/Views`）因硬编码 150ms 宽恕期导致响应略慢的上游媒体库被提前取消、偶发缺库的问题。本版本不引入缓存、不新增配置项与前端字段，也不改变既有鉴权、隐藏库规则及慢上游超时保护策略。

### 首页媒体库 Views 聚合宽恕期修复

- 移除 `collectUserViews` 中硬编码的 `150ms` `userViewsGracePeriod` 常量，改为复用现有 `timeouts.metadataGracePeriod`（默认 `3000ms`，已在 `config.yaml` 与管理面板暴露）。
- 首个包含用户可见媒体库的上游返回后，其余未完成上游拥有完整的 `metadataGracePeriod` 窗口返回；所有上游均在窗口内完成时立即返回，不产生额外等待。
- 当运行期将 `metadataGracePeriod` 设为 `0` 时，禁用提前截断并等待全部在线上游完成或达到 `timeouts.global`；当某上游异常卡死或超时时，仍由 `metadataGracePeriod` / `globalTimeout` 兜底，避免无限阻塞首页。
- 修复 `collectUserViews` 在退出后 drain 阶段可能误建未停止定时器（timer）的边界问题，并在函数入口统一 `defer` 清理定时器。

### 回归测试与实机验收

- 保留全部 V1.4.16 SenPlayer Views 契约测试语义（4 项时序测试显式使用 `metadataGracePeriod: 150` 验证快速截断、空库与隐藏库不误触发宽恕期）。
- 新增 3 项回归测试：3 上游（20ms / 250ms / 400ms）默认配置下完整保留且按源顺序返回；正常上游保留同时截断卡死上游；运行期 `metadataGracePeriod: 0` 等待慢上游返回。
- `go vet ./...`、定向 Views/SenPlayer `-race -count=2` 回归及 `cmd` 测试全部通过；DMIT 生产环境实机复测 3 绑定上游用户连续 10 次 `/Users/{id}/Views` 均 10/10 完整返回全部可见媒体库（耗时 227–543ms），原 `context canceled` 截断消失。

---

## V1.4.17

发布日期：以 GitHub Release 页面为准（V1.4.17）

> 基于 V1.4.16，修复 SenPlayer 等 Emby 客户端以不同大小写访问视频/音频播放路径时，EIO 未进入专用流媒体处理流程以及代理请求设备标识归一化不完整的问题。本版本不改变数据库结构、不引入缓存、不改变单上游单线路及已有失败处理策略。

### 视频与音频流路径大小写兼容

- 对 GET/HEAD 的 /Videos/{itemId}/{rest...} 和 /Audio/{itemId}/{rest...} 播放路径，允许客户端使用 /videos、/VIDEOS、/audio 等大小写形式；/emby 前缀继续支持。其他 HTTP 方法和非播放路径不扩大匹配范围。
- 仅规范化媒体类型命名空间；保持媒体 ID、后续路径片段、Query 和合法 URL 转义语义不变。避免大小写差异导致的错误路由，同时继续遵守来源映射与用户授权边界。

### 代理播放设备标识规范化

- 在声明的播放相关请求范围内，允许大小写变体的视频/音频路径参与 DeviceId 设备身份规范化，保持 Hills 伪装与请求身份一致。
- 保留非播放接口、媒体封面、其他任意 Query 的既有规则；不扩大设备身份替换到无关请求。
- redirect 直连模式仍由客户端自行请求重定向后的上游视频 URL。EIO 无法控制播放器随后的 User-Agent 和身份请求头：**本版不保证 SenPlayer 与所有上游在纯直连模式下均可播放**。对于拒绝客户端直连的上游，可选用 proxy 代理模式。

### 回归测试与实机验收

- 增加真实 SenPlayer 403 样本对应的路径与身份回归，以及媒体路径边界测试。覆盖 GET/HEAD、Range、HLS、MediaSourceId、PlaySessionId、字幕、设备身份与授权边界。
- 完整 Go 自动化回归：798 组顶层测试及 1600 个子测试通过；发布前再完成 go vet、定向回归及 GitHub CI 检查。
- DMIT 独立测试环境使用 SenPlayer 真实客户端完成代理模式播放、快进与字幕验证；视频响应 HTTP 206、字幕 HTTP 200。用户已完成生产环境候选版本实机验收。
- 生产侧已由管理员将全部十个上游配置为代理模式，升级保持原有配置、数据库、用户和令牌，不将此选择强制写入默认程序逻辑。
- SNTP 在多实例共享上游账号的隔离测试中曾返回 HTTP 401，已终止重复测试；不能以此推断生产侧存在同样问题。全代理模式下的高并发带宽和内存上限没有经过专项压力测试。

---

## V1.4.16

发布日期：以 GitHub Release 页面为准（V1.4.16）

> 基于 V1.4.15，针对 SenPlayer 及其他 Emby 客户端的多上游媒体库加载、`/Items/Counts` 统计接口开展兼容性修复。使用真实 SenPlayer 上游请求作为契约依据；不引入媒体缓存、不改变单上游线路策略，也不修改播放、鉴权和生产数据结构。

### 媒体库 Views 加载与失败语义

- `/Users/{userId}/Views` 改为独立的有界并发收集：首次获得用户**可见**媒体库后，再保留最多 150ms 让其他已完成上游一并返回，避免某个慢上游无期限阻塞首页媒体库。
- 如果较快上游只返回空媒体库或被隐藏的媒体库，不立即触发提前结束窗口；仍等待其他来源或达到全局超时。
- 全部授权在线上游请求均失败时，返回 HTTP 502 而不是伪装成 HTTP 200 空列表；成功但真实为空的媒体库仍返回正常空数据。部分成功保留实际可用来源、原有来源顺序、独立虚拟 ID 与隐藏库规则。
- 该优化只作用于 Views，不改通用媒体聚合器，不新增请求线路回退。短宽限期不能保证所有较慢上游的媒体库必然在一次请求中全部出现。

### Counts 统计恢复与官方字段兼容

- `/Items/Counts` 保留原有按授权在线上游汇总的真实性判断。首次后台统计采集失败、尚无完整快照时，以 5、10、20、40 分钟（40 分钟封顶）调度有界后台重试，成功后清除失败重试状态；已存在的有效快照仍可在临时故障时复用。
- 遵守上游明确返回的限流等待（`Retry-After`）；账号或数据代次更新会清理旧来源普通重试等待，但不跳过合法限流冷却。客户端 GET/HEAD 请求不会直接触发新的上游统计请求。
- 在三项核心统计 `MovieCount`、`SeriesCount`、`EpisodeCount` 之外，兼容真实 Emby `Counts` 返回的其他 11 项官方可选统计字段。仅在各参与来源均提供有效字段时求和返回；字段缺失或无效时省略该可选字段，不把未知数据伪造成零。
- 如果任一当前授权在线上游的核心统计始终不可用，仍可能返回 `503 COUNTS_UNAVAILABLE`；不会为了让客户端显示 HTTP 200 而返回不完整总数。

### 回归与验收范围

- 以 SenPlayer 实际请求顺序建立登录、系统信息、Counts、Views、继续观看、媒体列表及 NextUp 的隔离端到端契约测试；覆盖部分上游失败、隐藏库、虚拟 ID 隔离与匿名访问拒绝。
- 隔离测试版已在 DMIT 独立实例通过 SenPlayer 实机验收，正式生产服务 v1.4.15 在测试期未修改。后续正式升级仍应保留 config/、data/、SQLite WAL/SHM、Token、用户状态及现有反向代理配置。
- 相关自动化回归、Go 编译与 Vet 通过；完整全仓库测试和正式六架构构建以 GitHub CI/Release 的实际执行结果为准。上游偶发超时、图片错误不会因本版自动消失。

---

## V1.4.15

发布日期：以 GitHub Release 页面为准（V1.4.15）

> 基于 V1.4.14，优化独立上游之间的网络等待：尝试 HTTP/2，并将多源 PlaybackInfo、缺失元数据补齐及普通用户季未观看数的读取改为有界并行。**不新增缓存、不改变鉴权、媒体映射、同步持久化、超时规则或播放来源选择。**

### 上游 HTTP/2 协商

- 对直连和通过代理访问的上游 HTTP 传输启用 HTTP/2 协商；上游不支持时继续使用 HTTP/1.1。保留原有请求头、禁用自动透明解压的策略，以及视频 Range、HEAD、Content-Length 的传递语义。
- HTTP/2 只是可选协议能力，不保证所有上游均使用，也不保证单源或图片负载一定提速。

### 多上游 PlaybackInfo 请求并行化

- 对已经授权且相互独立的真实上游 PlaybackInfo 网络请求最多使用 4 个 worker 并行处理，减少多源串行等待。
- UserId、MediaSourceId 在 GET Query/POST Body 中仍按 Emby 契约使用各上游实际身份；返回结果继续按原来源顺序合并，保留明确媒体源校验、播放会话、租约和并发播放限制。单源请求不额外创建跨源并发。

### 元数据与剧集季统计优化

- 仅在多源列表缺失必要字段时，对各真实上游的首轮元数据获取使用最多 4 个 worker；条目类型、来源、父子关系和虚拟 ID 映射仍在串行阶段验证及发布。
- 普通用户查看跨源剧集季时，对各来源可见 Episodes 的辅助获取最多 4 路并行；保留既有 2.5 秒辅助时限、每源 5000 项边界及“不完整则不伪造未观看数为 0”的规则。
- SQLite、观看进度与凭据存储不新增缓存或批量异步写入，不调整生产服务的内存限制。

### 回归、实机验收与性能适用范围

- 隔离环境完成全项目 Go 测试、Go Vet 和关键路径定向 Race 回归。候选部署于 DMIT 独立服务与独立数据库；用户确认 Hills/Vivid 真实客户端验收通过。正式 CI 和六架构 Release 的实际构建结果以 GitHub Actions 为准。
- 在相同 60ms/110ms 人工上游延迟下、各 30 次样本的受控 A/B 测试中，多源 PlaybackInfo、缺失元数据补齐、季未观看数路径的 P95 分别改善约 35.3%、35.1%、33.3%。**这些数据是合成网络等待测试，不能视为真实客户端首帧速度提升幅度。**
- 真实上游五部电影封面的交错负载对照中，两版各 210 次请求全部成功、图片内容一致；候选 20 并发 P95 较低，但 50 并发 P95 约高 20%，上游时序波动明显。用户决定暂不继续性能优化并接受该已知不确定性推进发布；**本版不承诺所有图片请求、并发场景或客户端操作全面加速。**
- 升级时务必保留生产环境的 config/、data/、SQLite WAL/SHM、Tokens、user-password.key、观看状态、现有 MMWX/nginx TLS1.2 兼容服务及生产系统限额。不要用隔离测试环境的配置或数据库覆盖正式数据。

---

## V1.4.14

发布日期：以 GitHub Release 页面为准（V1.4.14）

> 基于 V1.4.13，仅解决真实 VividPlayer 客户端打开部分上游媒体库时 HTTP 502 的通用兼容问题。保持授权、映射、媒体源选择、播放转发及 SQLite 存储契约不变，不按上游、库名或数字 ID 特判。

### 上游媒体库详情身份兼容

- 某些上游以媒体库视图 GUID 返回 /Users/{user}/Views，但按该 GUID 请求 /Users/{user}/Items/{id} 时返回另一条 CollectionFolder，其 Id 是独立数字 ID。原 EIO 正确地拒绝错配，却因唯一结果被丢弃而返回 502。
- 仅对 CollectionFolder/UserView 详情错配，在同一已授权上游、同一上游用户范围内再次获取 /Users/{user}/Views；仅接纳 Id 与原始映射完全一致且类型是媒体库视图的结果，随后沿用既有虚拟 ID 投影。普通 Movie/Series/Episode、无匹配或错误类型仍拒绝错配，避免误绑其他媒体库。
- 定向测试覆盖 GUID 正常详情、匹配的视图回退、无匹配、类型错误以及普通影片拒绝回退；无生产媒体 ID 或上游名称硬编码。VividPlayer 用户已实机验收媒体库打开功能。

### 独立部署环境修复（不属于 EIO 二进制）

- DMIT 的 MMWX 自动生成 nginx 站点启用 TLS 1.2/1.3，却只配置 ECDHE-ECDSA 套件；EIO 域名使用 RSA 证书，导致 WinHTTP 在 TLS 1.2 握手失败（12175），不同上游影片均无法播放。为 EIO 站点追加 ECDHE-RSA-AES128-GCM-SHA256 / ECDHE-RSA-AES256-GCM-SHA384 后，WinHTTP、TLS1.2 与 TLS1.3 请求恢复，VividPlayer 播放已实机验收。
- 由 MMWX 管理的站点可能重新生成，因此 DMIT 专门运行 eio-tls12-compat.path/.service 与 /usr/local/sbin/eio-tls12-compat.sh：仅在 EIO 站点的已知模板丢失 ECDHE-RSA 时恢复配置，nginx -t 通过才 reload。模拟覆盖后的自动恢复已验证。其他站点/节点未修改。今后 MMWX 修复生成模板后可撤销该本地兼容措施。
- 升级时保留 config/、data/、SQLite WAL、Token 和 user-password.key；正式 CI/Release 资产与 DMIT 部署验证以实际执行结果为准。

---
## V1.4.13

发布日期：以 GitHub Release 页面为准（V1.4.13）

> 基于 V1.4.12，聚焦 Emby 客户端剧集/季列表兼容、普通用户本地观看状态与合并作品的元数据完整性。改动针对所有符合相同 API 契约的媒体，不按电视剧名称、媒体库或上游 ID 特判；保留既有用户授权、播放路由、SQLite 映射结构及每源候选限制。

### 多上游季列表与剧集接口

- Shows/Seasons 和 Shows/Episodes 改为对已授权在线上游并发获取；健康来源可在宽限期后先返回，不再因另一来源的串行超时而阻塞页面。
- 区分真实空列表与请求失败、部分不可用及无效 HTTP 200 响应：只有可验证的空结果才能报告无季；全失败或仅有空结果且另有来源失败时返回网关错误。
- 空结果不抢先启动提前返回宽限期，避免遗漏稍后返回的有效季；聚合器全局截止也约束等待过程，防止异常任务长期挂起。
- 普通用户季级未观看数只在可完整核实可见剧集时计算，附加请求限时 2.5 秒；不完整或超时则省略该字段，不让次要元数据阻塞季列表。

### 用户数据与媒体元数据

- 对普通用户暴露 EIO 本地隔离的 UserData.PlayCount 和可核实的 UnplayedItemCount，不引用上游共享账号的个人观看状态；保留本地 Played、进度和授权范围。
- 客户端 Fields=Path 请求从对应真实上游按需补全真实 Path，不制造不存在的媒体源或改写来源；季级计数内部请求不继承无关的 Path 字段，避免多余逐集请求。
- 合并确认同一作品的多个真实来源时，优先展示所选元数据，但保留另一已确认来源提供的有效 ProductionYear；不混用来源专属父子 ID、季集序号或集数。

### 验证、升级及仍需注意的边界

- Windows Go 定向回归涵盖普通用户 UserData、媒体源与路径、作品合并、季/集接口、失败/真实空列表、快慢上游和聚合全局截止；新增用例按 RED→GREEN 复核通过。
- Linux/amd64 CGO 隔离候选成功构建；DMIT 测试服务 phase5-rc-37bdfd2 经 HTTPS、认证边界和生产隔离检查，用户确认 Hills Android 实机复测通过。正式六架构构建、全量 Go 回归及发布资产必须以本次 GitHub Actions 实际结果为准；Windows 全项目测试曾超时，不能视为已通过。
- 本次没有合并尚在草稿状态的同源多 Series/Season 路由 PR #3，也不宣称修复 V1.4.12 文档中尚未充分归因的所有 Hills Lite Items/Latest、媒体库 Items 错误，或任何真实上游 5xx 故障。
- GitHub 发布与 DMIT 正式服务升级是独立操作。本次发布不会自动替换生产二进制；正式升级前应一致性备份 config/、data/、SQLite WAL、Token 与 user-password.key。

---

## V1.4.12

发布日期：以 GitHub Release 页面为准（V1.4.12）

> 本版基于 V1.4.11，集中改善管理后台操作、媒体列表与继续观看的故障呈现、扩展 API 路由兼容及错误信息安全。保留每源 5000 条候选上限、现有 SQLite 映射结构和播放进度必须经上游确认的约束。**用户已接受下方两项未解决的客户端兼容问题，并批准带已知问题发布。**

### 管理后台与资源处理

- 优化上游删除和用户变更时的批量处理，减少不必要的独立 ID 映射加载和逐项 SQL 操作。
- 管理后台避免重复提交，保持异步操作和列表刷新时的状态；修改普通用户时提供明确的密码「保持不变 / 设置 / 清空」意图，不因编辑其他属性而意外修改密码。
- 同步管理后台嵌入式 Tailwind 样式，保证提示颜色及面板资源与源码一致。

### 媒体列表、继续观看与上游错误

- 修正 `Items`、`Items/Latest`、`Items/Resume` 和 `Shows/NextUp` 的部分根目录 ID/参数别名处理；所有可用上游请求失败时，不再简单返回 HTTP 200 空列表。
- 普通用户 Resume 和 NextUp 在存在本地有效观看候选、但必需的在线上游元数据请求全部失败时，明确返回失败；真实空结果、离线回退和部分成功仍保留原有语义，并兼容剧集跨季查询失败。
- 继续保留 `Sessions/Playing/Progress` 上游确认成功后才提交本地进度的规则，不通过伪造成功隐藏真实上游请求失败。

### 扩展 API、图片与信息保护

- 兼容 `Years`、`Tags`、`OfficialRatings` 等扩展请求中大小写不同的媒体 ID 参数；无路由标识的多源歧义请求仍保守返回 HTTP 400。
- 上游图片请求失败时不再设置一日公开缓存；成功图片仍使用既有缓存策略。
- `Similar`、`ThemeMedia` 及单源 `Items` / `Items/Latest` 上游请求失败后返回不暴露源站原始错误正文的固定提示，并保留真实网关错误状态。

### 验证与已知问题

- Windows 本地跨阶段 Go 定向回归、管理后台 Vue/Node 合同与 CSS 再生检查通过；Linux/amd64 CGO 静态候选经 ELF/链接和专项 Go 测试校验，并已在 DMIT 部署，服务、Caddy、管理面板和 SQLite 完整性检查通过。具体测试边界见 [V1.4.12 发布验证范围](docs/release-v1.4.12-validation.md)；正式 GitHub Actions 全量测试、六架构构建与 Release 资产以工作流实际结果为准。
- **已知问题 1（未修复）**：Hills Lite 首页部分最新媒体请求仍可能出现 `Upstream latest items request failed`，页面可同时加载其他媒体。
- **已知问题 2（未修复）**：Hills Lite 打开部分特定上游媒体库时，可能出现 `Upstream items request failed`，客户端显示加载失败或 0 项目；不代表该媒体库实际为空。
- 两项问题目前未完成 EIO/上游责任归因，不保证由本次改动引起，也不应把所有源站 HTTP 500/502 视为 EIO 自身缺陷。用户确认其他实机功能通过，并明确决定不修复上述两项而正式发布。第三方弹幕扩展接口仍不承诺兼容。

升级请保留 `config/`、`data/`、SQLite WAL、Token 及 `user-password.key`；维护窗口应先做一致性备份。生产环境已有的回滚备份不得由安装/更新流程自动删除。

---

## V1.4.11

发布日期：以 GitHub Release 页面为准（V1.4.11）

> 本版以 V1.4.10 为基线，完善普通用户观看完成判定、重复观看续播、过期播放租约结算和媒体列表的本地 UserData 分页处理。不改动既有媒体映射策略和每源 5000 条候选限制。

### 已观看判定与重复观看

- **只在有效停止结算时自动标记已观看**：电影/剧集的播放进度报告即使达到 90% 也不立即标记；有效 Stopped 事件达到有效时长 90% 才标记，避免进度超过阈值后回拖至 80% 却错误标记。
- **保留历史已观看和新的续播位置**：已经看过的影片再次播放到 30% 或 80% 时，保持 `Played=true`，同时保存当前续播位置；再次观看并有效停止在 90% 以上时清空本轮续播位置，不清除历史已观看标记。
- **过期租约结算**：播放租约约 3 分钟未刷新而过期时，仅使用该租约已被上游确认的有效进度证据进行完成结算（达到 90% 才标记）；防止旧会话、已停止事件或不同设备的新会话被覆盖。

### 用户数据与资源安全

- 普通用户媒体列表的本地观看状态覆盖改在最终过滤、合并及客户端分页之后执行，保持页面顺序、`TotalRecordCount`、已观看、收藏与续播状态一致。
- 继续保留每源 5000 条候选上限，**没有实施 SQLite 大规模映射性能重构**，也不改变虚拟 ID 或多版本身份关联机制。

### 测试、兼容及验收范围

- Go 静态检查和 Linux 二进制构建通过；第一轮普通全量回归为 724 项通过、1 项旧观看状态断言失败。该断言因与本版「已观看可再次续播」规则冲突而更新，专项复测通过。
- 7 项播放/过期租约/UserData 分页的 Race 专项验证通过，未报告数据竞争；修正后的第二轮全量回归因 layerone Runner 掉线而未能确认最终结果，**不宣称第二轮完整回归通过**。用户于 2026-10-17 明确批准豁免并通过 Phase 5 验收。
- 同一业务提交已于 2026-10-17 部署至 DMIT，服务启动、数据库完整性和 Caddy HTTPS 接口检查通过，用户已确认真实客户端实机验收通过。后续 GitHub Actions 的正式发布测试及跨平台产物应以实际 CI 结果为准。
- 保留现有配置、SQLite 数据、Token 和独立的 `user-password.key`；运维设置的 MemoryHigh 480 MiB 与本次程序源码版本无关。先前观察到部分上游登录 502，不归因为本版修改。

---


## V1.4.10

发布日期：以 GitHub Release 页面为准（V1.4.10）

> V1.4.10 基于 V1.4.9 的稳定业务代码，整合 SNTP 单上游搜索、多版本按需补全，以及 Emby 官方 API 出站字段一致性修复。正式发布时间及下载资产以 GitHub Releases 为准。

### SNTP 搜索、多版本和媒体身份

- 当 SNTP `SearchHints` 返回 404/405 或空结果时，在保留原用户授权与媒体库范围的前提下兼容回退至 `Items?SearchTerm`；401/403 不绕过认证。
- 兼容 `SearchHints` 的 `Id` / `ItemId` 别名，维护虚拟作品身份，避免搜索结果与详情/播放间错配。
- 对同一上游的电影和剧集多版本在详情或播放请求时按需补全，保留不同 ItemID / MediaSourceID 的选择，不把一次部分响应视作完整版本列表。

### Emby 请求兼容与上游身份

- 视频/音频和相关路径的 HEAD 请求保持 HEAD，不擅自改为 GET；GET PlaybackInfo 不携带不规范的 JSON 正文，使用真实上游 UserId。
- POST PlaybackInfo、`/Users/{id}/Items`、`/Items`、`Fields` 查询和 Sessions/Capabilities(/Full) 按各自 API 契约处理 Query、Body、字段类型及实际来源会话 ID。
- Playing/Progress/Stopped 的上游 SessionId 按真实来源映射；嵌套 JSON 64 位整数保持精度；自定义上游身份缺失时使用稳定的脱敏兜底，不把真实客户端 User-Agent 意外转发至上游。
- 区分匿名探测的线路可达性与实际媒体成功播放：匿名 404 不宣称线路 Alive；真实媒体请求确认成功后才恢复播放健康。Redirect 模式所有线路均 Dead 时继续保守返回 502，不自动绕过这一限制。

### 验证证据与已知限制

- Phase 8 候选已在 DMIT 部署，用户于 2026-10-15 确认真实 Emby 客户端验收通过。此结论不代表每条 API 已在真实上游独立抓包验证。
- Phase 9B 整合的 backend 源码与已验收候选逐字节一致，保留 GitHub main 已更新的双语文档；Windows/amd64 的 Phase 8/SNTP 定向 36 个顶层测试、cmd 测试、Go vet、Go build 已通过。
- **根据用户明确指令跳过完整后端回归**：Windows 的完整 backend 尝试在约 300 秒超时，记录 488 通过、2 失败、5 跳过；两项失败均涉及模拟 Token 持久化失败时预期 500 却收到 200，尚未完成 Linux 复核。不得据此宣称完整回归通过。GitHub Actions PR CI #33 已在 Linux 完成普通完整测试、vet、build、面板与脚本检查并全部通过；六架构发布产物及 SHA256 仍须在正式 Release 工作流中验收。
- 旧/新候选均曾观察到上游登录失败日志，来源尚未完全确定；Redirect 全线路 Dead 返回 502 为已记录的兼容取舍。升级应保留配置、数据库、Token 及独立的 user-password.key，并在切换前进行一致性备份。

---

## V1.4.9

发布日期：2026-10-06（V1.4.9 正式版）

> V1.4.9 完善**上游客户端身份、观看状态与媒体库统计**，重新整理影片和单集合并：时长不再阻止同一作品归组，同上游及跨上游的全部版本保留，历史链接与共享观看状态继续兼容。

### 上游客户端身份与播放状态

- 统一上游实际请求中的 UA、Emby 身份 Header、Query 与客户端身份正文，沿用当前选定身份和认证入口。
- 新增 Hills、CapyPlayer 客户端身份预设，并同步管理面板与配置校验。
- 普通用户的可靠播放上报结合当前版本有效时长达到90%后自动标记已播放；保护会话归属、乱序和手动状态，不用不可靠时长推断已观看。
- 普通用户改绑上游后隐藏失去授权来源的观看记录，保留历史记录；重新获得同一服务器身份授权后可恢复可见。账户身份改变、删除和迟到事件沿用隔离及生命周期处理。

### 影片、剧集与完整版本合并

- 电影与整部剧比较同命名空间 TMDB、IMDb、TVDB ID；共有 ID 冲突拒绝新关系。没有可直接比较的 ID 时，以完整名称和年份精确兜底，英文 ASCII 字母统一小写。
- 单集按已确认父剧与上游明确季号、集号合并，例如同剧的S1E1；不同编号保持独立，共有单集 ID 冲突仍拒绝新关系。
- 取消时长门槛：不同、未知或无效时长不单独拆分同一作品；每个版本仍保留自身媒体信息。
- 同一条目的多版本、同上游不同ItemID及跨上游版本完整保留。A的8个版本与B的2个版本可归为一个条目的10个可选来源；身份冲突时分别保留。
- 按服务器、ItemID与MediaSourceID定位，不按画质或名称删除版本；部分响应不删除历史成员。
- 请求发现同一作品后可吸收旧拆分组，旧Virtual ID保留为别名。同一普通用户的已播放、收藏和原始续播位置共享，具体版本选择仍路由至所选真实源。
- 列表、详情、PlaybackInfo与播放路由统一使用合并关系，修复上游已聚合的剧集版本被再次拆成多个单集的问题。

### 媒体库资源数统计与Hills兼容

- 提供认证GET/HEAD Counts接口，只返回MovieCount、SeriesCount、EpisodeCount，按当前授权在线上游逐源累计官方数据。
- 后台初始化、每小时刷新及绑定变更刷新；客户端只读缓存，不触发采集、登录或全库扫描。
- 完整缓存不足返回503；保持用户授权、重复参数、过滤和选源校验。
- 接受Hills的X-Emby-Language元数据，修复COUNTS_FILTER_UNSUPPORTED导致统计失败的问题。
- 三字段接口不新增“包含版本/去重”的第二套数值，统计口径仍与合并列表不同。

### 升级与验证范围

- 从V1.4.8升级保留配置、数据库、Token和user-password.key，无需清空数据；升级前保留一致备份。
- 同一业务源码已部署，Hills统计及合并修订经用户于2026-10-06确认验收完成。
- 既有同源码普通回归、有限race、HTTP路由与存储测试保留；本版发布环境验证结果见[发布验证说明](https://github.com/Zkunlun/Emby-In-One/blob/V1.4.9/docs/release-v1.4.9-validation.md)。不宣称全量race或全部故障恢复边界通过。
- 合并继续按需发现，部分请求每源5000候选及ParentId原始分页保持现状；不新增三来源间接冲突审计。
- CapyPlayer统计503专项暂缓；新增CapyPlayer身份预设不代表其统计专项已经修复。

---

## V1.4.8

发布日期：2026-10-02（V1.4.8 正式版）

> V1.4.8 完善 **普通用户授权容量、单设备播放控制、播放事件一致性与管理面板交互**。上游“同播数量限制”现在控制可授权普通用户数，播放设备占用独立管理；Playing/Progress 只有在上游确认后才提交本地状态，停止事件则保留客户端终态并保护后续新会话。

### 同播数量限制与显式授权

- **授权容量**：每台上游的 `maxConcurrent` 表示可授权的普通用户数量；`0` 不限，管理员不占名额。已授权但禁用、未播放的普通用户仍占名额，撤销授权或删除用户才释放名额。
- **事务校验与并发保护**：创建用户、修改授权、调整容量、删除或重排上游使用统一校验；超额授权返回 `409 UPSTREAM_CAPACITY_FULL`，下调上限低于已授权数返回 `409 UPSTREAM_CAPACITY_BELOW_ASSIGNED`。
- **只读容量观察**：管理 API 返回 `assignedUsers`，面板显示已授权人数与上限，不再用当前播放人数代替授权人数。
- **空授权即无权限**：普通用户必须显式获得上游授权。创建时省略、`null` 或 `[]` 都不授予访问权；更新时省略或 `null` 保持原授权，`[]` 撤销全部授权。新增上游不会自动授权给既有普通用户。
- **撤权收敛**：删除上游或修改普通用户授权时清理相关授权、媒体库范围和旧登录状态，避免继续使用已撤销的访问权限。

### 单设备播放与会话隔离

- **独立播放 lease**：按用户与上游隔离，每名普通用户在同一上游只允许一个活跃 DeviceID；同一用户可以在不同上游播放，管理员豁免。
- **设备身份校验**：按 `X-Emby-Device-Id`、两类 Emby Authorization 头、已验证 Token 中的 DeviceID 顺序解析；另一活跃设备返回 `429 PLAYBACK_DEVICE_LIMIT`，缺有效 DeviceID 返回 `400 PLAYBACK_DEVICE_ID_REQUIRED`。
- **播放失败回滚**：PlaybackInfo、视频/音频流及备用实例路径统一处理预留、提交和失败回滚，失败请求不会长期占住新增 lease。
- **旧会话保护**：同设备切换条目或会话可以续用 lease；Stopped 只释放匹配设备及精确 PlaySessionID 的占用，旧停止、重复停止和交错请求不会释放后续新会话。心跳超过 3 分钟可清理或接管失效占用。

### 播放事件与本地观看状态

- **上游确认后提交**：Playing/Progress 在上游任意 2xx 确认后才更新普通用户本地进度与对应 lease 心跳，成功返回空 204。上游离线、HTTP 拒绝、传输失败或超时不提交该次本地状态。
- **稳定错误响应**：对应返回 `503 UPSTREAM_SESSION_UNAVAILABLE`、`502 UPSTREAM_SESSION_REJECTED`、`502 UPSTREAM_SESSION_FAILED` 或 `504 UPSTREAM_SESSION_TIMEOUT`，不向客户端暴露上游响应正文或凭据。
- **保留停止终态**：Stopped 在上游失败或离线时仍保存客户端最终进度；请求准备错误保留原响应，同时完成本地终态处理。缺 DeviceID 时保存进度但不释放 lease。已知有效总时长达到 90% 时可标记已看。
- **用户与上游隔离**：加强 Playing/Progress/Stopped、媒体身份、Resume/NextUp 与并发交错请求的隔离回归；管理员继续使用上游观看状态，普通用户继续使用独立本地状态。
- **生命周期日志脱敏**：会话相关错误及日志不记录原始上游 URL、响应正文、Token 或传输错误中的敏感内容。

### 管理面板与文档

- 使用“**同播数量限制**”标签；容量冲突时保留编辑内容、提示原因并刷新已授权人数。
- 修复空服务器选择不能撤销全部授权的问题；无授权显示“无权限”。
- 媒体库选择仅覆盖仍被授权的服务器，保留离线上游已存设置，防止旧异步响应恢复已撤销范围；加载未完成时禁用保存。
- 中英文 README、配置示例与更新计划同步新语义，重建并提交面板样式。
- CI 默认执行普通全量测试，完整 race 保留为手动可选项；新增 44 项面板契约检查。
- 修正旧会话状态测试对异步认证恢复时序的依赖，分别验证认证信息缺失的原始准备错误与明确离线的可用性错误；不改变生产处理逻辑。

### 升级与验证

- **从 V1.4.7 升级无需清空数据**：保留现有配置、数据库、Token 文件和 `data/user-password.key`。V1.4.7 空密码、加密凭据存储和密码编辑功能继续保留。
- **行为变更**：请检查现有授权数是否超过配置容量，并重新确认普通用户的显式授权。停止播放或禁用用户不会释放授权名额；`maxConcurrent=0` 仍不影响独立的单设备播放控制。
- 从 V1.4.6 及更早版本升级仍需遵循 V1.4.7 的普通用户凭据 schema 限制，本版不新增旧 schema 自动迁移。
- 发布前普通全量 Go 回归、vet、build、Linux 权限补验、44 项前端契约、样式重建及三项 shell 语法检查通过；跨平台覆盖 540 个唯一顶层 Go 测试名称。
- 同一业务源码已部署到 zouter-HK，保留既有配置和数据，用户于 2026-10-02 确认实机验收完成。
- 完整 race 曾在 Windows 超时，Linux 全量 race 按用户指令取消；**本次没有完整 race 通过结论**。独立的 Phase 9D 真实浏览器专项未执行，不列为通过；本次发布由用户实机验收后授权。

---

## V1.4.7

发布日期：2026-09-29（V1.4.7 正式版）

> V1.4.7 聚焦 **空密码认证兼容、普通用户密码编辑一致性与凭据安全存储**。本版允许上游 Emby 账号和 EIO 普通用户使用真正的空密码，同时为普通用户新增可恢复的加密密码存储，使管理面板能够安全地回填当前密码并支持“保留 / 清空 / 修改”三种编辑语义。

### 空密码认证支持

- **上游 Emby 支持空密码**：用户名 + 密码认证现在只要求用户名非空，密码可以是空字符串；空密码仍走正常 AuthenticateByName 流程，不是匿名访问或认证绕过。
- **EIO 普通用户支持空密码**：创建普通用户时允许密码为空；非空密码仍要求 8–128 字符。管理员密码策略保持不变，仍禁止空密码。
- **错误密码仍严格拒绝**：空密码账号只有在提交空密码时才能通过认证，错误密码和未知用户名继续失败，并保留统一的密码校验耗时处理。
- **Emby 用户对象状态同步**：普通用户的 `HasPassword` / `HasConfiguredPassword` 现在根据实际密码是否为空动态返回；空密码用户返回 false，非空密码用户返回 true。

### 普通用户密码安全存储

- **双轨凭据存储**：`users` 表由旧的单一 `password` 字段改为 `password_hash` + `password_secret`。认证继续使用 scrypt hash；管理编辑所需的当前密码使用独立的可恢复密文保存。
- **AES-256-GCM 加密**：`password_secret` 使用 AES-256-GCM；每次写入生成随机 nonce，并以用户 ID 作为 AAD，数据库中的密文使用带版本前缀的 `v1:` 格式保存。
- **本地独立主密钥**：首次初始化会在 data 目录创建 32 字节 `user-password.key`，Unix/Linux 权限固定为 `0600`。主密钥不会写入数据库，也不会通过管理 API 返回。
- **Fail Closed**：如果数据库已经存在加密用户密码，但主密钥缺失、长度异常或密文损坏，UserStore 会拒绝继续加载，而不是退化为明文、空密码或绕过校验。

### 管理面板凭据编辑语义

- **编辑时回填真实当前值**：已认证管理员打开上游或普通用户编辑窗口时，密码字段会回填当前实际值；上游 API Key 同样按当前认证方式回填。
- **清空即设置为空密码**：普通用户和上游密码字段显式清空并保存时，会把密码真正设置为空，而不再解释为“忽略修改”。
- **认证方式严格互斥**：上游 `password` 与 `apiKey` 继续保持二选一；切换认证方式时会清理另一侧凭据，避免残留旧认证信息。
- **敏感编辑接口禁止缓存**：返回可编辑凭据的管理员 GET 接口增加 `Cache-Control: no-store`，且不会暴露 `password_hash`、`password_secret` 或主密钥。
- **密码写入撤销旧 Token**：普通用户发生显式密码写入后，会撤销该用户现有登录 Token，包括相同密码重复保存以及空密码再次保存，避免旧会话跨越凭据变更继续存活。

### 升级注意事项

- **本版不提供旧 `users` schema 自动迁移**。V1.4.6 及更早版本的普通用户表只保存不可逆密码 hash，无法无损生成本版要求的 `password_secret`。
- 如果现有 `data/mappings.db` 中已经创建过 EIO 普通用户，**不要直接覆盖二进制后启动**；请先备份数据，并采用干净数据目录升级后重新创建普通用户。全新安装不受影响。
- 上游服务器配置中的空密码不需要特殊占位符，管理面板直接留空即可。

### 验证与部署

- 发布前已完成 `go build ./...`、完整 `internal/backend` 普通回归、空密码 / 加密存储 / 管理编辑 / Token 撤销等定向测试，以及关键路径 race 验证；全量仓库 race 按本轮验收决策未作为发布门禁重复执行。
- V1.4.7 候选代码已在 zouter-HK 以全新数据目录实际部署，确认新 `users` schema、`user-password.key`、8096 监听与管理入口初始化正常，并完成空密码功能实机验收，暂未发现问题。

---

## V1.4.6

发布日期：2026-09-27（V1.4.6 正式版）

> V1.4.6 聚焦 **多推流线路的真实容灾能力**。V1.4.4 已支持按顺序配置 `streamingUrls` 主线路与备用线路，本版补齐线路级健康探测、Proxy 自动故障切换、Redirect 受控恢复、Reload 状态继承与并发观察时序保护，并明确 Redirect 与 HTTP 网络代理不能同时使用。

### 多推流线路健康检查与故障切换

- **线路级后台探测**：对配置的多条推流线路并发执行轻量探测；transport error 与 502/503/504 视为不可用，404/500 等能够证明目标服务器可达的 HTTP 响应仍视为线路存活。Probe 不携带播放凭据，并复用现有 transport / redirect 策略。
- **Proxy 自动切换**：代理播放按配置顺序优先使用 unknown / alive 线路；遇到 transport error 或 502/503/504 时将当前线路标记为 dead 并尝试下一条线路。404、500 等业务响应直接返回客户端，不会被误判为需要切线路。
- **不做中途流拼接**：故障切换只发生在拿到可用响应之前；一旦响应已经交给客户端，不会在 body 传输中途切到另一条线路，避免不同媒体流被拼接。
- **Redirect 跳过 dead 线路**：直连模式不会再对已知 dead 的线路返回 302；存在 alive / unknown 线路时继续按配置顺序选择。
- **All-dead 受控恢复**：当全部线路都处于 dead 状态时，冷却期内直接返回 502；冷却到期的线路会在当前请求内并发做一次有界恢复探测，任一线路恢复后才重新允许 302。请求级恢复探测最长 5 秒，避免直连请求被健康检查长期阻塞。

### 状态一致性与并发语义

- **Reload 保留健康状态**：保存配置或触发 `UpstreamPool.Reload()` 时，只继承新旧 `streamingUrls` URL 交集中的健康状态与最近失败时间；新增 URL 从 unknown 开始，删除 URL 不会残留。
- **避免旧 Probe 覆盖新结果**：每条 stream base 独立维护 observation generation。网络观察在请求真正发出前领取版本，结果回写时只允许当前最新 generation 更新该线路状态，因此较早开始、较晚结束的 Probe/请求不能覆盖后来开始的真实播放结果。
- **线路之间互不干扰**：generation 比较只发生在同一个 stream base 内，一条线路上的新观察不会让另一条线路正在执行的合法观察失效。

### Redirect 与 HTTP 网络代理配置收敛

- **Redirect 禁止 HTTP 网络代理**：Redirect 模式的媒体 URL 是返回给客户端直接访问的 302 地址，服务端 HTTP 代理无法参与这条连接。本版在后端配置校验中拒绝 `redirect + proxyId` 组合。
- **管理面板同步约束**：切换到 Redirect 时会自动清空 HTTP 网络代理选择，并禁用对应选择器；切回 Proxy 后恢复可选，避免保存出逻辑互相矛盾的配置。
- **Proxy 模式不受影响**：HTTP 网络代理仍可正常用于 Proxy 播放及其他上游请求。

### 兼容性与验证

- 旧单值 `streamingUrl` 配置继续有效，无需迁移；已有多值 `streamingUrls` 的顺序语义保持不变。
- Redirect 模式 302 URL 携带上游 AccessToken 的既有安全取舍未在本版改变；相关长期改进仍保留在 后续技术债中。
- 发布前已完成定向测试以及完整 `internal/backend` 回归，`go vet ./internal/backend`、`go build ./internal/backend`、`git diff --check` 均通过；仓库级 `go vet ./...` 与 `go test -timeout 15m ./...` 继续由正式 Tag 触发的 GitHub Release workflow 作为最终发布门禁。
- 当前工作区版本已在 Skyline 测试实例启动验证，并升级到 zouter-HK 现网实例；升级后 5/5 上游登录成功、8096 正常监听、管理入口 HTTP 200。

---

## V1.4.5

发布日期：2026-09-26（V1.4.5 正式版）

> V1.4.5 是一次针对 **V1.4.4 既有多用户隔离能力的补全与收敛**。V1.4.4 已经拥有本地 WatchStore、普通用户独立进度 / Played / Favorite / Resume / NextUp；本版重点修复剩余的共享上游状态泄漏、读取路径不一致、完整 UserData 写入、`IsUnplayed` 筛选以及多实例删除等边界，使“普通用户本地权威、管理员上游权威、写入继续双写”的模型在更多 Emby API 路径上保持一致。

### 多用户状态隔离补全

- **角色语义固定**：管理员继续直接使用上游 Emby 的 PlaybackPosition / Played / Favorite / Resume / NextUp / History / UserData；普通用户的 EIO 可见个人状态以本地 WatchStore 为权威，不再因为其他用户改变共享上游账号而发生变化。
- **普通用户仍然双写**：真实播放、进度、停止、Played、Favorite 与 UserData 变更继续先发送到对应上游，同时维护当前普通用户的本地状态；双写不等于双读，普通用户读回时仍由本地状态覆盖。
- **统一 UserData Normalizer**：在 ID 改写后递归覆盖普通用户的 `PlaybackPositionTicks`、`Played`、`IsFavorite`、`PlayedPercentage` 与 `LastPlayedDate`；Admin 跳过该覆盖。上游共享账号的 `Rating`、`PlayCount`、`UnplayedItemCount` 等未本地实现的个人字段不会继续泄漏到普通用户。
- **覆盖更多响应路径**：Items、Views、Latest、详情、ThemeMedia、Resume 以及 generic JSON fallback 等路径统一进入本地 UserData 归一化；上游未返回 `UserData` 时，只要是明确的媒体对象且本地已有状态，也可补出本地 UserData。
- **批量查询避免 N+1**：新增 WatchStore 批量读取接口，递归响应覆盖按 Virtual ID 批量取状态，而不是逐项目查询 SQLite。

### 播放时间、状态写入与元数据

- `last_played` 重新明确为**真实播放 / 历史时间**，新增 `updated_at` 用于普通状态更新时间；Favorite / Unfavorite 不再制造假的 LastPlayedDate。
- Played / UserData 支持客户端 `DatePlayed`，兼容 Emby 紧凑时间与 RFC3339；标记 Unplayed 会清零 Resume position，但保留历史 `last_played`。
- 修复同一 UserData 请求同时携带 `Played=false` 与非零 `PlaybackPositionTicks` 时进度被错误清零的问题；现在先处理 Unplayed，再落进度。
- 显式 Played / Favorite / UserData 操作在本地记录缺少媒体信息时会根据 Virtual ID 回源补齐 server / original item / episode / series metadata，再持久化状态，避免生成无法用于 Resume / NextUp 的空壳记录。

### 本地筛选与多实例一致性

- **`IsUnplayed` 正式本地化**：普通用户查询 `Filters=IsUnplayed` 时，代理会移除上游共享状态筛选并获取候选集；没有本地 WatchStore 记录的项目天然视为未观看，只有本地记录 `Played=true` 才从结果中排除。
- `IsFavorite`、`IsPlayed`、`IsResumable` 继续使用本地状态；`Likes`、`Dislikes`、`IsFavoriteOrLiked` 仍为上游共享语义，并继续通过 notice / WARN 提示。
- 删除一个上游实例时，如果同一 Virtual ID 仍有 OtherInstance，则提升剩余实例并保留 Virtual ID 与普通用户 WatchStore；只有最后一个实例消失时才删除对应观看状态。

### 实例迁移与验收

- 本次 WatchStore 状态模型按**不迁移旧本地用户状态**处理；正式部署时保留 Virtual ID / 多实例映射和上游 Emby 状态，清空旧 EIO 普通用户、授权、旧登录 Token 与旧 watch state，再由新版本创建新的状态表。
- zouter-HK 正式实例完成真实客户端验收：Admin 与 User A / User B 状态独立；User A / User B 的播放进度、收藏、已观看标记互相独立；普通用户最新播放仍成功双写到上游，上游账号保存最新播放状态，Admin 与上游状态保持同步。
- V1.4.4 已修复并验收的 Vivid 剧集列表问题保持 CLOSED；此前“流光画廊无法播放”的观察最终确认属于 CapyPlayer 客户端内部问题，不再作为 EIO 缺陷跟踪。

### 验证说明

- Phase 3 功能实现后，`go test ./internal/backend -count=1` 与 `go test ./... -count=1` 均通过。
- 完整 backend `-race` 在 Windows 环境运行约 601 秒后以失败状态结束，但可见日志没有出现 `WARNING: DATA RACE`；按维护者决定，本版不把该次 race 运行作为发布阻塞项，也未继续做最终人工 diff review。

---

## V1.4.4

发布日期：2026-09-26（V1.4.4 正式版）

> V1.4.4 为 V1.4.3 的累积更新，汇总一次全项目审查的修复产出（15 项）与后续跟进项：**上游服务解耦数组下标全面采用持久化唯一 `server_id`**、内容访问控制与 SSRF 加固、普通用户本地观看状态筛选落地、无 `ParentId` 聚合列表的分页缺陷修复、虚拟用户 ID 透传缺陷修复、仓库行尾统一，以及管理面板前端依赖自托管与 CSP 收紧；rc1 预发布期间继续并入：**多推流线路（主线路 + 备用线路）**、**每用户首页库隐藏**，以及安装脚本与 SSH 菜单在非 root 服务下的两处致命问题修复。**管理面板的资源加载方式、安全策略与普通用户的响应身份有变化，升级前请先读「升级须知」。**

### ⚠️ 升级须知

- **管理面板不再从任何第三方地址加载资源**。Vue、lucide、Tailwind CSS 与字体全部改为自托管并内嵌进二进制，CSP 同时收紧，**不再允许内联脚本与内联样式**。
- **只换二进制、不刷新面板文件可能白屏**。新 CSP 会拦掉磁盘上旧版 `public/admin.html` 里的内联 `<style>` 与 CDN 引用。正常升级（`emby-in-one-cli.sh` 更新或重跑安装脚本）会自动刷新面板文件；**万一刷新失败，现在会明确告警**，不再静默跳过。遇到白屏时删掉 `public/admin.html` 即可，面板会改用二进制内嵌版本（内嵌版本永远与新 CSP 匹配）。
- **`public/vendor/` 不需要存在于磁盘**。安装脚本不会创建它，面板会自动回退到二进制内嵌的 vendor 资源。
- **普通用户响应中的用户 ID 取值变化**：`Views`、`PlaybackInfo`、媒体列表、`UserData`、收藏等「当前用户」响应，此前统一填全局管理员占位 ID，现在填该普通用户自己的本地 ID。这是**一致性修复**，不是新增故障；**不需要清客户端缓存**（旧 ID 与本地 ID 都被当作当前用户别名接受，见「虚拟用户 ID 透传缺陷修复」）。
- **四个筛选项对普通用户仍是上游语义**，见「已知限制」。
- **代理模式 HLS 清单重写行为修复**：此前 Go 版把 HLS 清单里的分片 URL 重写为**上游主机的绝对地址**（携带虚拟 ID 与代理 token，客户端实际无法使用，HLS 转码播放会失败）。现恢复为**代理相对路径**——分片请求回到本代理，与 Node 版 V1.2 的既定行为一致。已配置反向代理 / 公网域名的部署无需任何改动。
- **推流线路旧配置无需迁移**：旧配置里的单条 `streamingUrl` 键继续有效，保存时自动并入新的有序列表。

### 正式版收尾修复（2026-09-26）

- **剧集列表兼容性**：`/Shows/{seriesId}/Episodes` 同时接受 `SeasonId` / `seasonId` / `seasonid`，并统一转换为上游标准参数，修复部分客户端进入剧集详情后不显示分集的问题。
- **本地代理 Token 查询参数清理**：所有普通 API 出站请求会大小写不敏感地剥离 `api_key` / `apikey` / `x-emby-token` 等本地凭据，避免 EIO Token 被误送到上游并触发 401/403/502。
- **已播放 / 未播放状态兼容**：补齐 `/Users/{userId}/PlayedItems/{itemId}` 的 POST / DELETE 以及 `/Delete` 兼容路由，按“上游成功后再写本地 WatchStore”的顺序更新观看状态，修复客户端标记已播放或未播放失败的问题。
- **外挂字幕 URL 虚拟化修复**：字幕 `DeliveryUrl` 改为按完整 URL path segment 精确替换 item / MediaSource ID，避免嵌套 ID 被字符串全局替换污染；同时将 `MediaSource.ItemId` 统一为 EIO 虚拟 ID。
- **外挂字幕必须回流 EIO**：当上游返回带 CDN / 上游域名的绝对 `DeliveryUrl` 时，EIO 会移除其 scheme / host / userinfo，只保留已虚拟化的相对路径与 EIO Token，防止严格遵循 `DeliveryUrl` 的客户端绕过 EIO 后鉴权失败。Hills 与 Vivid 已在真实实例完成字幕加载与切换双客户端验收。
- **管理员密码重置的运行中服务检测加固**：`--reset-password` 不再依赖 `/System/Info/Public` 的 HTTP 响应来判断服务是否仍在运行，而是直接探测配置端口的 TCP 监听状态；只要该端口可建立连接就拒绝重置，避免 HTTP / 协议层错误被误判为“服务已停止”。`--force` 的显式绕过行为保持不变。

### 安全增强

- **内容访问控制**：新增 `requireServerAccess` 权限检查；聚合结果中会过滤掉当前用户无权访问的 `OtherInstances`，按 ID 取单项的接口也改走同一套检查，堵住通过跨服实例 ID 绕过内容权限的路径
- **SSRF 防护**（新增 `ssrf.go`），区分两套策略，避免“一刀切”误伤自建环境：
  - 管理面板的「代理连通性测试」使用严格策略，拦截 loopback / 私有网段 / link-local 目标，并带 DNS 重绑定防护
  - 访问上游 Emby 使用宽松策略，**只拦 link-local 与未指定地址**，保证局域网或本机回环地址上的 Emby 仍可正常使用
- **登录速率限制**：从 `handlers_user.go` 抽出独立的 `login_limiter.go`；同一 IP 连续失败 **5 次锁定 15 分钟**（最多跟踪 10000 个 IP）。记录表写满时**驱逐最旧记录而不是拒绝新请求**，避免被刷满后限制失效
- **敏感文件权限**：新增 `privatefile.go`，配置与 token 文件在 Unix/Linux 上按 `0600` 写入；SQLite 建库后同步收紧 `-wal` / `-shm` 权限
- **管理 API 审计日志**：非 GET 请求与全部 4xx/5xx 均记录操作者身份（无效 token 记为 `unknown token`，非管理员标注角色），**绝不记录请求体与查询参数**——其中含密码与 API Key
- **管理面板 CSP 收紧**：详见「前端依赖自托管与 CSP 收紧」

### 架构升级：上游解耦数组下标，全面采用持久化唯一 server_id（全库零移位重排与外键级联）

此前 `mappings.db` 和 `user_servers`、`user_watch_progress` 使用服务器在列表中的**数组位置下标（`server_index`）**寻址。这种设计带来严重的架构耦合与脆弱性：每当删除或移动上游服务器时，系统都需要对多张表进行复杂的全库位移与回滚“手术”，一旦进程在配置变更与数据操作之间崩溃，将导致映射与授权静默错位。本次彻底淘汰了数组下标，全面重构为**持久化、唯一的字符串标识符 `server_id`**：

- **持久化 ID 自动分配与配置保存**：`UpstreamConfig` 新增 `ID string`（序列化为 YAML 中的 `id:` 字段）。系统启动加载配置时，若发现存量上游缺失 ID，自动为其分配 8 字节 Hex 随机字符串并原子持久化回写 `config.yaml`。上游重命名、换 URL、调序均不改变 ID，彻底免疫历史孤儿化痛点。
- **SQLite 数据库单事务平滑原子迁移**：系统启动检测到旧 schema 时，在单一事务内对 `id_mappings`、`id_additional_instances`、`user_servers`、`user_watch_progress` 全部 4 张表执行平滑迁移，自动把旧下标转换为对应 `server_id`；迁移过程对全部字段增加容错与 `COALESCE` 防护，杜绝历史 NULL 值触发约束而静默丢失数据；同时保留 `user_servers` 关联用户的级联外键（`ON DELETE CASCADE`）。
- **彻底根除“位移手术”，重排变为纯内存零开销**：从 `idstore.go` 和 `user_store.go` 中彻底删除了全部 8 个脆弱的移位与回滚函数（`ShiftServerIndices`、`RemoveByServerIndex`、`ReorderServerIndices` 等）；上游服务器排序彻底脱离数据库变更（Zero DB Mutation），实现平滑无感重排；删除上游统一由 `RemoveByServerID` 与 `RemoveServerGrants` 按 ID 级联清理对应映射与授权。
- **关联已知限制清空**：彻底解决了此前因 `user_watch_progress` 副本下标未同步而导致的排序偶发播放错位问题。

### 新功能：普通用户列表筛选改为本地状态

此前普通用户在客户端点击「收藏 / 已播放 / 未播放」等筛选时，用的是**上游共享账号**的状态，看到的是所有人的聚合结果。本次让代理接管这部分筛选：

- **本地生效**：`IsFavorite`、`IsPlayed`、`IsResumable` 改为按**本地观看记录**计算——上游只负责提供候选集，代理做本地交集、本地排序、本地分页
- **本地排序**：支持 `SortName`、`DateCreated`、`ProductionYear`、`CommunityRating`
- **季 / 集 / 搜索建议**接口同步补上本地观看状态覆盖，避免同一部剧在不同页面显示不一致的观看状态
- 新增 `user_filter.go`；`WatchStore` 新增 `GetPlayedItems` / `GetResumableItems`

### 虚拟用户 ID 透传缺陷修复

代理此前把客户端手里的 EIO **虚拟用户 ID** 原样发给上游，上游查不到该用户；`passthrough` 模式下，客户端复合认证头里的**本地 Token 与 UserId** 也会被带进上游请求。本版在代理出站出口统一归一化请求身份，并让普通用户的响应身份与其登录身份一致。实现落在新增的出站准备层（`outbound_identity.go` / `outbound_identity_policy.go` / `outbound_errors.go` / `outbound_log.go` / `upstream_auth_state.go` / `identifier_lookup.go`），`upstream.go` 只做接线。

**请求身份（全部上游请求）**

- **一次请求只冻结一次认证快照**：UserId 与 AccessToken 在同一把锁内读取，URL、body、认证头全部来自同一次快照，不会出现「早先读到的用户 ID 配上稍后取得的 token」
- **已支持接口的 UserId 归一化**：`Items`、`Shows/NextUp`、`Seasons`、`Episodes`、媒体库读取、`Genres/MusicGenres/Studios/Persons/Artists`、`Search/Hints`、`Views`、`/Users/{id}/...`、`PlaybackInfo`、`Sessions/Playing|Progress|Stopped|Capabilities` 等接口声明的 `UserId`（query 与顶层 JSON body）按目标上游身份写入；字段缺省则不新增
- **路径用户段归一化**：只替换业务 path 中完整的 `/Users/{id}` 用户段，不再对整条字符串做 `ReplaceAll`。旧 fallback 的全局字符串替换补丁已删除——它会把路径中任何位置出现的相同文本一起改掉
- **认证头清理**：复合认证头（`X-Emby-Authorization` / `Authorization`）里的 `UserId`、`Token` 与原始凭据在重建时移除，只保留 Client / Device / DeviceId / Version 等设备信息；captured / last-success / latest **所有身份来源**走同一套清理，旧的持久化捕获文件在加载时也会被清洗
- **`api_key` 只在流请求里出现**：客户端发来的 `api_key` / `ApiKey` 等大小写变体一律清除。**只有流请求**（含 redirect 模式的 `Location` 与 HLS 基准 URL）由同一次快照把上游 token 写入 query；普通 API 请求改由认证头认证，不再把 token 放进 URL——这既少了一处凭据暴露面，也不影响上游认证
- **会话事件状态码**：`Progress` / `Stopped` 无法准备请求时不再吞成 204，改为返回准备错误对应的状态码；上游网络失败仍维持原有 204 约定，停止清理在该路径上继续执行，不会因为上报失败而漏放并发名额

**响应身份（普通用户）**

- 新增 `clientFacingUserID`：已认证请求返回该请求自己的用户，仅在完全没有代理用户的公开/内部路径回退到全局占位 ID
- 聚合改写函数（`rewriteItems` / `mergedItemsPayload` / `mergeRoundRobinItems`）改为显式接收响应身份，后台聚合协程不会再拿到全局值
- 后台迟到结果的 ID 登记（`aggregation.go`）**有意保留全局值**——它只登记映射、不生成客户端响应，是生产代码中唯一的例外，已在代码中注明

**日志脱敏**

- redirect 目标、客户端流查询、上游错误里的 URL 一律经脱敏助手输出；`api_key` / `Token` / `Authorization` / 密码类字段、URL userinfo 与 fragment 不落日志
- `Debugf` 同样进入内存日志，因此同样脱敏，不以“只有 debug”为由保留凭据
- **对客户端的错误串同样脱敏**：`net/http` 的**传输错误**（连接失败、超时等）是按请求 URL 拼出来的，而流请求的 URL 含上游 token，此前该错误会原样转发给客户端；现已在出口统一去掉凭据，同时保留 `errors.Is/As` 语义，取消检测不受影响。已用变异验证覆盖（去掉脱敏后测试立即报出明文 token）

### Bug 修复

- **上游「自动 302」开关不生效**：上游配置里的 `followRedirects` 只在解析、写回与管理 API 之间往返，**没有任何请求路径读它**——`http.Client` 从未设置 `CheckRedirect`，因此无论面板选什么，Go 的默认行为（跟随最多 10 跳）恒定生效。该开关在 Node 版是接线的（`emby-client.js` 的 `maxRedirects: 5/0`），Go 重构时丢的。现已接上：`followRedirects: true`（默认）保持原有跟随行为不变，`false` 时请求停在上游的重定向处并按上游错误处理（502），**不会把上游的重定向地址交给客户端**——那个地址可能带上游自己的凭据
- **面板标签「自动 302」更名为「跟随上游重定向」**：原标签只写状态码，且与同一表单里播放模式的「直连模式 (302)」方向相反——一个指上游回 302 时本代理跟不跟，一个指本代理自己回 302。现标签写明动作与方向，选项为「跟随（默认）／不跟随」，并标注实际覆盖的 301/302/303/307/308
- **无 `ParentId` 的聚合列表分页错误**：普通用户请求不带 `ParentId` 的列表时存在两个缺陷——偏移量被应用两次，翻到第 2 页起可能直接返回空列表；`TotalRecordCount` 只报告当页条数、丢失上游总数，导致客户端无法正确分页。现改为由代理统一接管分页并正确回传总数
- **候选集截断无提示**：聚合扫描超过 5000 条时，现在会输出一条节流 WARN 说明总数与列表尾部可能被截断，而不是静默返回不完整的列表
- **`login` / `healthCheck` 超时未接入请求链路**：两个配置项此前不生效，现已接入；默认值由 10000ms 调整为 **30000ms**（与接线前的实际行为一致）。启动时会检查 `login` 或 `healthCheck` 是否小于 `api` 并给出提示
- **超时配置缺少上限**：现约束为单项最长 **1 小时**、健康检查间隔最长 **24 小时**、宽限期最长 **1 分钟**，避免误填极大值使超时形同虚设
- **管理面板宽限期输入框无法关闭功能**：两个宽限期输入的 `min` 由 1000 改为 0，并标注 `0=禁用`
- **管理面板入口多一跳、地址栏重复 `admin`**：`/admin` 原先 302 到 `/admin/admin.html`，地址栏最终停在带文件名的二级路径上。这一跳是被逼出来的——面板自身的资源引用是相对路径（`vendor/vue.global.prod.js`、`admin.js`），只有在以 `/` 结尾的目录 URL 下才能正确解析，而当时的 `/admin/` 返回的是 `http.FileServer` 的**目录列表**（列出 `admin.html`、`admin.js`、`vendor/`），并不是面板。现在 `/admin` 一跳跳到 `/admin/`，由 `/admin/` 直接返回面板内容，目录列表不再暴露；`/admin/admin.html` 继续可用，旧书签不受影响。`admin.html` 本身一行未改，因此磁盘上任何历史版本的面板文件在新入口下都能正常加载
- **安装脚本文件权限**：`install.sh` 与 `emby-in-one-cli.sh` 补齐 `data/` 与 `config.yaml` 的权限设置，避免脚本重写配置后权限被放宽
- **上游排序会让普通用户的「允许服务器」串位**（越权/失权风险）：`handleAdminUpstreamReorder` 只同步了 ID 映射（`IDStore.ReorderServerIndices`），**没有同步每个用户的允许服务器列表**——而该列表存的是**下标**，删除路径是有对应处理的（`UserStore.ShiftServerIndices`），排序这条漏了。面板上点一次上移/下移，普通用户的权限就悄悄指向另一台上游（实测：允许服务器 1 = "B"，排序后下标仍是 1，却已变成 "A"）。现补 `UserStore.ReorderServerIndices`，并与 ID 映射一起封进 `App.remapServerIndices`，两半不再可能被拆开；重映射会写回 `user_servers` 表（只改内存的话重启后权限又跳回去），且**保持「无限制用户」的空列表不变**——`nil`（允许全部）与空列表（不允许任何服务器）在鉴权里不是一回事
- **上游「认证方式」在面板上无法切换**：面板的 `authType` 只是从「`apiKey` 是否为空」**推导出来的展示值**，不是可写字段；后端更新分支里 `apiKey` 与 `password` 都只在非空时覆盖，没有任何分支能清掉另一种凭据，而校验要求两者**恰好其一**。结果 apiKey ↔ 用户名/密码 两个方向都被 400「上游认证方式必须为 apiKey 或 用户名+密码 二选一」挡下，配好之后只能删掉服务器重建。现在 `authType` 是真正的输入：显式声明的那一种凭据生效，另一种被清空；清除动作在逐字段写入**之后**执行，因此声明值胜过请求里顺带带上的旧凭据（面板切换时会带着旧的 `username`）
- **设置页保存后 `api` / `login` / `healthCheck` / `healthInterval` 不生效**：这四个值在构建上游客户端时被读入（`http.Client.Timeout`、客户端的 `timeouts` 字段、健康检查 ticker），而设置页保存走 `commitConfigSettingsOnly`（不重建上游池）——面板提示「保存成功」，运行中的客户端却一直用旧值，直到重启或碰巧改一次上游。现在设置页保存同样重建上游池（`healthInterval` 由这次重建顺带重启的健康检查循环生效），但**不重新登录**：凭据按 `serverKey` 沿用，上游不会被踢下线（已有用例 `TestAdminSettingsUpdateKeepsUpstreamOnlineAfterCommit` 继续守住这一点）。`global` 与三个宽恕期本来就是每请求读快照，行为不变

### 稳定性与可维护性

- **日志轮转**：新增 `logfile.go`，按大小轮转（默认 **10 MiB × 3**），可用 `LOG_MAX_SIZE_MB` / `LOG_KEEP` 调整；进程重启后能正确接续计数，不再从头覆盖
- **去重与收敛**：聚合扇出统一为泛型 `fanOutClients`；流媒体代理的多条路径统一为 `proxyStream`，消除重复实现
- **面板样式移出模板**：原先内联在 `admin.html` 里的样式规则移入构建产物，这也是 CSP 能去掉内联样式许可的前提

### 前端依赖自托管与 CSP 收紧

管理面板此前从四个第三方地址加载资源，其中两个是**浮动版本**——上游发新版会直接改变用户面板行为，且无法复现：

| 依赖 | 原来源 | 现在 |
|---|---|---|
| Tailwind CSS | Play CDN（官方标注仅限开发使用） | 构建期预生成静态 CSS，**407 KB JS → 18.9 KB CSS** |
| Vue 3 | `vue@3`（浮动版本） | 自托管，锁定 **3.5.42** |
| lucide 图标 | `lucide@latest`（浮动版本） | 自托管，锁定 **1.46.0** |
| Inter 字体 | Google Fonts | 自托管 latin 子集（面板是中文界面，Inter 无 CJK 字形，其余回落系统字体） |

新的 `Content-Security-Policy`：

```
default-src 'self'; script-src 'self' 'unsafe-eval'; style-src 'self';
font-src 'self'; img-src 'self' data:; connect-src 'self';
object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'self'
```

- 两个 `'unsafe-inline'` 均已移除，且**不再出现任何第三方来源**：面板既不从外部加载，也不向外部发送
- 同时移除 `X-XSS-Protection` 响应头——浏览器已移除该过滤器，而它当年在 Safari 上启用的遗留审计器反而引入了绕过
- 以上响应头**只作用于 `/admin` 路径，代理流量完全不受影响**
- **保留 `'unsafe-eval'`**：面板使用 DOM 内模板，Vue 需要在运行时编译它。去掉它要把模板改为构建期预编译，属于后续独立改动

### 仓库工程

- **行尾与 BOM 统一**：全仓库 **46 个文件**的行尾/BOM 问题一次性清理，现为 **100% LF、零 BOM**；另有 **14 个 Go 文件**此前未格式化，一并 `gofmt`
- 新增 **`.gitattributes`**（`* text=auto eol=lf` + 显式后缀 + 二进制声明 + `third_party/** -text`）与 **`.editorconfig`**，防止问题复发

### 测试与验证

- 新增测试文件：`user_filter_test.go`、`media_items_pagination_test.go`、`userdata_overlay_test.go`、`admin_panel_assets_test.go`
- 已 fresh 通过以下 Go 定向测试：
  - `go test ./internal/backend -run 'TestUserItems|TestItemsCollection|TestUserDataOverlay' -count=1`
  - `go test ./internal/backend -run 'TestAdminPanel|TestAdminResponses|TestAdminStatus|TestAdminUpstreamList|TestAdminProxyList' -count=1`
- 全量：`go test ./...` 全绿；`go test -race ./internal/backend/` → **414.4s，exit 0**
- 虚拟用户 ID 透传修复新增测试：`outbound_identity_test.go`、`outbound_identity_policy_test.go`、`identifier_lookup_test.go`、`response_identity_test.go`、`outbound_diagnostics_test.go`、`stream_identity_test.go`、`stream_hls_identity_test.go`、`passthrough_identity_test.go`
- 该批验证：`go build ./...` exit 0；`go test ./... -count=1` 全绿；`go test -race ./internal/backend -count=1` → **494.0s，exit 0**，无 DATA RACE
- 上游重定向开关新增 `upstream_redirect_test.go`：默认跟随、关闭时不跟随且回 502 且不把重定向目标当流返回、流请求连接失败时错误串不含上游 token、`errors.Is` 穿透脱敏包装；面板文案用 `admin_panel_assets_test.go` 的用例守住。两处均做变异验证：把标签改回「自动 302」、去掉错误脱敏，对应用例分别失败
- 该项复查后再次全量：`go build ./...` / `go vet ./...` / `gofmt` 干净；`go test ./... -count=1` 全绿；`go test -race ./internal/backend -count=1` → **510.8s，exit 0**，无 DATA RACE
- 面板设置接线复查（上游排序权限、认证方式切换、超时即时生效）新增测试：`admin_settings_reload_test.go`、`admin_upstream_auth_test.go`、`user_store_test.go` 的 `TestUserStoreReorderServers`、`multiuser_test.go` 的 `TestUpstreamReorderKeepsUserPermissionsOnTheSameServer`
- 该批四处均做**变异验证**：设置页保存改回不重建上游池 → 四个超时断言全部失败；移除 `applyDeclaredAuthType` → 两个方向的切换都退回 400；排序只同步 ID 映射 → 权限串回 "A"；索引只改内存不落库 → 重启后的持久化断言失败
- 该批全量：`go build ./...` / `go vet ./...` / `gofmt` 干净；`go test ./... -count=1` 全绿；`go test -race ./internal/backend -count=1` → **537.7s，exit 0**，无 DATA RACE
- 关键修复均做**变异验证**（故意破坏 → 确认测试失败 → 还原），覆盖：CSP 放回 `'unsafe-inline'`、样式表指回 CDN、面板资源改名、磁盘/内嵌回退方向反转、移除反斜杠守卫、移除 `/admin/{$}` 精确路由（确认 `/admin/` 退回目录列表时测试失败）
- **上游解耦持久化 `server_id` 重构验证**：
  - 新增测试：`server_id_migration_test.go`（旧版 SQLite 数据库原子平滑迁移与字段兼容防护）、`server_id_cascade_test.go`（删除上游时的 ID 映射与用户授权级联清理）、`server_id_reorder_test.go`（上游排序零数据库开销与映射授权稳定性）
  - 全量回归：`go test ./...` 100% 通过（ok 28.5s）；`go vet ./...` 0 错误 0 告警；二进制构建成功

### 已知限制

- **`IsUnplayed` / `Likes` / `Dislikes` / `IsFavoriteOrLiked` 对普通用户仍是上游语义**：
  - `IsUnplayed` 的语义是「未观看」= 全部 − 已观看，本地库无法枚举全集（这是补集语义，不是白名单语义）
  - `Likes` / `Dislikes` / `IsFavoriteOrLiked` 本地没有对应数据

  这些筛选会透传上游并返回共享账号的结果，同时给出响应头提示与节流 WARN 日志（仅普通用户，管理员不受影响）
- **`'unsafe-eval'` 仍在 CSP 中**，原因见上
- **管理面板 token 仍存放于 localStorage**：任何同源脚本都可读取。本次收紧 CSP 降低了被注入脚本触发的概率，但没有改变这一点
- **未分类接口的 UserId 保持原值**：动作表之外的 query / body / path 用户值**原样透传**并记录 `unclassified`。这意味着未知接口仍可能把本地 ID 或跨上游真实 ID 发到不理解它的上游；标记不等于修复
- **redirect 会把上游 token 放进直连 URL**：客户端因此可能得知上游真实用户 ID，不能把「客户端永远不知道上游 ID」当作安全前提
- **响应改写器仍按字段名推断语义**：未知接口中的多用户实体需要后续独立适配，替换响应身份参数不等于解决全部响应语义
- **raw body 不是「物理不可改写」**：JSON 声明以外的原始字节按原样转发（含前后空白），已知格式之外的 UserId 本轮不做适配
- **身份来源覆盖有限**：临时 session ID、已删除标识、重置数据库前的缓存值与过期 token 不在查询覆盖内
- **面板「默认播放模式」对已有上游无效（本次未修）**：全局模式只在**新建上游**时作为初始值写入（加载期 `normalizeUpstream` 把全局值填进每个上游），此后该上游的 `PlaybackMode` 非空，`streamPlaybackMode` 的「回退到全局」分支永远走不到；设置页保存又不重建上游池，因此改全局模式**既不立刻生效、重启也不生效**。更麻烦的是这次保存会把当时的旧模式当成「显式覆盖」写进每个上游（序列化条件 `upstream.PlaybackMode != cfg.Playback.Mode`），等于把全局设置**永久钉死**。要改某台上游的模式，请用该服务器的「播放模式」下拉（**即时生效**）。彻底修法需要区分「显式设置」与「继承全局」（空值=继承、校验允许空、序列化只写显式值），留待后续版本；新增服务器对话框的「播放模式」下拉目前也固定显示「代理模式」，与全局默认无关，同属这一处
- **删除网络代理不会清理上游对它的引用**：上游配置里的 `proxyId` 会留下悬空值，运行时静默回退为直连（只写一条日志），面板列表显示「不使用」，但配置文件里始终留着那个已删除的 id

### 文档与版本同步

- `README.md` / `README_EN.md`：当前版本与推荐部署版本同步更新为 **V1.4.4**；补充 `trustProxy` 使用前提与 nginx 配置片段、日志轮转说明、超时参考与「上游服务器显示离线 / 登录超时」FAQ；`followRedirects` 的注释写清实际覆盖的状态码与关闭后的行为
- `docker-compose.yml` / `install.sh` / `emby-in-one-cli.sh`：默认构建版本与 CLI 展示版本同步更新为 **V1.4.4**
- `Update Plan.md`：当前稳定版本同步更新为 **V1.4.4**

### 新功能：多推流线路（`streamingUrls`）

上游配置新增 `streamingUrls` 有序列表（管理面板为多行输入框，每行一条，也支持逗号分隔）：第 1 条为主线路，其余为备用线路。所有线路必须指向**同一台** Emby 服务器——多条线路是到同一服务器的多条路由，不是镜像集群（转码会话存在服务器本地，跨镜像换线路会导致 404）。

- **代理模式——连接级故障转移**：主线路连接失败（连接拒绝 / 超时 / TLS 错误）时自动改用备用线路拉流，客户端无感知；上游返回的任何 HTTP 状态（含 404/403，例如转码会话尚未就绪）**不**视为线路故障，不触发切换
- **直连模式——线路健康选择**：每个健康检查周期对推流线路做连接级存活探测（`GET /Videos/probe`，不带任何凭据）。**任何 HTTP 响应都算存活**——包括只反代 `/Videos/`、`/Audio/` 的分流线路返回的 403/404，不会被误杀；只有 DNS / TCP / TLS 失败才判死。被标记死亡的线路 60 秒内不再选用，之后自动恢复候选；全部被标记死时仍按配置顺序尝试（探测误判不会导致无线路可用）
- 302 直连发出后流量不经过代理，播放中途的线路故障由播放器重新拉取清单时自然切换
- 单条线路配置（或留空 = 与 `url` 相同）行为与旧版完全一致

**代理模式 HLS 清单重写修复（阻塞性）**：`RewriteM3U8ForItem` 输出的分片 URL 恢复为代理相对路径（虚拟 ID + 代理 token），上游主机名与上游 token 不再出现在客户端可见的清单中；无法路由的分片行（非 `/Videos/{id}` / `/Audio/{id}` 形态）原样透传但剥离上游凭据；上游部署在子路径（如 `/emby`）时该前缀不再泄漏进代理路径。测试同步补上主机名断言（旧断言只查子串、恰好被 `127.0.0.1` 测试地址绕过）

**涉及文件（多推流线路）**

| 文件 | 修改内容 |
|------|----------|
| `internal/backend/streamproxy.go` | HLS 清单重写改为代理相对路径；剥离不可路由行的凭据；丢弃上游路径前缀 |
| `internal/backend/config.go` | `StreamingURLs` 有序列表：流式序列解析、渲染、旧键迁移去重、快照深拷贝 |
| `internal/backend/upstream.go` | `StreamBaseURLs` 候选与死亡标记；`doRequestForMode` 拆分单次执行并在 stream 模式按候选故障转移；`BuildURLForMode` 选首个存活线路 |
| `internal/backend/stream_probe.go`（新增） | 连接级存活探测：任何 HTTP 响应即存活 |
| `internal/backend/healthcheck.go` | 健康检查周期接入线路探测（在线上游） |
| `internal/backend/admin_validation.go` / `handlers_admin.go` | `streamingUrls` 输入归一化（换行/逗号）、逐条校验、列表回显 |
| `public/admin.html` / `public/admin.js` | 推流地址多行输入框，数组与文本互转 |
| `internal/backend/streaming_urls_test.go`（新增） | 故障转移、HTTP 状态不触发切换、探测语义（403 存活）、redirect 选线、HLS 集成、配置往返 |
| `internal/backend/streamproxy_test.go` / `media_test.go` | 清单重写断言更新为代理相对路径 + 主机名守卫 |

### 新功能：每用户独立的首页库隐藏

管理员可为**每个用户（含管理员自己）**单独配置哪些媒体库不在 Emby 客户端首页显示，解决多上游聚合后首页库过多的问题。

- **按库勾选，按服务器分组**：管理面板"用户管理"页新增配置入口——每个用户的编辑弹窗内含"首页隐藏库"区块（按服务器分组列出库，每组带全选/全不选）；页面顶部的"管理员（我）"卡片可配置管理员自己的首页。勾掉一台服务器的全部库 = 该服务器从该用户首页整体消失
- **只隐藏首页库入口**：搜索、"最新添加"行、继续观看、接下来观看、播放、详情全部不受影响，被隐藏库的内容保持可达（已知局限：隐藏库的**新增内容仍会出现在"最新添加"行**，因 `/Items/Latest` 响应不携带库归属，逐条查询开销不可接受）
- **过滤覆盖 5 个列库端点**：`/Users/{id}/Views`（主路径）、`/Library/MediaFolders`、`/Library/VirtualFolders`、`/Library/SelectableRemoteLibraries`，以及 `/Users/{id}/Items` 根目录浏览（部分客户端如 Kodi Emby 插件经此旁路列库，按 `UserView`/`CollectionFolder` 类型过滤）
- **实时生效**：隐藏配置不写入 Token（Token 永不过期，快照会导致改配置后必须重新登录），每次请求实时读取内存快照，保存后下一次刷新首页即生效
- **保存契约（Patch 语义）**：提交中某服务器的 key 存在（含空数组 = 全部取消隐藏）则更新该服务器；key 缺席或为 `null` 则完全不触碰——离线服务器的已存配置由此天然保留，不会被误清空
- **库列表 TTL 缓存**：管理面板拉取上游库列表带 10 分钟内存缓存（`?refresh=1` 强制刷新）；服务器离线时回退到缓存副本，无缓存才报错。上游修改连接信息或删除时缓存自动失效
- **数据清理联动**：删除上游服务器 / 删除用户时自动清理对应的隐藏记录；收窄用户"允许服务器"时同步清理不再可访问服务器的记录（空列表 = 全部允许，不触发清理）

**技术实现（首页库隐藏）**

- 存储为共享 SQLite 库新表 `user_hidden_libraries(user_id, server_id, library_id)`，一行一条隐藏记录，无二级索引（复合主键前缀即索引）；管理员配置存于保留常量 `__admin__`（与易失的 `tokens.json` 解耦，用户 ID 为 32 位十六进制永不碰撞）
- 内存缓存采用 COW（`atomic.Pointer` 全量快照）：读路径零锁，写路径先提交 SQLite 事务再深拷贝换快照，任何路径不得原地修改已发布快照
- 过滤发生在 ID 虚拟化之前（此时 `item.Id` 仍是上游原始库 ID，即配置存储的键）

**涉及文件（首页库隐藏）**

| 文件 | 修改内容 |
|------|----------|
| `internal/backend/library_visibility.go`（新增） | 存储层：建表、COW 快照、Patch 写入、清理联动、`__admin__` 映射 |
| `internal/backend/library_filter.go`（新增） | 请求期过滤助手（5 个过滤点共用，含库类型判定） |
| `internal/backend/handlers_admin_home_libraries.go`（新增） | 管理 API：上游库列表（TTL 缓存）、管理员自助读写、Patch 语义应用 |
| `internal/backend/handlers_user.go` | `handleUserViews` 过滤（主路径） |
| `internal/backend/library_image.go` | `handleLibraryNamedArray` / `handleLibraryMediaFolders` 过滤 |
| `internal/backend/media_items.go` | `handleUserItems` 根目录旁路过滤（仅无 ParentId 分支） |
| `internal/backend/handlers_admin.go` | 用户列表回显 `hiddenLibraries`、用户更新接受 Patch 载荷并联动清理、上游更新/删除时缓存失效与记录清理 |
| `internal/backend/server.go` / `routes.go` | App 装配与新路由注册 |
| `public/admin.html` / `public/admin.js` | "管理员（我）"卡片、用户弹窗库勾选区块（仅编辑时显示）、管理员自助弹窗、离线组保留提示 |
| `internal/backend/library_visibility_test.go`（新增） | 存储层：增删改、Patch 清空、持久化、清理、COW 并发（-race） |
| `internal/backend/library_filter_test.go`（新增） | 5 个端点过滤命中/未命中、ParentId 路径不过滤、无 DB 降级 |
| `internal/backend/admin_home_libraries_test.go`（新增） | 库列表端点与 TTL/离线回退、Patch 语义（缺席/null/空数组）、用户更新回显、删除联动、权限 403 |

### 修复：安装脚本与 SSH 菜单在三处场景下的致命问题

- **全新安装失败（`无法创建专用运行用户 eio` 后回滚）**：安装脚本先用 `groupadd` 建了同名组，随后 `useradd` 未带 `-g`，其默认行为是再建一个同名用户组，撞上已存在的组即失败（真实报错 `group eio exists - if you want to add this user to that group, use -g.` 被 `2>/dev/null` 吞掉，只显示笼统的"无法创建"）。现组已存在时显式传 `-g`，组不存在时仍由 `useradd` 自建
- **无版本参数一键安装卡在旧稳定版的校验环节**：V1.4.4-rc1 测试期间，不指定版本的安装会经 `releases/latest` 解析到 V1.4.3，而 `.sha256` 校验和产物自 V1.4.4-rc1 起才随 Release 发布——旧版 Release 无校验和可校验。现对 V1.4.3 及以下版本默认跳过完整性校验（输出一条明确警告）；V1.4.4 及后续版本均走 Release 校验和验证。
- **SSH 菜单改密码/改账号后服务崩溃循环（`open config/config.yaml: permission denied`）**：菜单以 root 运行，而服务以专用用户 `eio`（binary 部署）或 uid 1000（Docker 部署）运行。选项 8（改密码）经内置 `--reset-password` 重写 `config.yaml` 与 `tokens.json`、选项 9（改账号）经 `awk+mv` 重写 `config.yaml`，root 重写后文件属主变为 root，服务重启即因读权限被拒而崩溃循环。两层修复：
  - **二进制层（治本）**：`WriteFileAtomic` 以 root 运行时在 rename 前把原文件的 uid/gid 转移到临时文件，原子写不再改变属主——覆盖 `--reset-password` 与运行期全部落盘路径
  - **菜单脚本层（兼容已部署的旧版二进制）**：新增 `restore_ownership`，选项 8/9 与在线更新写入后按 systemd unit 的 `User=`（无 systemd 时退回目录属主）还原属主；Docker 模式还原为 `1000:1000`

**涉及文件（安装与菜单修复）**

| 文件 | 修改内容 |
|------|----------|
| `release-install.sh` | 组已存在时 `useradd` 显式 `-g`，修复全新安装必失败；新增 `version_lte` 版本比较，V1.4.3 及以下默认跳过 sha256 校验（旧 Release 无校验和产物） |
| `internal/backend/atomicfile.go` | `WriteFileAtomic` rename 前调用 `preserveOwner` |
| `internal/backend/atomicfile_owner_unix.go`（新增）/ `atomicfile_owner_windows.go`（新增） | 属主保留的平台实现（Windows 为空操作） |
| `internal/backend/atomicfile_owner_unix_test.go`（新增） | root 下跨用户属主保留的回归测试（非 root 自动跳过） |
| `emby-in-one-cli.sh` | 新增 `restore_ownership` 并接入选项 8/9 与二进制在线更新 |

---

## V1.4.3

发布日期：2026-04-27

> V1.4.3 为 V1.4.2 的补丁版本，重点修复代理模式下独立字幕流仍暴露上游 `api_key`、导致部分 Emby 客户端选择字幕后自动回退为“无字幕”的问题，并同步更新对外版本号。

### Bug 修复

- 修复代理模式下 `PlaybackInfo` 返回的 `MediaStreams[].DeliveryUrl` 仅重写 item / `MediaSourceId`、却保留上游 `api_key` 的问题：现在会统一替换为代理 token，避免客户端后续拉取独立字幕流时因鉴权失败而自动取消字幕选择
- 修复 `.ass` 外挂字幕在部分 Emby 客户端中选择后立即回退为“无字幕”的问题；同类走 `/Subtitles/.../Stream.xxx` 独立字幕流链路的格式（如 `.ssa`、`.srt`、`.vtt` 等）也一并受益

### 测试与验证

- 已 fresh 通过以下 Go 定向测试：
  - `go test ./internal/backend -run 'TestPlaybackInfoAndMasterPlaylistProxy|TestPlaybackInfoRewritesSubtitleDeliveryURLForASSTracks|TestSubtitlePathResolvesMediaSourceID|TestVideoStreamFailsExplicitlyWhenMediaSourceTargetServerIsUnavailable' -count=1`

### 文档与版本同步

- `README.md` / `README_EN.md`：当前版本与推荐部署版本同步更新为 **V1.4.3**
- `docker-compose.yml` / `install.sh` / `emby-in-one-cli.sh`：默认构建版本与 CLI 展示版本同步更新为 **V1.4.3**
- `Update Plan.md`：当前稳定版本同步更新为 **V1.4.3**

---

## V1.4.2

发布日期：2026-04-20

> V1.4.2 为 V1.4.1 的补丁版本，重点修复播放状态双写对上游失败过度敏感的问题，并收紧跨服 `MediaSourceId` 的流路由行为，补充 PlaybackInfo 诊断日志。

### Bug 修复

- 修复普通用户标记已播放 / 未播放时，本地 `WatchStore` 状态更新会被上游 `UserData` HTML / 502 错误连带阻断的问题：本地 Played 状态现可独立落盘，不再依赖上游成功
- 修复 `WatchStore.MarkPlayed()` 仅执行 `UPDATE`、在无现有记录时无法创建播放状态的问题：现已改为 UPSERT，可直接写入首条 Played/Unplayed 记录
- 修复 stream 路径中 `MediaSourceId` 明确指向其他上游但目标服务器不可用时，代码仍可能继续沿用原服务器尝试请求的问题：现改为显式返回 `Target media source server is unavailable`
- 为 `PlaybackInfo` 增加按实例失败日志，记录具体失败的上游服务器与原始 item id，便于定位 `all upstream requests failed` 的真实来源

### 测试与验证

- 已 fresh 通过以下 Go 定向测试：
  - `go test ./internal/backend -run 'TestWatchStoreMarkPlayedUpsertsWithoutPriorRecord|TestUserDataPlayedStillUpdatesLocalStateWhenUpstreamFails|TestVideoStreamFailsExplicitlyWhenMediaSourceTargetServerIsUnavailable|TestPlaybackInfoAndMasterPlaylistProxy|TestAdminUpstream(Create|Update)PassthroughWithoutCapturedHeadersDoesNotCallUpstream|TestPassthrough(Reconnect|AuthErrorRecovery)WithoutCapturedHeadersDoesNotCallUpstream' -count=1`

---

## V1.4.1

发布日期：2026-04-18

> V1.4.1 为 V1.4.0 的补丁版本，重点修复 UA 伪装与 passthrough 身份透传安全问题，并修正源码仓库 Docker 构建上下文缺失导致的安装失败。

### Bug 修复

- 修复 `custom` UA 伪装模式仅在管理面板可配置、但未真正作用于后端链路的问题：管理 API、配置持久化、运行时请求头生成、登录认证、健康检查、图片代理与流媒体代理现已全部接通；再次编辑上游服务器时也会正确回填已保存的自定义字段
- 修复源码仓库 Docker 安装在 builder 阶段构建失败的问题：builder 现会显式复制 `public/` 目录参与 Go 编译，避免出现 `package emby-in-one/public is not in std` 错误
- 修复 passthrough 模式下剩余的主动登录入口仍可能以 `infuse-fallback` 身份触碰上游的问题：手动“重连上游”和 401/403 后自动恢复登录现已在无真实客户端身份时安全跳过，避免再次以 `Infuse` 身份误碰上游服务器

### 文档与版本同步

- `README.md` / `README_EN.md`：补充 `custom` 模式当前真实行为说明，并补充源码仓库 Docker 构建上下文要求
- `Update.md`：按补丁版本新增独立的 V1.4.1 条目，保留原始 V1.4.0 发布内容
- 对外显示版本统一更新为 **V1.4.1**

---

## V1.4.0

发布日期：2026-04-13

> V1.4.0 在 V1.3.0 Go 后端基础上新增多用户管理、独立观看历史、并发播放数限制、内容权限过滤、SSH 面板在线更新、管理面板版本号显示和角色权限体系，同时修复了多个稳定性和前端交互问题。

### 新功能：多用户管理

- **UserStore**：基于 SQLite（与 IDStore 共享 `data/mappings.db`）存储用户数据，使用参数化查询防止 SQL 注入，内存缓存加速查询
- **角色系统**：管理员（admin）和普通用户（user）两种角色。管理员拥有全部权限，普通用户仅能访问被分配的服务器
- **认证流程**：三步认证链（管理员匹配 → UserStore 认证 → 401 拒绝），使用 scrypt 密码哈希
- **Token 扩展**：Token 携带 Role 和 AllowedServers 字段，在每次 API 请求中自动过滤可访问的服务器
- **管理 API**：`GET/POST/PUT/DELETE /admin/api/users`，仅管理员可访问（`requireAdmin` 中间件）
- **管理面板**：新增「用户管理」页面，支持创建、编辑、启用/禁用、删除用户，可视化配置可访问服务器
- **SSH 面板**：新增菜单项 12-14，支持查看用户列表、添加用户、删除用户

### 新功能：独立观看历史

由于所有分发用户共享上游 Emby 账户，上游观看进度/已播放/收藏是共享的。V1.4 新增基于本地 SQLite 的独立观看历史系统：

- **管理员**保持上游行为不受影响
- **普通用户**的观看进度、已播放状态、收藏、继续观看和接下来观看完全隔离在本地数据库中
- 所有播放事件和用户操作**双写**至上游服务器和本地数据库
- 播放完成（进度 ≥ 90%）自动标记为"已看"
- 删除用户时自动清除其本地观看数据
- 首次播放某项目时自动从上游获取元数据以支持 NextUp 计算

### 新功能：并发播放数限制

- 每台上游服务器可独立配置最大并发播放数 `maxConcurrent`
- **PlaybackLimiter**：内存中跟踪每个 (用户ID, 服务器索引) 的播放状态
- 播放中和进度上报时自动刷新心跳，3 分钟无心跳自动释放占用
- 管理员豁免 `maxConcurrent` 限制
- 超出限制时返回 `429 Too Many Requests`

### 新功能：内容权限过滤

- 普通用户只能看到和播放被分配服务器上的内容
- `allowedClients(reqCtx)` 根据用户权限过滤在线客户端
- `isServerAllowed(reqCtx, serverIndex)` 单服务器权限检查
- 覆盖所有内容路由：UserViews、Items、搜索、媒体库、PlaybackInfo、流代理、Session 等
- MediaSource 服务器切换时额外验证目标服务器权限

### 新功能：聚合宽恕期与后台补全

搜索和媒体聚合不再阻塞等待所有上游服务器响应——引入宽恕期机制，快速服务器的结果即时返回，慢速服务器在宽恕期窗口内继续汇入：

- **三分离可配置宽恕期**：`searchGracePeriod`（搜索聚合，默认 3000ms）、`metadataGracePeriod`（元数据获取，默认 3000ms）、`latestGracePeriod`（最新添加，默认 0=等待所有服务器），管理面板超时设置区域可实时调整
- **通用聚合框架**：新建 `aggregation.go` 封装 `aggregateUpstreams()` 统一处理多上游扇出、宽恕期等待、结果合并
- **后台静默补全**：宽恕期超时后，后台 goroutine 继续收集剩余服务器结果并写入 ID 映射，不阻塞客户端响应，确保数据完整性
- **元数据多实例并行获取**：`handleUserItemByID` 的多实例元数据获取从顺序改为并行 goroutine + 宽恕期，减少请求延迟叠加

### 新功能：管理面板版本号显示

管理面板侧边栏底部显示当前运行版本号（如 `Emby-In-One v1.4.0`），便于快速确认版本。版本号通过编译时注入，支持 `--version` 命令行标志。向后兼容 V1.3.0 旧二进制（不返回 version 字段时不渲染）。

### 安全增强

- **参数化 SQL 查询**：UserStore 使用 `prepare` + `bindAll` + `step` 参数化查询，防止 SQL 注入。移除 `sqlEscape` 函数
- **Token 过期内存清理**：`save()` 遍历 Token 时，同时从内存中删除过期条目
- **防御性权限检查**：`reqCtx == nil` 或 `ProxyUser == nil` 时返回 false / 空列表，防止上下文缺失导致越权
- **并发限制防绕过**：通过聚合搜索选择不同服务器片源时，服务器切换前重新检查 `PlaybackLimiter.TryStart`
- **Admin API CORS 同源检查加固**：管理 API 的 CORS 同源检查改为仅使用 `r.Host`，防止通过 `X-Forwarded-Host` 伪造绕过
- **批量 ID 查询大小限制**：批量 `?Ids=` 查询参数新增 2000 个上限，防止恶意超大请求消耗资源
- **SSH 面板 JSON 注入修复**：SSH 管理菜单中用户名/密码直接拼接到 curl JSON 请求体的安全隐患，已通过 `json_escape()` 转义函数修复
- **UA 透传仅限管理员**：`passthrough` 模式下普通用户登录时不再捕获客户端 UA 标识（`SetCaptured`），仅管理员登录时采集，防止普通用户覆盖管理员已捕获的身份信息

### 安全审计修复

基于完整代码安全审计的修复，共修补 4 项漏洞：

- **密码验证明文回退移除**（HIGH）：`VerifyPassword()` 在存储的密码不是 scrypt 哈希格式时，原先回退到明文常量时间比较。虽然 `ensureAdminPasswordHashed()` 在启动时已将明文密码转为哈希，但此回退路径属于纵深防御缺失。修复后 `VerifyPassword()` 在存储密码不匹配 scrypt 格式时直接返回 `false`
- **代理测试 SSRF 防护**（CRITICAL）：`handleAdminProxyTest` 的 `targetUrl` 参数仅校验 `http(s)://` 格式，未限制为外部地址。已认证管理员可令代理向任意内网地址发请求（如云实例元数据 `169.254.169.254`）。新增 `isPrivateOrReservedIP()` 函数，DNS 解析后检查 `IsLoopback/IsPrivate/IsLinkLocalUnicast/IsUnspecified`，拦截私有/保留地址
- **IP 欺骗绕过登录限速**（HIGH）：`clientIP()` 原先无条件信任 `X-Real-IP` / `X-Forwarded-For`，攻击者可伪造 IP 绕过限速。新增 `server.trustProxy` 配置项（默认 `false`），仅在 `trustProxy: true` 时才信任代理头。**部署在反向代理后的用户需在 `config.yaml` 的 `server` 段添加 `trustProxy: true`**
- **限速器内存耗尽 DoS**（HIGH）：`loginRateLimiter.attempts` map 无容量上限，结合 IP 欺骗可无限增长导致内存耗尽。新增 10000 条上限（`loginMaxTrackedIPs`），超出容量时拒绝新 IP 登录请求

### Bug 修复

- 修复 `custom` UA 伪装模式仅在管理面板可配置、但未真正作用于后端链路的问题：管理 API、配置持久化、运行时请求头生成、登录认证、健康检查、图片代理与流媒体代理现已全部接通；再次编辑上游服务器时也会正确回填已保存的自定义字段
- 修复源码仓库 Docker 安装在 builder 阶段构建失败的问题：builder 现会显式复制 `public/` 目录参与 Go 编译，避免出现 `package emby-in-one/public is not in std` 错误
- 修复 passthrough 模式下剩余的主动登录入口仍可能以 `infuse-fallback` 身份触碰上游的问题：手动“重连上游”和 401/403 后自动恢复登录现已在无真实客户端身份时安全跳过，避免再次以 `Infuse` 身份误碰上游服务器
- 修复跨服务器播放时"继续观看"记录不更新：`translateSessionBodyIDs` 重写为独立解析每个 ID，目标服务器优先级改为 ItemId → MediaSourceId → PlaySessionId → ActiveStream
- 修复前端管理面板交互失效：旧 Token 加载时自动迁移 Role；`api()` 检查 `response.ok`；处理 204 无 body 情况；所有 async 方法添加 try-catch
- 修复前端网络代理检测显示 undefined：后端统一错误响应格式，前端添加 undefined 兜底
- 修复 `install-release.sh` 中 `curl` 命令缺少超时参数
- 修复选择保留配置和数据的卸载选项时，`find` 命令会意外删除整个项目目录
- 修复SSH 面板输出中 ANSI 颜色转义序列未渲染为颜色
- 修复SSH 面板所有交互式输入中退格键不会删除字符，而是输出 `^H`
- 修复管理面板代理连通性测试在上游返回 403（如 Cloudflare 拦截）时误报"连通失败"：改为只要收到 HTTP 响应即视为连通成功
- 修复 Docker 模式下"下载指定版本"下载 Release 二进制而非重建镜像的问题：拆分为 Binary/Docker 双模式下载安装路径
- 修复观看进度 UPSERT 仅更新 `position_ticks` 而未更新 `played` 和 `is_favorite`，导致已完成剧集被进度事件重置为"未看"并反复出现在 Resume 列表
- 修复子用户无本地观看记录时上游管理员的 `Played/IsFavorite/PlaybackPositionTicks` 泄露至普通用户页面——无记录时主动清除上游 UserData
- 修复 `GET /Items/{itemId}` 单条目路由缺少观看状态叠加调用，导致详情页显示上游管理员的观看标记
- 修复 Resume 首页同一部剧集显示多集：新增 SQL 窗口函数系列级聚合（`ROW_NUMBER() OVER PARTITION BY series_name`），每部剧集只保留最近一集进度
- 修复启动时脏数据（播放进度 ≥ 90% 但 `played` 仍为 0）导致 Resume 列表膨胀：启动时自动幂等迁移修正
- 修复管理面板普通用户可登录空白界面：`doLogin()` 增加 `/admin/api/status` 权限验证，非管理员提示并退出
- 修复 Passthrough 模式首次登录使用 Infuse 伪装身份被持久化，导致后续设备受限服务器全部 403：`recordSuccessfulIdentity()` 排除 `infuse-fallback` 来源
- 修复管理员浏览器登录时浏览器 UA 污染透传身份缓存：添加 `hasPassthroughIdentity` 前置检查
- 修复管理面板不显示上游节点地址：`handleAdminStatus` 字段名 `host` → `url` 与前端模板对齐
- 修复上游服务器离线/断开/删除后，以该服务器为元数据源的内容返回 404"找不到项目"：`resolveRouteID()` 和 `resolveFallbackTarget()` 增加 OtherInstances 回退，自动路由到持有相同内容的在线服务器
- 修复上游服务器离线后普通用户的"继续观看"和"接下来观看"全部消失：`enrichWatchItems()` 和 `handleLocalNextUp()` 新增离线重映射逻辑，通过 IDStore 查找在线替代服务器获取元数据

#### 稳定性修复

- 修复 ID 映射中 `activeStreamServer` 内存泄漏：过期条目未被清理，长时间运行后无限累积。已补充 TTL 淘汰逻辑
- 修复客户端身份持久化数据丢失：JSON 文件损坏时覆盖写入导致数据清零。已改为遇到错误时中止写入
- 修复数据库操作错误静默忽略：关键数据库操作失败时不记录日志。已补充条件日志输出
- 进行了高聚合代码的拆分，保证项目易读性和易维护性
- 新增 `install-release.sh` 中 `systemctl` 可用性检查，不可用时提示用户手动启动
- 增强 `go_install.sh` 密码生成鲁棒性：初始熵从 12 字节增加到 24 字节，确保截取密码长度充足

### Passthrough 延迟登录

`passthrough` 模式的上游不再在 `LoginAll()` 启动时使用 Infuse 身份尝试登录。新增 `HasCapturedHeaders()` 方法检测是否已有捕获的客户端身份，无已捕获身份时跳过登录。上游保持 Offline 状态直到真实客户端连接后自动完成认证，避免在上游 Emby 产生虚假 Infuse 设备记录。

### SSH 管理菜单增强

#### CLI 双模式部署

SSH 管理菜单新增 Binary/Docker 自动检测。所有操作（启动/停止/重启/更新/状态/日志/卸载/用户管理）自动分发到 systemd 或 Docker Compose 对应命令。

- **Binary 模式更新**：下载并执行 `release-install.sh`，自动停止/升级/重启 systemd 服务
- **Docker 模式更新**：源码重建流程——下载最新源码 → 替换源码（保留 config/data/log）→ 重建镜像 → 重启容器
- **Binary 模式状态**：显示 systemd 运行状态、PID、内存占用、运行时长、监听端口
- **菜单显示版本号**：标题栏显示当前版本号

#### CLI 自替换安全修复

修复 `do_update()` 使用 `cp` 直接覆盖正在执行的脚本导致 bash 懒读取出错的问题。改为 temp + `mv` 原子替换模式，`mv` 在同一文件系统上执行 `rename()` 系统调用，运行中的 bash 进程仍持有旧 inode 的文件描述符，可安全读完当前脚本。

---

## V1.3.1
发布日期：2026-04-02

> V1.3.1 针对部分客户端出现间歇性断线/401 的问题，对代理 Token 策略和上游认证恢复机制进行了改进。

### Token 永不过期
- 代理 Token 不再有 48 小时硬性过期限制，改为**永不过期**
- Token 仅在以下场景被撤销：用户主动登出、管理员修改密码、CLI `--reset-password`
- 修复 Yamby TV 等长时间后台挂起的客户端每 48 小时被强制 401 的问题

### 上游认证自动恢复
- 当上游服务器返回 401/403（非登录路径）时，代理自动触发异步重新登录
- 30 秒防抖：短时间内大量 401 不会导致登录风暴
- 登录路径本身的 401 不会触发恢复（避免死循环）
- 修复上游 Token 过期后需要手动重连的问题

### 密码修改安全增强
- 管理面板修改密码后，自动撤销所有已签发的代理 Token（要求所有客户端重新登录）
- CLI `--reset-password` 同步清除 tokens.json 中的所有会话

### 测试与维护
- 修复 `distribution_test.go` 中 `repoRootPath()` 路径层级错误
- 修复 `TestAdminHTMLSaveServerHandlesUpstreamErrors` 测试断言与实际 HTML 不匹配
- 导出 `TokenFileMode()` 确保 CLI 与核心模块使用一致的文件权限策略

---

## V1.3 (Pre-release)
发布日期：2026-03-30

> V1.3 将后端从 Node.js 重构为 Go，性能与并发处理能力大幅提升。以下为相对 V1.2.1 的新增功能与改进。

### 架构升级
- Go 后端取代 Node.js 实现，并发处理能力大幅提升，SQLite 持久化 ID 映射支持重启恢复
- 多服务器请求改为并行（goroutine），聚合延迟取决于最慢服务器而非所有服务器之和

### 新功能
- 4 级元数据优先级选择：priorityMetadata 标记 → 中文简介 → 更长简介 → 服务器顺序
- UA 伪装新增 custom 模式，可独立配置全部 5 个 Emby 身份标识字段（旧版仅支持 infuse/none）
- SSH 管理菜单：支持服务管理、账号管理、系统维护、更新服务
- 登录速率限制：连续 5 次失败锁定 IP 15 分钟，支持反向代理 IP 识别
- 优雅关机：收到 SIGINT/SIGTERM 信号后先排空活动连接再退出
- 搜索分页支持 StartIndex/Limit 参数

### 安全增强
- 请求体大小限制（2MB，超限返回 413）
- 配置文件权限收紧（0o600，防止其他用户读取密码）

### 管理工具改进
- 管理面板全面汉化
- SSH 面板现代化重写，新增更新服务功能
- 代理池管理面板支持连通性测试

---

## V1.2.1
发布日期：2026-03-29

### Bug 修复
- 修复港机/境外服务器 Docker 构建失败（exit code 100）：改为先尝试官方 Debian 源，失败再回退阿里云镜像
- 修复 --reset-password 命令行重置密码无效：saveConfig() 改为返回 Promise，等待磁盘写入后再退出
- 修复多服务器搜索结果仅显示第一个服务器内容：/Search/Hints 改为交错合并 + TMDB/标题去重

---

## V1.2

发布日期：2026-03-23

---

## 稳定性修复

### 搜索进入剧集时的观看历史隔离

修复通过搜索进入聚合剧集时，系列级观看历史混入多个上游服务器进度的问题。

- `GET /Users/:userId/Items/Resume?ParentId=...` 改为“主实例优先，顺序回退”
- `GET /Shows/NextUp?SeriesId=...` 改为“主实例优先，顺序回退”
- 当主实例返回了不属于当前剧集的条目时，会先过滤，再继续尝试同剧的下一实例
- 不再出现搜索进入剧集后把多个服务器的观看进度排在一起，导致集数重复或倒排（如 `2,1,2,3`）的情况

### HLS 代理清单重写修复

修复代理模式下 HLS 清单被重写为 `localhost` 绝对地址的问题，避免反向代理或公网域名部署时播放失败。

- `rewriteM3u8()` 改为输出代理相对路径，而不是 `http://localhost:<port>`
- 保留 `api_key` 替换逻辑，但不再向客户端暴露 `localhost` 或上游域名
- 代理模式下更适合直连、反向代理和公网域名部署场景

### 跨服附加实例关系持久化

修复 `otherInstances` 仅保存在内存中、重启后丢失的问题。

- 新增 SQLite 表 `id_additional_instances`
- `associateAdditionalInstance()` 现在同时写入内存和 SQLite
- 启动时自动恢复附加实例关系
- 重启后仍能保留多版本 `MediaSources`、同剧 fallback 与附加实例可见性

### 上游配置草稿验证

修复管理面板新增/编辑上游服务器失败后污染运行时配置的问题。

- 新增上游：先构造草稿并验证登录成功，再写入 `config.upstream` 与 `upstreamManager.clients`
- 编辑上游：先复制旧配置生成 draft，通过验证后再原子替换
- 失败时不再留下脏内存配置，也不会在后续 `saveConfig()` 时被意外落盘

## 安全修复

### Passthrough 客户端身份按 Token 隔离

修复 passthrough 模式下所有设备共享同一份已捕获客户端身份的问题。

- `captured-headers` 从全局单槽改为 `token -> headers` 映射
- 当前请求无实时客户端头时，仅允许回退到“当前 token 对应”的已捕获身份
- 登出、Token 撤销、Token 过期时同步清理对应 captured headers
- 避免多设备、多用户场景下 UA / 设备信息串线

### Admin API CORS 真正同源化

修复 `/admin/api/*` 反射任意 `Origin` 的问题。

- Admin API 不再反射任意来源的 `Access-Control-Allow-Origin`
- 管理面板接口回归真正的 same-origin 策略
- 普通 Emby 客户端接口仍保持宽松 CORS 兼容性

## 文档更新

- `README.md` 同步补充本次 HLS、Passthrough、持久化与 Admin 安全修复说明
- `README_EN.md` 同步补充本次 HLS、Passthrough、持久化与 Admin 安全修复说明
- 两份 README 中的 passthrough、HLS、ID 持久化描述已更新为当前实现

## 本次涉及文件

| 文件 | 修改内容 |
|------|----------|
| `src/utils/series-userdata.js` | 系列级用户态选择 helper |
| `src/routes/items.js` | 修复带 `ParentId` 的 `Resume` 聚合逻辑 |
| `src/routes/library.js` | 修复带 `SeriesId` 的 `NextUp` 聚合逻辑 |
| `src/utils/stream-proxy.js` | HLS 清单改为相对路径重写 |
| `src/routes/streaming.js` | 移除 `localhost` HLS 重写依赖 |
| `src/utils/captured-headers.js` | 改为 token 级客户端头隔离 |
| `src/emby-client.js` | passthrough 头优先级调整 |
| `src/routes/users.js` | 登录成功后按 token 捕获客户端头 |
| `src/auth.js` | Token 撤销/过期时清理 captured headers |
| `src/routes/admin.js` | 上游草稿校验提交流程 |
| `src/id-manager.js` | 附加实例关系持久化到 SQLite |
| `src/utils/cors-policy.js` | 新增 Admin/客户端分级 CORS 策略 |
| `src/server.js` | 接入新的 CORS 与请求上下文逻辑 |
| `tests/routes/items.resume-series.test.js` | `Resume` 回归测试 |
| `tests/routes/library.nextup-series.test.js` | `NextUp` 回归测试 |
| `tests/utils/stream-proxy.test.js` | HLS 重写测试 |
| `tests/utils/captured-headers.test.js` | passthrough token 隔离测试 |
| `tests/routes/admin.upstream-draft.test.js` | Admin 草稿提交流程测试 |
| `tests/id-manager.persistence.test.js` | `otherInstances` 持久化恢复测试 |
| `tests/utils/cors-policy.test.js` | Admin CORS 策略测试 |
| `README.md` | 同步更新功能与实现说明 |
| `README_EN.md` | 同步更新功能与实现说明 |

---

## V1.1

发布日期：2026-03-23

---

## 安全增强

### 管理员密码哈希存储

管理员密码不再以明文形式存储在 `config.yaml` 中。系统现使用 Node.js 内置 `crypto.scryptSync` 算法进行加盐哈希处理。

- 当前默认 Go 后端会在**服务启动时**自动将明文密码迁移为哈希格式，无需等待首次登录
- 使用 `crypto.timingSafeEqual` 进行安全的常量时间比较，防止时序攻击
- 每次哈希使用 16 字节随机盐，格式为 `salt:hash`

### Token 过期与撤销机制

代理认证 Token 现具有 48 小时有效期，超时后自动失效。

- `validateToken` 增加 TTL 校验，过期 Token 自动清除
- 持久化保存时过滤已过期 Token，避免 `tokens.json` 无限膨胀
- 新增 `revokeToken` 方法，支持主动撤销 Token
- 新增 `POST /admin/api/logout` 登出端点

### 密码修改安全验证

通过管理面板修改管理员密码时，现需提供当前密码进行身份确认。

- `PUT /admin/api/settings` 接口在检测到密码修改请求时，要求携带 `currentPassword` 字段
- 当前密码验证失败返回 `403 Forbidden`
- 新密码自动以哈希格式存储，无需额外处理
- 管理面板已同步更新，密码输入框下方动态显示「当前密码（验证）」输入框

### 配置文件写入保护

`saveConfig` 函数引入 Promise 链序列化机制，防止并发写入导致配置文件损坏。

- 多个管理操作（添加服务器、修改设置等）同时触发时，写入操作按队列顺序依次执行
- 写入失败时捕获异常并记录日志，不影响服务运行

### Redirect 模式安全提示

在管理面板中选择「直连模式 (302)」时，新增可视化安全警告。

- 全局设置和单服务器设置中的播放模式选择器均已添加警告
- 明确告知管理员：直连模式会将上游服务器的 Access Token 暴露在重定向 URL 中

---

## 访问控制

### Fallback 路由认证加固

兜底路由（未匹配到特定路由的请求）现要求有效的代理认证 Token。

- 此前未认证请求可通过 Fallback 路由直接转发至上游服务器
- 现由 `requireAuth` 中间件拦截，未认证请求返回 `401 Unauthorized`

### CORS 策略分级

Admin API 和 Emby 客户端路由采用差异化 CORS 策略。

- `/admin/api/*` 路径：仅允许同源请求，`Access-Control-Allow-Origin` 设为请求来源
- 其他 Emby 客户端路由：保持 `Access-Control-Allow-Origin: *`，确保各类 Emby 客户端兼容

---

## 稳定性修复

### ID Manager 迭代删除修复

修复 `removeByServerIndex` 在迭代 Map 时同时删除元素可能跳过条目的问题。

- 改为先收集所有待删除的 key，再统一执行删除操作
- 确保删除上游服务器时所有关联的 ID 映射被完整清理

### Admin 端点边界校验完善

- `POST /api/upstream/:index/reconnect`：新增索引范围检查，越界返回 `404`
- `POST /api/upstream/reorder`：新增 `fromIndex` / `toIndex` 范围检查，越界返回 `400`
- `POST /api/upstream`：新增 URL 协议校验，仅允许 `http://` 和 `https://` 前缀

### PlaySession 定时清理

`playSessions` Map 新增 30 分钟周期性清理，独立于请求触发。

- 此前仅在注册新 PlaySession 时附带清理过期条目
- 现通过 `setInterval` 主动清理，使用 `.unref()` 不阻止进程退出
- 防止长时间无新播放请求时过期 Session 持续占用内存

---

## 性能优化

### 日志文件级别调整

文件日志 transport 默认级别从 `debug` 调整为 `info`，大幅减少生产环境日志文件体积。

- 支持通过环境变量 `FILE_LOG_LEVEL` 自定义文件日志级别
- 控制台日志级别不变，仍由 `LOG_LEVEL` 环境变量控制（默认 `info`）

### ID 重写器内存优化

`rewriteResponseArray` 中的循环引用检测 Set 改为按 item 隔离创建。

- 此前所有 item 共享一个 `seen` Set，导致前序 item 的对象引用无法被 GC 回收
- 现每个 item 使用独立 Set，处理完即可释放，降低大型响应的峰值内存占用

### BufferTransport 防重复注册

`createAdminRoutes` 中的 Winston BufferTransport 添加重复检测守卫。

- 通过检查现有 transport 的构造函数名称避免重复添加
- 防止热重载等场景下产生重复日志条目

### Dockerfile 多阶段构建

Docker 镜像改为两阶段构建，运行时镜像不再包含编译工具链。

- **builder 阶段**：安装 `build-essential`、`python3`、`g++`、`make`，编译 `better-sqlite3` 等原生模块
- **runtime 阶段**：基于干净的 `node:20-slim`，仅拷贝编译好的 `node_modules` 和源码
- 最终镜像体积显著减小

---

## 修改文件清单

| 文件 | 修改内容 |
|------|----------|
| `src/auth.js` | 密码哈希、Token TTL、撤销机制 |
| `src/config.js` | 写入队列序列化 |
| `src/server.js` | CORS 分级策略、传递 authManager |
| `src/routes/admin.js` | 登出端点、密码验证、URL 校验、边界检查、Transport 防重 |
| `src/routes/fallback.js` | 添加 requireAuth |
| `src/routes/playback.js` | playSessions 定时清理 |
| `src/id-manager.js` | 迭代删除修复 |
| `src/utils/logger.js` | 文件日志默认级别调整 |
| `src/utils/id-rewriter.js` | seen Set 按 item 隔离 |
| `public/admin.html` | Redirect 警告、当前密码验证框 |
| `Dockerfile` | 多阶段构建 |

---

## 升级说明

### 从 V1.0 升级

1. **密码自动迁移**：当前默认 Go 后端会在服务启动时自动将 `config.yaml` 中的明文密码转换为哈希格式，无需等待首次登录。
2. **已有 Token 过期**：升级后已发放的 Token 将在 48 小时后自动失效，需重新登录。
3. **Docker 用户**：重新构建镜像即可（`docker compose build && docker compose up -d`），镜像体积会明显减小。
4. **日志级别**：文件日志默认降至 `info`，如需调试级别日志，设置环境变量 `FILE_LOG_LEVEL=debug`。
5. **无破坏性变更**：所有 Emby 客户端接口行为保持不变，升级对终端用户透明。
