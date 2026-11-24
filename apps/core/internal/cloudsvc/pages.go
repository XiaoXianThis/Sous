package cloudsvc

import (
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
)

// The browser pages are server-rendered forms: no script, so the strict CSP
// in ServeHTTP holds, and nothing here needs a front-end build.
type pageData struct {
	Next, Email, Error, Notice, CSRF string
	GitHub                           bool
	Code, DeviceName, Done           string
	Used, Limit                      int64
	Resets                           string
	Devices                          []deviceRow
}

func urlQuery(s string) string { return url.QueryEscape(s) }

const layout = `{{define "top"}}<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Sous 云</title><link rel="stylesheet" href="/static/cloud.css"></head><body><main><h1>Sous 云</h1>
{{if .Error}}<p class="error" role="alert">{{.Error}}</p>{{end}}{{end}}
{{define "bottom"}}</main></body></html>{{end}}`

var pages = template.Must(template.New("pages").Parse(layout + `
{{define "login"}}{{template "top" .}}
<p>输入邮箱，我们会发一个 6 位验证码。第一次登录会自动创建账号。</p>
<form method="post" action="/login/code">
<input type="hidden" name="next" value="{{.Next}}">
<label>邮箱<input type="email" name="email" value="{{.Email}}" required autocomplete="email" autofocus></label>
<button type="submit">发送验证码</button>
</form>
{{if .GitHub}}<p><a class="button ghost" href="/auth/github?next={{.Next}}">用 GitHub 登录</a></p>{{end}}
{{template "bottom" .}}{{end}}

{{define "verify"}}{{template "top" .}}
<p>验证码已发送到 <strong>{{.Email}}</strong>，10 分钟内有效。</p>
<form method="post" action="/login/verify">
<input type="hidden" name="next" value="{{.Next}}"><input type="hidden" name="email" value="{{.Email}}">
<label>验证码<input name="code" inputmode="numeric" pattern="[0-9]{6}" maxlength="6" required autocomplete="one-time-code" autofocus></label>
<button type="submit">登录</button>
</form>
<p><a href="/login?next={{.Next}}">换一个邮箱或重新发送</a></p>
{{template "bottom" .}}{{end}}

{{define "device"}}{{template "top" .}}
{{if eq .Done "approve"}}<p class="ok">已确认。回到 Sous 桌面端，几秒内就会完成登录。</p>
{{else if eq .Done "deny"}}<p>已拒绝这次登录。</p>
{{else}}
<p>你正以 <strong>{{.Email}}</strong> 登录。请核对 Sous 桌面端显示的登录码，一致才确认。</p>
{{if .DeviceName}}<p>设备：<strong>{{.DeviceName}}</strong></p>{{end}}
<form method="post" action="/device">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label>登录码<input name="user_code" value="{{.Code}}" required autocomplete="off" placeholder="XXXX-XXXX"></label>
<div class="row"><button type="submit" name="action" value="approve">确认登录</button>
<button type="submit" name="action" value="deny" class="ghost">拒绝</button></div>
</form>{{end}}
<p><a href="/account">账号与设备</a></p>
{{template "bottom" .}}{{end}}

{{define "account"}}{{template "top" .}}
{{if eq .Notice "revoked"}}<p class="ok">已退出该设备，它的收件地址和暂存内容也已删除。</p>{{end}}
<p>账号：<strong>{{.Email}}</strong></p>
<section><h2>本周额度</h2><p>已用 {{.Used}} / {{.Limit}} tokens，{{.Resets}}（北京时间）重置。</p></section>
<section><h2>设备</h2>
{{if not .Devices}}<p>还没有设备。在 Sous 桌面端「设置 → 账号与设备」里登录 Sous 云。</p>{{end}}
<ul class="devices">{{range .Devices}}<li><div><strong>{{.Name}}</strong><small>登录于 {{.Created}} · 最近使用 {{.Seen}} · {{.Hubs}} 个收件地址 · {{.PendingItems}} 条待取</small></div>
<form method="post" action="/account/devices/{{.ID}}/revoke"><input type="hidden" name="csrf" value="{{$.CSRF}}"><button type="submit" class="ghost">退出</button></form></li>{{end}}</ul>
</section>
<section><h2>删除账号</h2><p>删除账号会立即清除设备、用量记录、收件地址和所有暂存内容，不能恢复。</p>
<form method="post" action="/account/delete"><input type="hidden" name="csrf" value="{{.CSRF}}">
<label>输入你的邮箱确认<input name="confirm" autocomplete="off" required></label><button type="submit" class="danger">删除账号和全部数据</button></form></section>
<form method="post" action="/logout"><input type="hidden" name="csrf" value="{{.CSRF}}"><button type="submit" class="ghost">退出登录</button></form>
{{template "bottom" .}}{{end}}

{{define "deleted"}}{{template "top" .}}<p>账号和全部数据已删除。</p><p><a href="/login">重新登录</a></p>{{template "bottom" .}}{{end}}
`))

func (s *Server) render(w http.ResponseWriter, status int, name string, data pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := pages.ExecuteTemplate(w, name, data); err != nil {
		slog.Warn("cloud: render", "page", name, "error", err)
	}
}

const pageCSS = `:root{color-scheme:light dark;font-family:-apple-system,BlinkMacSystemFont,"PingFang SC","Microsoft YaHei",sans-serif;--ink:#1d1d1f;--muted:#6e6e73;--line:#d2d2d7;--accent:#0a84ff;--bg:#f5f5f7;--panel:#fff}
@media (prefers-color-scheme:dark){:root{--ink:#f5f5f7;--muted:#a1a1a6;--line:#3a3a3c;--bg:#1c1c1e;--panel:#2c2c2e}}
body{margin:0;background:var(--bg);color:var(--ink)}main{max-width:520px;margin:48px auto;padding:24px;background:var(--panel);border-radius:16px}
h1{font-size:22px;margin:0 0 16px}h2{font-size:15px;margin:20px 0 8px}p{line-height:1.6}
label{display:grid;gap:6px;font-size:14px;margin:12px 0}input{font-size:16px;padding:10px 12px;border:1px solid var(--line);border-radius:9px;background:transparent;color:inherit}
button,.button{display:inline-block;font-size:15px;padding:10px 16px;border-radius:10px;border:0;background:var(--accent);color:#fff;text-decoration:none;cursor:pointer}
.ghost{background:transparent;color:var(--ink);border:1px solid var(--line)}.danger{background:#c62828}.row{display:flex;gap:8px}
.error{color:#c62828}.ok{color:#2e7d32}a{color:var(--accent)}small{display:block;color:var(--muted);font-size:12.5px}
.devices{list-style:none;padding:0}.devices li{display:flex;justify-content:space-between;align-items:center;gap:12px;padding:10px 0;border-bottom:1px solid var(--line)}`
