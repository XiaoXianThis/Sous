//go:build cgo

package localrun

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	msb "github.com/superradcompany/microsandbox/sdk/go"
)

// AgentOptions describe the helper of one workstation task.
type AgentOptions struct {
	Goal, Verify string
	// Helper is guestwork.HelperLite or an agent id from guestwork.Agents.
	Helper string
	// Source is the agent's model source (guestwork.SourceSous or
	// SourceAccount); ModelName names the relayed model in agent config;
	// Key is the agent's own key for the account source.
	Source, ModelName, Key string
	Retry                  func() error
	Model                  func(context.Context, guestwork.Request) (*provider.Message, error)
	// HTTP answers a relayed model API request from the helper.
	HTTP func(ctx context.Context, path, body string) (*guestwork.HTTPReply, error)
}

func (a AgentOptions) validate(o Options) error {
	verifyOK := guestwork.Command(a.Verify) || a.Verify == "" && a.Helper != guestwork.HelperLite
	helperOK := a.Helper == guestwork.HelperLite && a.Model != nil || a.Helper != guestwork.HelperLite && guestwork.Helper(a.Helper) && a.HTTP != nil
	sourceOK := a.Source == "" || a.Source == guestwork.SourceSous || a.Source == guestwork.SourceAccount
	keyOK := a.Key == "" || guestwork.ValidKey(a.Key) && a.Source == guestwork.SourceAccount
	if len(a.Goal) == 0 || len(a.Goal) > 12000 || !verifyOK || !helperOK || !sourceOK || !keyOK || len(a.ModelName) > 200 || o.SourceIdentity == "" || o.Timeout < time.Second || o.Timeout > 60*time.Minute {
		return errors.New("自动任务要求完整的项目授权、目标、验收与模型桥")
	}
	return nil
}

type guestSink struct {
	ctx  context.Context
	sink *msb.ExecSink
}

func (s guestSink) Write(p []byte) (int, error) { return s.sink.WriteCtx(s.ctx, p) }

// VerifyAutoAssets is also used by the packager. It neither starts a VM nor
// downloads anything; the helper still rechecks the same pins on each run.
func VerifyAutoAssets(runtime, firmware, archive string) error {
	if err := verifyBinary(runtime, runtimeSHA256); err != nil {
		return fmt.Errorf("msb: %w", err)
	}
	if err := verifyBinary(firmware, firmwareSHA256); err != nil {
		return fmt.Errorf("firmware: %w", err)
	}
	return VerifyHelperArchive(archive)
}
