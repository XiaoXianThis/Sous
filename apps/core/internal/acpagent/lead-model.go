package acpagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

// ProbeTimeout bounds one model check. It is generous so a local model that
// is still loading into memory can answer.
const ProbeTimeout = 60 * time.Second

// ProbeError is a model check or validation failure with a stable code for
// the WebUI: auth, not_found, base_url, timeout, no_tools, network,
// rate_limit or unknown. Message is a Chinese next step for the user.
type ProbeError struct{ Code, Message string }

func (e *ProbeError) Error() string { return e.Message }

// ModelErrorCode lets the Hub reply with the code without importing this
// package.
func (e *ProbeError) ModelErrorCode() string { return e.Code }

// LeadModel reads the desktop profile and returns the model the lead uses,
// a provider for it and the binding identity (the same fingerprint the ACP
// supervisor uses). ok is false when no model has been configured yet.
func (p DesktopProfile) LeadModel() (m Model, prov provider.Provider, identity string, ok bool, err error) {
	return p.model(false)
}

// HelperModel is LeadModel for the helpers. It uses the same provider and
// key; without a separate helper model it returns exactly LeadModel.
func (p DesktopProfile) HelperModel() (m Model, prov provider.Provider, identity string, ok bool, err error) {
	return p.model(true)
}

func (p DesktopProfile) model(helper bool) (Model, provider.Provider, string, bool, error) {
	raw, err := p.read()
	if err != nil {
		return Model{}, nil, "", false, errors.New("无法读取本机主管配置")
	}
	if raw == nil {
		return Model{}, nil, "", false, nil
	}
	m, err := parseModel(bytes.NewReader(raw))
	if err != nil {
		return Model{}, nil, "", false, err
	}
	key, err := p.key(m)
	if err != nil {
		return Model{}, nil, "", false, err
	}
	if helper && m.Helper != "" && m.Helper != m.ID {
		m.ID, m.Helper = m.Helper, ""
	}
	identity, err := fingerprint(m)
	if err != nil {
		return Model{}, nil, "", false, err
	}
	prov, err := newModelProvider(m, key)
	if err != nil {
		return Model{}, nil, "", false, err
	}
	return m, prov, identity, true, nil
}

// newModelProvider builds the provider exactly like the ACP child builds it
// for the managed model: the checked endpoint and the restricted client.
func newModelProvider(m Model, key string) (provider.Provider, error) {
	p, err := provider.New(provider.Config{Kind: m.Kind, Name: "sous-lead", BaseURL: m.BaseURL, APIKey: key, Client: modelClient(m.BaseURL)})
	if err != nil {
		return nil, errors.New("无法初始化主管模型")
	}
	return p, nil
}

const probeTool = "sous_connection_check"

// ProbeModel sends one real streamed request with a trivial tool and asks
// the model to call it. A model that answers in text only cannot be the
// lead (no_tools). Failures are *ProbeError.
func ProbeModel(ctx context.Context, prov provider.Provider, m Model) error {
	if prov == nil {
		return &ProbeError{Code: "unknown", Message: "模型尚未配置。"}
	}
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	req := provider.Request{
		Model:  m.ID,
		Effort: m.Effort,
		System: "This is an automated connection check. Call the " + probeTool + " tool exactly once with {\"ok\": true}. Do not answer in text.",
		Messages: []provider.Message{provider.Text(provider.RoleUser,
			"Call "+probeTool+" now with ok set to true.")},
		Tools: []provider.ToolSpec{{
			Name:        probeTool,
			Description: "Confirms that tool calling works. Call it with ok=true.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}`),
		}},
		MaxTokens: 4096,
	}
	streamed := false
	res, err := prov.Stream(ctx, req, func(d provider.Delta) {
		if d.Text != "" || d.Thinking != "" {
			streamed = true
		}
	})
	if err != nil {
		if ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return probeErr("timeout", m)
		}
		return ClassifyModelError(err, m)
	}
	for _, c := range res.Message.ToolCalls() {
		if c.Name == probeTool {
			return nil
		}
	}
	if !streamed && strings.TrimSpace(res.Message.PlainText()) == "" && len(res.Message.ToolCalls()) == 0 {
		// A 200 answer with no stream at all is usually a web page or
		// another API under the configured path.
		return probeErr("base_url", m)
	}
	return probeErr("no_tools", m)
}

