//go:build cgo

package hub

import "github.com/XiaoXianThis/Sous/apps/core/internal/localrun"

var (
	nativeAgentDeliveryLock = localrun.LockWorkstationDelivery
	nativeAgentCopyPin      = localrun.ResolveInitialAgentCopyPin
)
