package acpagent

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

var _ hub.LocalModelCatalog = DesktopProfile{}

// efforts keeps the levels a provider documents, in provider.Efforts order.
func efforts(levels ...string) []string {
	out := []string{}
	for _, e := range provider.Efforts {
		if slices.Contains(levels, e) {
			out = append(out, e)
		}
	}
	return out
}

// modelPresets are the provider cards of the first-run picker. Base URLs are
// the providers' documented endpoints; recommended ids only order the list
// (ids the provider doesn't return are ignored). Update them with releases.
var modelPresets = []hub.ModelPreset{
	// https://platform.openai.com/docs/api-reference/responses
	{ID: "openai", Name: "OpenAI", Protocol: "openai-responses", BaseURL: "https://api.openai.com/v1", KeyURL: "https://platform.openai.com/api-keys", NeedsKey: true,
		Recommended: []string{"gpt-5.1", "gpt-5", "gpt-5-mini", "gpt-4.1"}, Efforts: efforts("low", "medium", "high")},
	// https://docs.anthropic.com/en/api/messages (the adapter adds /v1/messages)
	{ID: "anthropic", Name: "Anthropic", Protocol: "anthropic-messages", BaseURL: "https://api.anthropic.com", KeyURL: "https://console.anthropic.com/settings/keys", NeedsKey: true,
		Recommended: []string{"claude-sonnet-4-5-20250929", "claude-opus-4-5-20251101", "claude-opus-4-1-20250805", "claude-haiku-4-5-20251001"}, Efforts: efforts("low", "medium", "high")},
	// https://ai.google.dev/gemini-api/docs/openai
	{ID: "gemini", Name: "Google Gemini", Protocol: "openai-chat", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", KeyURL: "https://aistudio.google.com/apikey", NeedsKey: true,
		Recommended: []string{"gemini-2.5-pro", "gemini-2.5-flash"}, Efforts: efforts("low", "medium", "high")},
	// https://api-docs.deepseek.com/
	{ID: "deepseek", Name: "DeepSeek", Protocol: "openai-chat", BaseURL: "https://api.deepseek.com/v1", KeyURL: "https://platform.deepseek.com/api_keys", NeedsKey: true,
		Recommended: []string{"deepseek-chat", "deepseek-reasoner"}, Efforts: efforts()},
	// https://platform.moonshot.cn/docs/api/chat
	{ID: "moonshot", Name: "Kimi（月之暗面）", Protocol: "openai-chat", BaseURL: "https://api.moonshot.cn/v1", KeyURL: "https://platform.moonshot.cn/console/api-keys", NeedsKey: true,
		Recommended: []string{"kimi-k2-thinking", "kimi-k2-0905-preview", "kimi-k2-turbo-preview"}, Efforts: efforts()},
	// https://help.aliyun.com/zh/model-studio/compatibility-of-openai-with-dashscope
	{ID: "dashscope", Name: "通义千问（百炼）", Protocol: "openai-chat", BaseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1", KeyURL: "https://bailian.console.aliyun.com/", NeedsKey: true,
		Recommended: []string{"qwen3-max", "qwen-plus", "qwen3-coder-plus"}, Efforts: efforts()},
	// https://docs.bigmodel.cn/ (OpenAI-compatible under /api/paas/v4)
	{ID: "zhipu", Name: "智谱 GLM", Protocol: "openai-chat", BaseURL: "https://open.bigmodel.cn/api/paas/v4", KeyURL: "https://bigmodel.cn/usercenter/proj-mgmt/apikeys", NeedsKey: true,
		Recommended: []string{"glm-4.6", "glm-4.5", "glm-4.5-air"}, Efforts: efforts()},
	// https://www.volcengine.com/docs/82379 (Ark OpenAI-compatible under /api/v3)
	{ID: "volcengine", Name: "豆包（火山方舟）", Protocol: "openai-chat", BaseURL: "https://ark.cn-beijing.volces.com/api/v3", KeyURL: "https://console.volcengine.com/ark/region:ark+cn-beijing/apiKey", NeedsKey: true,
		Recommended: []string{"doubao-seed-1-6-250615", "doubao-seed-1-6-thinking-250715"}, Efforts: efforts()},
	// https://docs.siliconflow.cn/
	{ID: "siliconflow", Name: "SiliconFlow", Protocol: "openai-chat", BaseURL: "https://api.siliconflow.cn/v1", KeyURL: "https://cloud.siliconflow.cn/account/ak", NeedsKey: true,
		Recommended: []string{"deepseek-ai/DeepSeek-V3.2-Exp", "moonshotai/Kimi-K2-Instruct-0905", "zai-org/GLM-4.6", "Qwen/Qwen3-235B-A22B-Instruct-2507"}, Efforts: efforts()},
	// https://openrouter.ai/docs/api-reference/overview
	{ID: "openrouter", Name: "OpenRouter", Protocol: "openai-chat", BaseURL: "https://openrouter.ai/api/v1", KeyURL: "https://openrouter.ai/keys", NeedsKey: true,
		Recommended: []string{"anthropic/claude-sonnet-4.5", "openai/gpt-5", "google/gemini-2.5-pro", "deepseek/deepseek-chat-v3.1"}, Efforts: efforts("low", "medium", "high")},
	// https://github.com/ollama/ollama/blob/main/docs/openai.md
	{ID: "ollama", Name: "Ollama", Protocol: "openai-chat", BaseURL: "http://127.0.0.1:11434/v1", Local: true,
		Recommended: []string{"qwen3:8b", "qwen2.5-coder:7b", "llama3.1:8b"}, Efforts: efforts()},
	// https://lmstudio.ai/docs/app/api/endpoints/openai
	{ID: "lmstudio", Name: "LM Studio", Protocol: "openai-chat", BaseURL: "http://127.0.0.1:1234/v1", Local: true, Efforts: efforts()},
	{ID: "custom", Name: "自定义", Protocol: "openai-chat", Efforts: efforts()},
}

