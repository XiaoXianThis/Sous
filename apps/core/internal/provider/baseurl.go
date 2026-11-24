package provider

import (
	"net"
	"net/url"
	"strings"
)

// NormalizeBaseURL fixes the usual mistakes in a pasted endpoint for kind:
// a missing scheme, trailing slashes, a full operation path such as
// /chat/completions, a doubled /v1, a missing /v1 on an OpenAI-compatible
// host, or a /v1 that the Anthropic adapter adds itself. It does not
// validate the result; callers still apply their own endpoint rules.
func NormalizeBaseURL(kind, raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		host := s
		if i := strings.IndexAny(host, "/?#"); i >= 0 {
			host = host[:i]
		}
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.Trim(host, "[]")
		if strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback() {
			s = "http://" + s
		} else {
			s = "https://" + s
		}
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(s, "#") {
		return strings.TrimRight(s, "/")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	p := strings.TrimRight(u.Path, "/")
	lower := strings.ToLower(p)
	for _, suffix := range []string{"/chat/completions", "/completions", "/responses", "/messages", "/models"} {
		if strings.HasSuffix(lower, suffix) {
			p, lower = p[:len(p)-len(suffix)], lower[:len(lower)-len(suffix)]
			break
		}
	}
	for strings.HasSuffix(lower, "/v1/v1") {
		p, lower = p[:len(p)-3], lower[:len(lower)-3]
	}
	p = strings.TrimRight(p, "/")
	lower = strings.ToLower(p)
	switch kind {
	case "anthropic-messages":
		if strings.HasSuffix(lower, "/v1") {
			p = p[:len(p)-3]
		}
	case "openai-chat", "openai-responses":
		if p == "" {
			p = "/v1"
		}
	}
	u.Path, u.RawPath = p, ""
	return strings.TrimRight(u.String(), "/")
}

// AlternateBaseURL is the other plausible form of an OpenAI-compatible base
// (with or without a trailing /v1), tried once after a 404. Anthropic bases
// have a single form, so it returns "".
func AlternateBaseURL(kind, base string) string {
	if kind != "openai-chat" && kind != "openai-responses" {
		return ""
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return ""
	}
	p := strings.TrimRight(u.Path, "/")
	if strings.HasSuffix(strings.ToLower(p), "/v1") {
		p = p[:len(p)-3]
	} else {
		p += "/v1"
	}
	u.Path, u.RawPath = p, ""
	return strings.TrimRight(u.String(), "/")
}
