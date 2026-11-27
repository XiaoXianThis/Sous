//go:build cgo

package localrun

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	maxToolchainDeclaration = 4096
	maxToolchainDownload    = 256 << 20
)

type toolchainPin struct {
	name, version, url, sha256, archiveRoot, binary string
}

var toolchainPins = []toolchainPin{
	{"go", "1.27.4", "https://go.dev/dl/go1.27.4.linux-arm64.tar.gz", "3392582988a273a87ab5043ee1b2c9c17a2c3c00580bf9326c47a2e0aaaeac92", "go", "bin/go"},
	{"node", "22.12.0", "https://nodejs.org/dist/v22.12.0/node-v22.12.0-linux-arm64.tar.gz", "9e7905fdee722f9650a03ae644b51c4c6effd3b98ac93c588700072ab35c9ddb", "node-v22.12.0-linux-arm64", "bin/node"},
	{"python", "3.12.16", "https://github.com/astral-sh/python-build-standalone/releases/download/20261124/cpython-3.12.16%2B20261124-aarch64-unknown-linux-gnu-install_only_stripped.tar.gz", "518e24b37e356775d82d5609cd9d48e27e211381a39ae416381ba696bf76c25c", "python", "bin/python3.12"},
}

func (p toolchainPin) key() string { return p.name + "-" + p.version }

// parseToolchains accepts only exact pins, one name and version per line.
// The caller supplies the declaration from the immutable input, not the live copy.
func parseToolchains(r io.Reader) ([]toolchainPin, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxToolchainDeclaration+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxToolchainDeclaration {
		return nil, errors.New(".sous/toolchains 过长")
	}
	var pins []toolchainPin
	seen := make(map[string]bool)
	s := bufio.NewScanner(strings.NewReader(string(data)))
	for line := 1; s.Scan(); line++ {
		f := strings.Fields(s.Text())
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if len(f) != 2 || seen[f[0]] {
			return nil, fmt.Errorf(".sous/toolchains 第 %d 行：每种工具只声明一次，格式为名称和版本", line)
		}
		found := false
		for _, p := range toolchainPins {
			if f[0] == p.name && f[1] == p.version {
				pins = append(pins, p)
				seen[p.name], found = true, true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf(".sous/toolchains 第 %d 行：不支持的工具链或版本", line)
		}
	}
	return pins, s.Err()
}

type toolchainDownload func(context.Context, string) (io.ReadCloser, error)

func downloadToolchain(ctx context.Context, url string) (io.ReadCloser, error) {
	client := &http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || len(via) >= 5 {
			return errors.New("工具链下载重定向无效")
		}
		return nil
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK || res.ContentLength > maxToolchainDownload {
		res.Body.Close()
		return nil, fmt.Errorf("工具链下载失败：HTTP %d，长度 %d", res.StatusCode, res.ContentLength)
	}
	return res.Body, nil
}
