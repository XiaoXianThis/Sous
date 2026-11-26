package botchat

import (
	"strings"
	"testing"
)

func TestSplitHelperOutput(t *testing.T) {
	const reason = "Error handling now reports a useful message."
	const raw = "WARN diagnostic\n[2026-11-26 12:34:56] retry\nModel metadata for sous not found"
	if clean, logs := SplitHelperOutput(raw + "\n" + reason); clean != reason || logs != raw {
		t.Fatalf("summary %q, logs %q", clean, logs)
	}
	if clean, logs := SplitHelperOutput(raw); clean != "" || logs != raw {
		t.Fatalf("log-only summary %q, logs %q", clean, logs)
	}
}

func TestOneLine(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"first line", "\n   第一行\t 的字\n第二行", "第一行 的字"},
		{"markdown", "```go\nignore()\n```\n> ### 1. [x] **验证**\t[日志](https://example.test/a(b)) 与 `README.md`\n再说", "验证 日志 与 README.md"},
		{"tilde fence", "~~~~\n不显示\n~~~\n也不显示\n~~~~\n可见", "可见"},
		{"inline code", "```README.md```", "README.md"},
		{"indented code", "    hidden()\n\tignored()\n\n---\n_保留_ file_with_underscores.txt", "保留 file_with_underscores.txt"},
		{"empty", "\n**\n> \n```\n仅代码\n```", ""},
		{"long Chinese", strings.Repeat("好", 61), strings.Repeat("好", 60) + "…"},
		{"emoji boundary", strings.Repeat("字", 59) + "🎉丢", strings.Repeat("字", 59) + "🎉…"},
		{"exact limit", strings.Repeat("字", 59) + "🎉", strings.Repeat("字", 59) + "🎉"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := oneLine(tc.body, 60); got != tc.want {
				t.Fatalf("oneLine = %q, want %q", got, tc.want)
			}
		})
	}
}
