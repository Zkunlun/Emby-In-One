# 上游保号提醒（Telegram）Implementation Plan

> **For agentic workers:** Native execution in this session (main agent implements Go + React, runs tests/builds), followed by independent adversarial review using `claude-opus-5-5` (`thought_level: high`).

**Goal:** Implement per-upstream keepalive rules, strict upstream `UserData` readback verification, admin-panel Telegram Bot configuration, and daily 21:00 CST batched reminder delivery without touching upstream health or lifecycle state.

**Architecture:** Extend `ConfigStore` (`config.yaml`), `UpstreamActivityStore` (SQLite `upstream_watch_activity` + `keepalive_reminder_state`), async throttled upstream `UserData` verification from `Progress`/`Stopped`, a standalone `keepalive_telegram.go` notifier & hourly UTC+8 21:00 scheduler, admin APIs, and the embedded React panel.

**Tech Stack:** Go (stdlib + existing SQLite CGO layer), React 19 + TypeScript + Vite + Tailwind CSS.

**Spec:** [2026-12-21-keepalive-tg-reminder-design.md](../specs/2026-12-21-keepalive-tg-reminder-design.md)

## Global Constraints
- No new Go or npm dependencies.
- Never echo `botToken` in API responses, errors, or logs.
- Never modify upstream online/health/enabled/delete state on keepalive expiry.
- Preserve backwards compatibility for old `config.yaml` containing `keepalive.thresholdDays`.
- Keep changes surgical and minimal (Karpathy guidelines).

## Review Focus
1. Old `config.yaml` with `keepalive.thresholdDays` loads cleanly and ignores the removed field without error.
2. `botToken` is redacted from every API response, error message (including `net/url` errors), and log line; empty input on save preserves existing token.
3. Local `WatchStore` overlay never fools keepalive verification — readback queries the upstream directly via `UpstreamClient.RequestJSON`.
4. `Progress`/`Stopped` on a movie with *stale* old `UserData` only counts if `LastPlayedDate` is fresh or `PlaybackPositionTicks` updated meaningfully; `stream`/`redirect` never update keepalive.
5. UTC+8 21:00 scheduler works without OS `tzdata`, batches multiple due upstreams into one message, stays silent when none due, deduplicates within the same Beijing date, and tolerates short cycles (`keepaliveDays <= 3`).

---

### Task 1: Config & SQLite Activity Store Extensions
**Files:**
- Modify: `internal/backend/config.go`
- Modify: `internal/backend/upstream_activity_store.go`
- Modify: `internal/backend/admin_validation.go`
- Test: `internal/backend/keepalive_config_test.go`

- [ ] Extend `KeepaliveConfig` (`Enabled`, `BotToken`, `ChatIDs`, `ProxyID`) and `UpstreamConfig` (`KeepaliveEnabled`, `KeepaliveDays`), clone `ChatIDs` in `Snapshot`/`Replace`, ignore legacy `thresholdDays` in YAML parser, support flow-sequence `chatIds: [...]`, validate `keepaliveDays` (1–365 when enabled).
- [ ] Add `baseline_at` column migration to `upstream_watch_activity`, add `keepalive_reminder_state` table, add `RecordVerifiedWatch`, `EnsureBaseline`, `ResetBaseline`, `LastRemindedDate`, `SetLastRemindedDate`, and shared status/remaining computation `evaluateKeepaliveStatus`.
- [ ] Update `adminUpstreamInput`, `applyAdminUpstreamInput`, `validateUpstreamDraft`.
- [ ] Run targeted unit tests.

### Task 2: Strict Upstream `UserData` Verification
**Files:**
- Create: `internal/backend/keepalive_verify.go`
- Modify: `internal/backend/session_userdata.go`
- Modify: `internal/backend/media_stream.go`
- Modify: `internal/backend/fallback_proxy.go`
- Test: `internal/backend/keepalive_verify_test.go`