// ClassifyModelError maps a provider or transport error to a *ProbeError.
func ClassifyModelError(err error, m Model) *ProbeError {
	var pe *ProbeError
	if errors.As(err, &pe) {
		return pe
	}
	var api *provider.APIError
	if errors.As(err, &api) {
		body := strings.ToLower(api.Body)
		html := strings.Contains(body, "<html") || strings.Contains(body, "<!doctype")
		modelMissing := !html && (strings.Contains(body, "model_not_found") || strings.Contains(body, "model not found") ||
			strings.Contains(body, "does not exist") || strings.Contains(body, "model not exist") || strings.Contains(body, "no such model") ||
			strings.Contains(body, "invalid model") || strings.Contains(body, "unknown model") || strings.Contains(body, "not_found_error") ||
			(strings.Contains(body, "model") && strings.Contains(body, "not found")))
		switch {
		case api.Status == 401 || api.Status == 403:
			return probeErr("auth", m)
		case api.Status == 429 || api.Status == 402:
			return probeErr("rate_limit", m)
		case api.Status == 404 && modelMissing:
			return probeErr("not_found", m)
		case api.Status == 404 || api.Status == 405 || html:
			return probeErr("base_url", m)
		case api.Status == 400 && strings.Contains(body, "tool") && (strings.Contains(body, "support") || strings.Contains(body, "not allowed")):
			return probeErr("no_tools", m)
		case api.Status/100 == 4 && modelMissing:
			return probeErr("not_found", m)
		case api.Status == 408 || api.Status == 504:
			return probeErr("timeout", m)
		}
		return &ProbeError{Code: "unknown", Message: fmt.Sprintf("模型服务返回 HTTP %d。请检查模型和设置后重试，或稍后再试。", api.Status)}
	}
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return probeErr("timeout", m)
	}
	var dns *net.DNSError
	var op *net.OpError
	var ue *url.Error
	if errors.As(err, &dns) || errors.As(err, &op) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || (errors.As(err, &ue) && ue.Err != nil) {
		return probeErr("network", m)
	}
	return &ProbeError{Code: "unknown", Message: "模型测试没有通过。请检查地址、模型和密钥后重试。"}
}

func probeErr(code string, m Model) *ProbeError {
	local := false
	if u, err := url.Parse(m.BaseURL); err == nil {
		local = loopback(u.Hostname())
	}
	var msg string
	switch code {
	case "auth":
		msg = "密钥无效或没有权限。请到服务商控制台确认密钥后重新粘贴。"
	case "not_found":
		msg = fmt.Sprintf("服务商找不到模型「%s」。请从模型列表里选择，或检查拼写。", clip(m.ID, 80))
	case "base_url":
		msg = "这个地址不是可用的模型接口。请检查地址，特别是末尾是否多写或少写了 /v1。"
	case "timeout":
		if local {
			msg = "60 秒内没有收到回复。本机模型可能还在加载，请稍等一会儿再试。"
		} else {
			msg = "60 秒内没有收到回复。请检查网络或代理设置，稍后再试。"
		}
	case "no_tools":
		msg = "这个模型没有调用测试工具，只能聊天，不能当负责人。请换一个支持工具调用的模型。"
	case "network":
		if local {
			msg = "连不上本机模型。请确认 Ollama 或 LM Studio 已经打开，并检查端口。"
		} else {
			msg = "连不上模型服务。请确认地址正确，并检查网络和代理设置。"
		}
	case "rate_limit":
		msg = "请求太频繁或额度不足。请稍后再试，或到服务商控制台查看余额。"
	default:
		code, msg = "unknown", "模型测试没有通过。请检查地址、模型和密钥后重试。"
	}
	return &ProbeError{Code: code, Message: msg}
}
