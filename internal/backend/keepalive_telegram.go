package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	keepaliveReminderHour  = 21
	keepaliveCheckInterval = 10 * time.Minute
	defaultTelegramAPIBase = "https://api.telegram.org"
	telegramSendTimeout    = 15 * time.Second
)

var (
	beijingLocation    = time.FixedZone("CST", 8*3600)
	telegramBotPathRE  = regexp.MustCompile(`/bot[^/\s"']+`)
	telegramBotTokenRE = regexp.MustCompile(`^\d+:[A-Za-z0-9_-]{20,}$`)
)

func validateTelegramBotToken(token string) error {
	if !telegramBotTokenRE.MatchString(token) {
		return errors.New("Bot Token 格式不正确（应为 数字:密钥，不能包含空白或斜杠）")
	}
	return nil
}

type keepaliveSchedulerState struct {
	mu      sync.Mutex
	apiBase string
	wg      sync.WaitGroup
}

type keepaliveAlertItem struct {
	ServerID      string
	ServerName    string
	Status        string // "warning" | "today" | "expired"
	KeepaliveDays int
	IdleDays      int
	RemainingDays int
}

type telegramSendResult struct {
	ChatID  string `json:"chatId"`
	Success bool   `json:"success"`
	Error   string `json:"error,omitempty"`
}

func maskBotToken(token string) string {
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}
	if len(token) <= 4 {
		return "****"
	}
	return "****" + token[len(token)-4:]
}

func redactTelegramSecret(msg, token string) string {
	out := msg
	if token = strings.TrimSpace(token); token != "" {
		out = strings.ReplaceAll(out, token, "[REDACTED]")
	}
	return telegramBotPathRE.ReplaceAllString(out, "/bot[REDACTED]")
}

func (a *App) telegramAPIBase() string {
	if a.keepaliveScheduler.apiBase != "" {
		return strings.TrimRight(a.keepaliveScheduler.apiBase, "/")
	}
	return defaultTelegramAPIBase
}

func formatKeepaliveMessage(serverName string, now time.Time, alerts []keepaliveAlertItem) string {
	nowBJ := now.In(beijingLocation)
	var b strings.Builder
	title := strings.TrimSpace(serverName)
	if title == "" {
		title = "Emby In One"
	}
	fmt.Fprintf(&b, "【%s】上游保号提醒（%s 北京时间）\n\n", title, nowBJ.Format("2006-01-02 15:04"))
	for _, item := range alerts {
		switch item.Status {
		case "expired":
			fmt.Fprintf(&b, "• %s：已过期 %d 天（周期 %d 天，已 %d 天未观影）\n",
				item.ServerName, -item.RemainingDays, item.KeepaliveDays, item.IdleDays)
		case "today":
			fmt.Fprintf(&b, "• %s：今日到期（周期 %d 天，已 %d 天未观影）\n",
				item.ServerName, item.KeepaliveDays, item.IdleDays)
		default:
			fmt.Fprintf(&b, "• %s：剩余 %d 天到期（周期 %d 天，已 %d 天未观影）\n",
				item.ServerName, item.RemainingDays, item.KeepaliveDays, item.IdleDays)
		}
	}
	b.WriteString("\n请通过客户端实际观看影片产生进度记录以完成保号。")
	return b.String()
}

func (a *App) buildTelegramHTTPClient(proxyID string, proxies []ProxyConfig) (*http.Client, error) {
	if strings.TrimSpace(proxyID) == "" {
		return &http.Client{Timeout: telegramSendTimeout}, nil
	}
	proxy := findProxy(proxies, proxyID)
	if proxy == nil {
		return nil, errors.New("所选网络代理不存在")
	}
	transport, ok := buildProxyTransport(proxy.URL, a.Logger, "keepalive-telegram")
	if !ok {
		return nil, errors.New("无法创建代理连接")
	}
	return &http.Client{
		Transport: transport,
		Timeout:   telegramSendTimeout,
	}, nil
}

