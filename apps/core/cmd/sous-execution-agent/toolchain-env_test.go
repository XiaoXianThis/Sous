package main

import (
	"slices"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

func TestAgentEnvOnlyPrefixesScopedToolchainBins(t *testing.T) {
	a := guestwork.Agent{ACP: []string{"/opt/sous/agents/test/bin/acp"}}
	r := &guestwork.AgentRun{Source: guestwork.SourceSous, Home: t.TempDir()}
	const imagePath = "/opt/sous/agents/test/bin:/usr/local/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin"
	for _, tc := range []struct {
		value string
		want  string
	}{
		{"", imagePath},
		{"/sous/toolchains/go-1.27.4/bin:/sous/toolchains/python-3.12.16/bin", "/sous/toolchains/go-1.27.4/bin:/sous/toolchains/python-3.12.16/bin:" + imagePath},
		{"/tmp/work/bin", ""},
		{"/sous/toolchains/go-1.27.4/bin:", ""},
		{"/sous/toolchains/go-1.27.4/bin:/sous/toolchains/go-1.2.3/bin", ""},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("SOUS_TOOLCHAIN_PATH", tc.value)
			env, err := agentEnv(a, r, "", "")
			if tc.want == "" {
				if err == nil {
					t.Fatal("accepted invalid PATH input")
				}
				return
			}
			if err != nil || !slices.Contains(env, "PATH="+tc.want) || slices.Contains(env, "SOUS_TOOLCHAIN_PATH="+tc.value) {
				t.Fatalf("ACP child environment=%v err=%v", env, err)
			}
		})
	}
}
