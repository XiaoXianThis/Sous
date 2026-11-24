package main

import (
	"bufio"
	"context"
	"net"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// scutilProxies parses `scutil --proxy` output: top-level "Key : value"
// lines and the ExceptionsList array.
func scutilProxies(out string) (map[string]string, []string) {
	kv := map[string]string{}
	var exceptions []string
	depth, inExceptions := 0, false
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "}" {
			depth--
			inExceptions = false
			continue
		}
		key, value, ok := strings.Cut(line, " : ")
		if !ok {
			if strings.HasSuffix(line, "{") {
				depth++
			}
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if strings.HasSuffix(value, "{") {
			depth++
			inExceptions = depth == 2 && key == "ExceptionsList"
			continue
		}
		switch {
		case inExceptions:
			exceptions = append(exceptions, value)
		case depth == 1:
			kv[key] = value
		}
	}
	return kv, exceptions
}

func proxyURL(kv map[string]string, prefix, scheme string) string {
	if kv[prefix+"Enable"] != "1" {
		return ""
	}
	host, port := kv[prefix+"Proxy"], kv[prefix+"Port"]
	if host == "" || strings.ContainsAny(host, " /@") {
		return ""
	}
	if n, err := strconv.Atoi(port); err != nil || n <= 0 || n > 65535 {
		return ""
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// noProxyEntry converts a macOS bypass entry into Go's NO_PROXY syntax, or
// returns "" when it has no equivalent.
func noProxyEntry(e string) string {
	e = strings.TrimSpace(e)
	if e == "" || strings.ContainsAny(e, " ,") {
		return ""
	}
	if strings.HasPrefix(e, "*.") {
		return e[1:]
	}
	if strings.Contains(e, "*") {
		return ""
	}
	if ip, bits, ok := strings.Cut(e, "/"); ok {
		parts := strings.Split(ip, ".")
		for len(parts) < 4 {
			parts = append(parts, "0")
		}
		cidr := strings.Join(parts, ".") + "/" + bits
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return ""
		}
		return cidr
	}
	return e
}

// proxyEnv returns env with HTTPS_PROXY, HTTP_PROXY and NO_PROXY derived from
// the system proxy settings. Variables the user already set win; NO_PROXY
// always includes localhost and 127.0.0.1.
func proxyEnv(env []string, scutil string) []string {
	get := func(name string) (string, bool) {
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			if strings.EqualFold(k, name) {
				return v, true
			}
		}
		return "", false
	}
	set := func(name, value string) {
		out := env[:0:0]
		for _, kv := range env {
			k, _, _ := strings.Cut(kv, "=")
			if !strings.EqualFold(k, name) {
				out = append(out, kv)
			}
		}
		env = append(out, name+"="+value)
	}
	kv, exceptions := scutilProxies(scutil)
	https, http := proxyURL(kv, "HTTPS", "http"), proxyURL(kv, "HTTP", "http")
	if socks := proxyURL(kv, "SOCKS", "socks5"); socks != "" {
		if https == "" {
			https = socks
		}
		if http == "" {
			http = socks
		}
	}
	if _, ok := get("HTTPS_PROXY"); !ok && https != "" {
		set("HTTPS_PROXY", https)
	}
	if _, ok := get("HTTP_PROXY"); !ok && http != "" {
		set("HTTP_PROXY", http)
	}
	var list []string
	seen := map[string]bool{}
	add := func(e string) {
		if e != "" && !seen[strings.ToLower(e)] {
			seen[strings.ToLower(e)] = true
			list = append(list, e)
		}
	}
	existing, has := get("NO_PROXY")
	if has {
		for _, e := range strings.Split(existing, ",") {
			add(strings.TrimSpace(e))
		}
	}
	add("localhost")
	add("127.0.0.1")
	add("::1")
	if !has {
		if kv["ExcludeSimpleHostnames"] == "1" {
			add(".local")
		}
		for _, e := range exceptions {
			add(noProxyEntry(e))
		}
	}
	set("NO_PROXY", strings.Join(list, ","))
	return env
}

// systemProxyEnv reads the macOS system proxy; elsewhere only NO_PROXY is ensured.
func systemProxyEnv(env []string) []string {
	out := ""
	if runtime.GOOS == "darwin" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if raw, err := exec.CommandContext(ctx, "/usr/sbin/scutil", "--proxy").Output(); err == nil {
			out = string(raw)
		}
	}
	return proxyEnv(env, out)
}