func (DesktopProfile) ModelPresets() []hub.ModelPreset {
	out := make([]hub.ModelPreset, len(modelPresets))
	for i, p := range modelPresets {
		p.Recommended = append([]string{}, p.Recommended...)
		p.Efforts = append([]string{}, p.Efforts...)
		out[i] = p
	}
	return out
}

type localServer struct{ id, name, base string }

// localServers are probed by LocalModelServers; tests replace them.
var localServers = []localServer{
	{"ollama", "Ollama", "http://127.0.0.1:11434/v1"},
	{"lmstudio", "LM Studio", "http://127.0.0.1:1234/v1"},
}

const localProbeTimeout = 1500 * time.Millisecond

// LocalModelServers lists the model servers answering on this machine and
// their downloaded models. Servers that don't answer quickly are left out.
func (DesktopProfile) LocalModelServers(ctx context.Context) []hub.LocalModelServer {
	ctx, cancel := context.WithTimeout(ctx, localProbeTimeout)
	defer cancel()
	found := make([]*hub.LocalModelServer, len(localServers))
	var wg sync.WaitGroup
	for i, s := range localServers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			list, err := provider.ListModels(ctx, provider.Config{Kind: "openai-chat", BaseURL: s.base, Client: modelClient(s.base)})
			if err == nil {
				found[i] = &hub.LocalModelServer{ID: s.id, Name: s.name, BaseURL: s.base, Models: cleanModelIDs(list)}
			}
		}()
	}
	wg.Wait()
	out := []hub.LocalModelServer{}
	for _, s := range found {
		if s != nil {
			out = append(out, *s)
		}
	}
	return out
}

const listTimeout = 20 * time.Second

// ListModels asks the provider for its models. Without a key in the request
// the saved key is used only when the address is the saved one. After a
// 404 the other /v1 form is tried once and returned as the working address.
func (p DesktopProfile) ListModels(ctx context.Context, in hub.ModelListInput) ([]string, string, error) {
	kind := in.Protocol
	if !slices.Contains([]string{"openai-chat", "openai-responses", "anthropic-messages"}, kind) {
		return nil, "", errors.New("请选择受支持的接口类型")
	}
	m, err := endpointModel(kind, in.BaseURL, in.AllowInsecureLAN)
	if err != nil {
		return nil, "", err
	}
	key := strings.TrimSpace(in.APIKey)
	if !validateAPIKey(in.APIKey) {
		return nil, "", errors.New("API 密钥格式无效")
	}
	if key == "" {
		key = p.savedKeyFor(m.BaseURL)
	}
	list, err := listOnce(ctx, m, key)
	if err == nil {
		return list, "", nil
	}
	var pe *ProbeError
	if errors.As(err, &pe) && pe.Code == "base_url" {
		if alt := provider.AlternateBaseURL(kind, m.BaseURL); alt != "" {
			am := m
			am.BaseURL = alt
			if _, verr := validateModel(am); verr == nil {
				if list, aerr := listOnce(ctx, am, key); aerr == nil {
					return list, alt, nil
				}
			}
		}
	}
	return nil, "", err
}

// endpointModel normalizes and checks a pasted address for kind.
func endpointModel(kind, raw string, allowLAN bool) (Model, error) {
	m := Model{Kind: kind, ID: "list", BaseURL: provider.NormalizeBaseURL(kind, raw)}
	if strings.HasPrefix(m.BaseURL, "http://") && allowLAN {
		m.AllowLAN = true
	}
	return validateModel(m)
}

// savedKeyFor returns the saved key when base is the saved address.
func (p DesktopProfile) savedKeyFor(base string) string {
	raw, err := p.read()
	if err != nil || raw == nil {
		return ""
	}
	old, err := parseModel(bytes.NewReader(raw))
	if err != nil || provider.NormalizeBaseURL(old.Kind, old.BaseURL) != base {
		return ""
	}
	key, err := p.key(old)
	if err != nil {
		return ""
	}
	return key
}

func listOnce(ctx context.Context, m Model, key string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	list, err := provider.ListModels(ctx, provider.Config{Kind: m.Kind, BaseURL: m.BaseURL, APIKey: key, Client: modelClient(m.BaseURL)})
	if err != nil {
		if ctx.Err() != nil {
			return nil, probeErr("timeout", m)
		}
		var api *provider.APIError
		if !errors.As(err, &api) && strings.Contains(err.Error(), "unexpected answer") {
			return nil, probeErr("base_url", m) // a web page, not a model API
		}
		pe := ClassifyModelError(err, m)
		if pe.Code == "not_found" {
			// Listing names no model; a missing route means a wrong address.
			pe = probeErr("base_url", m)
		}
		return nil, pe
	}
	return cleanModelIDs(list), nil
}

// cleanModelIDs drops the "models/" prefix some gateways (Gemini) return,
// and duplicates, keeping the provider's order.
func cleanModelIDs(list []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, id := range list {
		id = strings.TrimPrefix(strings.TrimSpace(id), "models/")
		if id != "" && validModelID(id) && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