- [ ] Remove `notePassiveUpstreamActivity` calls from `stream`, `redirect`, `Playing`, `PlayingItems`, and legacy `fallback_proxy` progress shortcut.
- [ ] Add `scheduleKeepaliveVerification(serverID, upstreamUserID, upstreamItemID, eventKind, reportedTicks, reportedPlayed)` with 5-minute throttle and in-flight dedup map on `App`.
- [ ] Query upstream directly via `client.RequestJSON` (`GET /Users/{uid}/Items/{itemId}?Fields=UserData`) with 10s timeout; verify fresh `LastPlayedDate` or valid progress before calling `RecordVerifiedWatch`.
- [ ] Wire into `handleSessionPlayingProgress` (when `2xx` and `PositionTicks > 0`) and `handleSessionPlayingStopped` (when `2xx` and `PositionTicks > 0 || Played`).
- [ ] Unit test: fresh progress confirmed, stale/zero progress rejected, upstream HTTP failure rejected, local `WatchStore` ignored, throttle respected.

### Task 3: Telegram Notifier & 21:00 CST Scheduler
**Files:**
- Create: `internal/backend/keepalive_telegram.go`
- Modify: `internal/backend/server.go`
- Test: `internal/backend/keepalive_telegram_test.go`

- [ ] Implement `beijingLocation = time.FixedZone("CST", 8*3600)`, `keepaliveWarnDays = 3`, `redactTelegramSecret`, `maskBotToken`, `parseChatIDs`, `formatKeepaliveMessage`, `sendTelegramMessage`, `runKeepaliveCheckOnce`, and hourly scheduler in `App.Run()`.
- [ ] Support optional `proxyId` via `buildProxyTransport`, direct otherwise, 15s timeout, plain text body (no parse_mode injection), fixed `api.telegram.org` base (overridable in unit tests via field).
- [ ] Unit test: warning/today/expired message formatting (incl. SNTP 20-day scenario: 17/18/19/20/21 days and 2-day short cycle), empty silence, batching, same-day idempotency, failure does not set `last_reminded_date`, token redaction in errors.

### Task 4: Admin API & Existing Tests Update
**Files:**
- Modify: `internal/backend/handlers_admin.go`
- Modify: `internal/backend/handlers_admin_activity.go`
- Modify: `internal/backend/routes.go`
- Modify: `internal/backend/wave4_activity_test.go`

- [ ] Update `GET/PUT /admin/api/settings` for masked `keepalive` settings (`hasBotToken`, `botTokenMasked`, `chatIds`, `proxyId`, preserve on blank, `clearBotToken`).
- [ ] Add `POST /admin/api/keepalive/test` and `POST /admin/api/upstream/{id}/keepalive-reset`.
- [ ] Update `GET /admin/api/upstream`, `POST/PUT /admin/api/upstream` (auto-ensure baseline when enabling), and `GET /admin/api/upstream-activity` (per-upstream statuses).
- [ ] Update `wave4_activity_test.go` to match the new strict per-upstream contract and verify all Go tests pass.

### Task 5: React Admin UI & Build
**Files:**
- Modify: `web/src/model.ts`
- Modify: `web/src/settings.tsx`
- Modify: `web/src/upstreams.tsx`
- Modify: `web/src/overview.tsx`
- Rebuild: `public/` via `npm run build` in `web/`

- [ ] Update types and form helpers in `model.ts`.
- [ ] Replace global keepalive block in `settings.tsx` with `Telegram 保号提醒推送` (enabled toggle, Bot Token input w/ masked hint & clear option, Chat IDs textarea, proxy dropdown, send test button).
- [ ] Add `保号提醒` section/controls in `upstreams.tsx` create/edit drawer, updated status pills, `标记已保号` action, and updated `保活预警` filter.
- [ ] Update `overview.tsx` warning count/pill.
- [ ] Run `npx tsc --noEmit`, `npm run build`, and `phase8-admin-ui-contract.test.cjs`.

### Task 6: Verification & Independent Adversarial Review
- [ ] Run full `go test ./...` and UI contract tests.
- [ ] Invoke independent adversarial reviewer (`antigravity` / `claude-opus-5-5` / `thought_level: high`) with `git diff` and spec.
- [ ] Fix any blocking/valid findings, re-run affected tests, and report summary.
