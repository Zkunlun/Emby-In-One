# 上游保号提醒（Telegram）设计文档

> 日期：2026-12-21 · 分支：`feat/keepalive-tg-reminder` · 基线：`V1.4.25`（`f0cbfc5`）

## 1. 目标与非目标

### 目标
1. **管理面板直接配置 Telegram 推送**：在「设置 → Telegram 保号提醒推送」中填写 `Bot Token`、`Chat ID`（支持 1 个或多个，换行/逗号分隔）、总开关、可选复用现有 `proxies` 网络代理及「发送测试消息」按钮，无需进 VPS 终端编辑 `config.yaml`。
2. **每上游独立保号规则**：移除全局默认 `thresholdDays`（7 天）；在「添加节点」与「编辑节点」界面中独立设置保号开关（`keepaliveEnabled`）与开启后必填的保号周期（`keepaliveDays`，1–365 天）；现有上游升级后默认关闭，由管理员按需编辑开启。
3. **严格保号判定（直查上游 `UserData`）**：移除 `stream`/`redirect`/`playing` 的宽泛记录逻辑；仅在上游返回 2xx 确认 `Progress`（`PositionTicks > 0`）或 `Stopped`（`PositionTicks > 0` 或 `Played == true`）后，异步节流直查上游 `GET /Users/{upstreamUserId}/Items/{upstreamItemId}?Fields=UserData`（绕过 EIO 本地 `WatchStore` 覆盖），核实上游确实返回有效观看进度记录后才更新 `last_watch_at`。
4. **北京时间 21:00 合并提醒**：后台每小时巡检一次，仅在北京时间（固定 `UTC+8`）`21:00–21:59` 窗口内，将所有临期（剩余 ≤ 3 天）、今日到期（剩 0 天）及已过期 X 天的已启用上游合并为 1 条 TG 消息发出；无到期上游静默不发；按 `last_reminded_date`（`YYYY-MM-DD`）幂等去重。

### 非目标与红线
- 绝不自动模拟观影/签到/伪造播放进度。
- 绝不触碰上游健康检查、在线状态、启停、配置修改或删除逻辑（上游即使超期仍可继续正常使用）。
- 绝不在 API 响应、日志或错误文本中泄露 `Bot Token` 明文。
- 不新增独立侧边栏大页面，不引入新的外部 Go 依赖。

## 2. 配置与存储

### `config.yaml`（沿用现有手写 YAML 解析/序列化）
- 顶层 `keepalive`：
  - `enabled`（bool）：TG 推送总开关（关闭时，已开启保号的上游仍继续记录有效观影）。
  - `botToken`（string）：敏感凭据，`0600` 原子写入；API 永不回显明文。
  - `chatIds`（[]string）：目标用户/群组/频道 Chat ID 列表。
  - `proxyId`（string）：可选，引用 `proxies[].id`，空为直连。
  - 解析旧字段 `thresholdDays` 时静默忽略，确保旧配置无缝启动。
- 单上游 `upstream[]`：
  - `keepaliveEnabled`（bool，默认 `false`）
  - `keepaliveDays`（int，开启时必填 `1–365`）

### SQLite 表
- `upstream_watch_activity`：幂等 `ALTER TABLE` 新增 `baseline_at INTEGER NOT NULL DEFAULT 0`。
  - `last_watch_at`：仅在上游 `UserData` 回查确认成功时更新。
  - `baseline_at`：首次开启保号且无观影记录时写入当前时间；管理员手动「标记已保号」时更新为当前时间。
  - 计算未观影天数取 `effectiveAt = max(last_watch_at, baseline_at)`。
- `keepalive_reminder_state`：`key TEXT PRIMARY KEY, value TEXT NOT NULL`，保存 `last_reminded_date`（北京时间 `YYYY-MM-DD`）。

## 3. 核心算法与边界

- **提前提醒窗口**：固定常量 `keepaliveWarnDays = 3`。
- **天数计算**（北京时间 `time.FixedZone("CST", 8*3600)`）：
  - `idleDays = max(0, int(now.Sub(effectiveAt) / (24 * time.Hour)))`
  - `remaining = keepaliveDays - idleDays`
  - `remaining > 3` → `healthy`（不提醒）
  - `1 <= remaining <= 3` → `warning`（`剩余 X 天到期`）
  - `remaining == 0` → `today`（`今日到期`）
  - `remaining < 0` → `expired`（`已过期 X 天`）
- **回查上游判定**：
  - 节流：同一上游距上次 `last_watch_at` 不足 5 分钟或已有回查飞行中时跳过。
  - `Stopped` 触发时短暂等待 `2s` 再查（可通过测试钩子覆盖），减少上游落库竞态。
  - 判定通过：`UserData.LastPlayedDate` 解析成功且 `>= sessionRef - 5m`（或 `> existing last_watch_at`），或 `UserData.PlaybackPositionTicks > 0`（匹配本次上报或非零且距上次无更晚记录），或 `UserData.Played == true` 且非旧已播状态。
  - 回查失败/超时/非 2xx/无 `UserData` 或无有效进度 → 不更新 `last_watch_at`，不影响播放主链路。
- **Telegram API 安全**：
  - 固定地址 `https://api.telegram.org/bot<token>/sendMessage`，纯文本发送（无未转义 HTML/Markdown）。
  - 错误与日志统一经过 `redactTelegramSecret` 剥离 `bot<token>` 与原始 Token。
  - 若 `proxyId` 存在，复用 `buildProxyTransport`；超时 `15s`。

## 4. 接口与管理面板

- `GET /admin/api/settings`：`keepalive` 返回 `{ enabled, hasBotToken, botTokenMasked, chatIds, proxyId }`。
- `PUT /admin/api/settings`：`keepalive` 接收 `{ enabled?, botToken?, clearBotToken?, chatIds?, proxyId? }`（`botToken` 留空保留原值）。
- `POST /admin/api/keepalive/test`：发送测试消息（可使用已保存或表单临时值），返回逐目标脱敏结果。
- `GET/POST/PUT /admin/api/upstream`：支持 `keepaliveEnabled` / `keepaliveDays` 校验与持久化。
- `GET /admin/api/upstream-activity`：返回每上游 `keepaliveEnabled`、`keepaliveDays`、`lastWatchAt`、`baselineAt`、`idleDays`、`remainingDays`、`status`（`disabled`/`healthy`/`warning`/`today`/`expired`）。
- `POST /admin/api/upstream/{id}/keepalive-reset`：更新 `baseline_at = now`（手动「标记已保号」）。
- React UI（`web/src/{model,settings,upstreams,overview}.tsx`）同步改动并构建内嵌 `public/`。