func (a *App) sendTelegramMessage(ctx context.Context, cfg KeepaliveConfig, proxies []ProxyConfig, text string) []telegramSendResult {
	token := strings.TrimSpace(cfg.BotToken)
	chatIDs := normalizeChatIDs(cfg.ChatIDs)
	results := make([]telegramSendResult, 0, len(chatIDs))
	if token == "" || len(chatIDs) == 0 {
		return results
	}
	client, err := a.buildTelegramHTTPClient(cfg.ProxyID, proxies)
	if err != nil {
		for _, id := range chatIDs {
			results = append(results, telegramSendResult{ChatID: id, Success: false, Error: err.Error()})
		}
		return results
	}
	endpoint := a.telegramAPIBase() + "/bot" + token + "/sendMessage"
	for _, chatID := range chatIDs {
		sendErr := postTelegramText(ctx, client, endpoint, token, chatID, text)
		if sendErr != nil {
			results = append(results, telegramSendResult{
				ChatID:  chatID,
				Success: false,
				Error:   redactTelegramSecret(sendErr.Error(), token),
			})
			continue
		}
		results = append(results, telegramSendResult{ChatID: chatID, Success: true})
	}
	return results
}

const maxTelegramResponseBytes = 64 * 1024

func postTelegramText(ctx context.Context, client *http.Client, endpoint, token, chatID, text string) error {
	payload, err := json.Marshal(map[string]any{
		"chat_id":                  chatID,
		"text":                     text,
		"disable_web_page_preview": true,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return errors.New(redactTelegramSecret(err.Error(), token))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return errors.New(redactTelegramSecret(redactURLInError(err), token))
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxTelegramResponseBytes+1))
	if readErr != nil {
		return errors.New(redactTelegramSecret(readErr.Error(), token))
	}
	if len(body) > maxTelegramResponseBytes {
		return fmt.Errorf("Telegram 响应超过 %d 字节上限", maxTelegramResponseBytes)
	}
	var parsed struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	decodeErr := json.Unmarshal(body, &parsed)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		desc := strings.TrimSpace(parsed.Description)
		if desc == "" {
			desc = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return errors.New(redactTelegramSecret(desc, token))
	}
	if decodeErr != nil {
		return fmt.Errorf("Telegram 响应 JSON 解析失败: %s", redactTelegramSecret(decodeErr.Error(), token))
	}
	if !parsed.OK {
		desc := strings.TrimSpace(parsed.Description)
		if desc == "" {
			desc = "Telegram API returned ok=false"
		}
		return errors.New(redactTelegramSecret(desc, token))
	}
	return nil
}

func (a *App) collectKeepaliveAlerts(cfg Config, activity map[string]upstreamWatchActivity, now time.Time) []keepaliveAlertItem {
	alerts := make([]keepaliveAlertItem, 0)
	for _, source := range cfg.Upstream {
		eval := evaluateKeepaliveStatus(source, activity[source.ID], now)
		if eval.Status != "warning" && eval.Status != "today" && eval.Status != "expired" {
			continue
		}
		if eval.IdleDays == nil || eval.RemainingDays == nil {
			continue
		}
		alerts = append(alerts, keepaliveAlertItem{
			ServerID:      source.ID,
			ServerName:    source.Name,
			Status:        eval.Status,
			KeepaliveDays: source.KeepaliveDays,
			IdleDays:      *eval.IdleDays,
			RemainingDays: *eval.RemainingDays,
		})
	}
	return alerts
}

