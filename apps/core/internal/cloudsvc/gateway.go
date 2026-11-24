package cloudsvc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

// Quota weeks start on Monday 00:00 Beijing time.
var beijing = time.FixedZone("CST", 8*3600)

func weekStart(t time.Time) time.Time {
	t = t.In(beijing)
	day := (int(t.Weekday()) + 6) % 7 // Monday = 0
	y, m, d := t.Date()
	return time.Date(y, m, d-day, 0, 0, 0, 0, beijing)
}

func weekEnd(t time.Time) time.Time { return weekStart(t).AddDate(0, 0, 7) }

func (s *Server) usedThisWeek(ctx context.Context, accountID string) (int64, error) {
	var used int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(tokens), 0) FROM usage_weeks WHERE account_id = ? AND week = ?`, accountID, weekStart(nowFunc()).Unix()).Scan(&used)
	return used, err
}

func (s *Server) meter(ctx context.Context, d deviceIdentity, model, path string, status int, u provider.Usage) error {
	tokens := int64(u.InputTokens + u.OutputTokens)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO usage_events(account_id, device_id, at, model, path, status, input_tokens, output_tokens) VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		d.Account.ID, d.DeviceID, now(), model, path, status, u.InputTokens, u.OutputTokens); err != nil {
		return err
	}
	if tokens > 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO usage_weeks(account_id, week, tokens) VALUES(?, ?, ?)
			ON CONFLICT(account_id, week) DO UPDATE SET tokens = tokens + excluded.tokens`, d.Account.ID, weekStart(nowFunc()).Unix(), tokens); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Server) pick(model string) (gatewayModel, bool) {
	if len(s.models) == 0 {
		return gatewayModel{}, false
	}
	for _, m := range s.models {
		if m.route.ID == model {
			return m, true
		}
	}
	return s.models[0], true
}

func (s *Server) listModels(w http.ResponseWriter, r *http.Request, _ deviceIdentity) {
	data := []map[string]any{}
	for _, m := range s.models {
		data = append(data, map[string]any{"id": m.route.ID, "object": "model", "owned_by": "sous"})
	}
	reply(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// gateway answers /v1/chat/completions and /v1/responses for a device,
// within the account's weekly quota, through the operator's upstream.
func (s *Server) gateway(w http.ResponseWriter, r *http.Request, d deviceIdentity) {
	if !s.lim.allow("gw:"+d.DeviceID, s.cfg.Quota.RequestsPerMin, time.Minute) {
		w.Header().Set("Retry-After", "30")
		fail(w, http.StatusTooManyRequests, "rate_limited", "请求太频繁，请稍后再试（Sous 云每台设备每分钟最多 "+fmt.Sprint(s.cfg.Quota.RequestsPerMin)+" 次请求）。")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		fail(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "请求太大")
		return
	}
	var head struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &head)
	m, ok := s.pick(head.Model)
	if !ok {
		fail(w, http.StatusServiceUnavailable, "no_model", "Sous 云暂未开放模型服务，请稍后再试或改用自己的模型密钥。")
		return
	}
	used, err := s.usedThisWeek(r.Context(), d.Account.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "server_error", "Sous 云暂时不可用")
		return
	}
	limit := s.cfg.Quota.FreeWeeklyTokens
	if limit >= 0 && used >= limit {
		resets := weekEnd(nowFunc()).In(beijing).Format("1 月 2 日 15:04")
		fail(w, http.StatusPaymentRequired, "quota_exhausted", fmt.Sprintf("本周的 Sous 云免费额度（%d tokens）已用完，将于 %s（北京时间）重置。也可以在「设置 → 模型」里改用自己的模型密钥。", limit, resets))
		return
	}
	lim := provider.ServeLimits{MaxTokens: s.cfg.Quota.MaxOutputTokens}
	if limit >= 0 && limit-used < int64(lim.MaxTokens) {
		lim.MaxTokens = int(limit - used)
	}
	out := provider.ServeHTTPBody(r.Context(), m.prov, m.route.Model, m.route.Effort, r.URL.Path, body, lim)
	if err := s.meter(context.WithoutCancel(r.Context()), d, m.route.ID, r.URL.Path, out.Status, out.Usage); err != nil {
		slog.Warn("cloud: metering failed", "error", err)
	}
	if out.Status == http.StatusTooManyRequests {
		// The upstream itself limited us; say so plainly.
		fail(w, http.StatusTooManyRequests, "upstream_rate_limited", "Sous 云的模型服务正忙，请稍后再试。")
		return
	}
	w.Header().Set("Content-Type", out.ContentType)
	w.WriteHeader(out.Status)
	_, _ = w.Write(out.Body)
}
