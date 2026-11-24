package provider

import "testing"

func TestNormalizeBaseURL(t *testing.T) {
	for _, c := range []struct{ kind, in, want string }{
		{"openai-chat", "https://api.deepseek.com", "https://api.deepseek.com/v1"},
		{"openai-chat", "https://api.deepseek.com/v1/", "https://api.deepseek.com/v1"},
		{"openai-chat", " https://api.deepseek.com/v1/chat/completions ", "https://api.deepseek.com/v1"},
		{"openai-chat", "https://api.example.com/v1/v1", "https://api.example.com/v1"},
		{"openai-responses", "https://api.openai.com/v1/responses", "https://api.openai.com/v1"},
		{"openai-chat", "https://open.bigmodel.cn/api/paas/v4/", "https://open.bigmodel.cn/api/paas/v4"},
		{"openai-chat", "https://generativelanguage.googleapis.com/v1beta/openai/", "https://generativelanguage.googleapis.com/v1beta/openai"},
		{"openai-chat", "127.0.0.1:11434", "http://127.0.0.1:11434/v1"},
		{"openai-chat", "api.siliconflow.cn/v1", "https://api.siliconflow.cn/v1"},
		{"anthropic-messages", "https://api.anthropic.com/v1", "https://api.anthropic.com"},
		{"anthropic-messages", "https://api.anthropic.com/v1/messages", "https://api.anthropic.com"},
		{"anthropic-messages", "https://api.anthropic.com//", "https://api.anthropic.com"},
		{"openai-chat", "", ""},
	} {
		if got := NormalizeBaseURL(c.kind, c.in); got != c.want {
			t.Errorf("NormalizeBaseURL(%s, %q) = %q, want %q", c.kind, c.in, got, c.want)
		}
	}
	if got := AlternateBaseURL("openai-chat", "https://x.test/api/v1"); got != "https://x.test/api" {
		t.Errorf("alternate without /v1: %q", got)
	}
	if got := AlternateBaseURL("openai-chat", "https://x.test/api"); got != "https://x.test/api/v1" {
		t.Errorf("alternate with /v1: %q", got)
	}
	if got := AlternateBaseURL("anthropic-messages", "https://api.anthropic.com"); got != "" {
		t.Errorf("anthropic has one form: %q", got)
	}
}
