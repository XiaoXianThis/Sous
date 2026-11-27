//go:build !darwin || !arm64 || !cgo

package hub

import (
	"context"
	"net"
	"os"

	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
)

var (
	nativeAgentDeliveryLock func(context.Context, string, string, bool) (func(), error)
	nativeAgentCopyPin      func(context.Context, localrun.AgentCopySpec, bool) (localrun.AgentCopySpec, localrun.AgentCopyBaseline, error)
	nativeAgentHeadFile     func(context.Context, string) (string, error)
	nativeAgentCheckHead    func(context.Context, string, string) error
	nativeAgentQuotaSocket  func() (net.Conn, *os.File, error)
)