func (a *App) runKeepaliveCheckOnce(ctx context.Context, now time.Time) {
	if a.ActivityStore == nil || ctx.Err() != nil {
		return
	}
	nowBJ := now.In(beijingLocation)
	if nowBJ.Hour() != keepaliveReminderHour {
		return
	}
	today := nowBJ.Format("2006-01-02")

	a.keepaliveScheduler.mu.Lock()
	defer a.keepaliveScheduler.mu.Unlock()
	if ctx.Err() != nil {
		return
	}

	// Hold watchLifecycleMu.RLock across snapshotting config and ensuring
	// baselines so a concurrent upstream deletion cannot have its row recreated.
	a.watchLifecycleMu.RLock()
	if a.lifecyclePending || ctx.Err() != nil {
		a.watchLifecycleMu.RUnlock()
		return
	}
	cfg := a.ConfigStore.Snapshot()
	for _, source := range cfg.Upstream {
		if source.KeepaliveEnabled {
			_ = a.ActivityStore.EnsureBaseline(source.ID, now.UnixMilli())
		}
	}
	activity := a.ActivityStore.snapshot()
	a.watchLifecycleMu.RUnlock()

	targets := normalizeChatIDs(cfg.Keepalive.ChatIDs)
	token := strings.TrimSpace(cfg.Keepalive.BotToken)
	if !cfg.Keepalive.Enabled || token == "" || len(targets) == 0 {
		return
	}
	lastDate, err := a.ActivityStore.LastRemindedDate()
	if err != nil {
		if a.Logger != nil {
			a.Logger.Warnf("Keepalive failed to read reminder state: %v", err)
		}
		return
	}
	if lastDate == today {
		return
	}

	alerts := a.collectKeepaliveAlerts(cfg, activity, now)
	if len(alerts) == 0 {
		return
	}

	delivered, err := a.ActivityStore.DeliveredChatIDs(today)
	if err != nil {
		if a.Logger != nil {
			a.Logger.Warnf("Keepalive failed to read delivered targets: %v", err)
		}
		return
	}
	pending := make([]string, 0, len(targets))
	for _, id := range targets {
		if !delivered[id] {
			pending = append(pending, id)
		}
	}
	if len(pending) == 0 {
		_ = a.ActivityStore.SetLastRemindedDate(today)
		return
	}

	client, err := a.buildTelegramHTTPClient(cfg.Keepalive.ProxyID, cfg.Proxies)
	if err != nil {
		if a.Logger != nil {
			a.Logger.Warnf("Keepalive Telegram client init failed: %s", err.Error())
		}
		return
	}
	endpoint := a.telegramAPIBase() + "/bot" + token + "/sendMessage"
	text := formatKeepaliveMessage(cfg.Server.Name, now, alerts)

	// Persist each target immediately after delivery before sending the next chat
	// so a crash mid-batch never resends to already-delivered recipients.
	sent := 0
	failed := 0
	for _, chatID := range pending {
		if ctx.Err() != nil {
			break
		}
		if sendErr := postTelegramText(ctx, client, endpoint, token, chatID, text); sendErr != nil {
			failed++
			if a.Logger != nil {
				a.Logger.Warnf("Keepalive Telegram send failed for target %s: %s", chatID, redactTelegramSecret(sendErr.Error(), token))
			}
			continue
		}
		sent++
		if err := a.ActivityStore.MarkChatDelivered(today, chatID); err != nil {
			if a.Logger != nil {
				a.Logger.Warnf("Keepalive failed to persist delivery for target %s: %v", chatID, err)
			}
			continue
		}
		delivered[chatID] = true
	}

	allDelivered := true
	for _, id := range targets {
		if !delivered[id] {
			allDelivered = false
			break
		}
	}
	if allDelivered {
		if err := a.ActivityStore.SetLastRemindedDate(today); err != nil && a.Logger != nil {
			a.Logger.Warnf("Keepalive failed to persist reminder date: %v", err)
		}
	}
	if (sent > 0 || failed > 0) && a.Logger != nil {
		a.Logger.Infof("Keepalive reminder round (%d items, %d delivered, %d failed, allDone=%t)", len(alerts), sent, failed, allDelivered)
	}
}
