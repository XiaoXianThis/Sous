package autowork

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
)

func TestReviewInputMaterializesCandidateWithoutChangingCheckout(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "candidate"
		if legacy {
			name = "legacy"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, true)
			ctx := t.Context()
			dir, err := filepath.EvalSymlinks(f.dir)
			if err != nil {
				t.Fatal(err)
			}
			f.dir = dir
			home, err := filepath.EvalSymlinks(f.home)
			if err != nil {
				t.Fatal(err)
			}
			f.home = home
			f.s.cfg.Home = home
			const svg = `<svg xmlns="http://www.w3.org/2000/svg"><title>Pelican</title></svg>` + "\n"
			files := map[string][2]string{"pelican.svg": {"", svg}}
			in := ReviewInput{TaskID: "task001", ProjectID: "proj"}
			id, err := localrun.IdentifySource(f.dir)
			if err != nil {
				t.Fatal(err)
			}
			spec := localrun.AgentCopySpec{Home: f.home, Project: "proj", Agent: "reviewer", Source: f.dir, SourceIdentity: id}
			if legacy {
				raw, err := json.Marshal(f.fakeResult(files))
				if err != nil {
					t.Fatal(err)
				}
				in.legacyResult = string(raw)
			} else {
				in.Candidate = gitCandidate(t, f, files).MergeCandidate
			}
			if err := os.WriteFile(filepath.Join(f.dir, "target.txt"), []byte("target-only\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			gitT(t, f.dir, "add", "target.txt")
			gitT(t, f.dir, "commit", "-qm", "advance target")
			pin, _, err := localrun.ResolveInitialAgentCopyPin(ctx, spec, true)
			if err != nil {
				t.Fatal(err)
			}
			in.physical = pin.PhysicalKey
			prospective, err := f.s.PrepareReviewInput(ctx, in, pin)
			if err != nil {
				t.Fatal(err)
			}
			copy, err := localrun.PrepareAgentCopy(ctx, prospective)
			if err != nil || copy.Baseline().BaseOID != prospective.BaseOID {
				t.Fatalf("prepare copy: %v", err)
			}
			root := filepath.Join(f.home, "projects", ".sous", "proj", "reviewer")
			for path, want := range map[string]string{"pelican.svg": svg, "target.txt": "target-only\n"} {
				got, err := os.ReadFile(filepath.Join(root, path))
				if err != nil || digestHex(got) != digestHex([]byte(want)) {
					t.Fatalf("copy of %s differs: %v", path, err)
				}
			}
			if _, err := os.Stat(filepath.Join(f.dir, "pelican.svg")); !errors.Is(err, os.ErrNotExist) || strings.TrimSpace(gitT(t, f.dir, "rev-parse", "HEAD")) != pin.BaseOID {
				t.Fatal("review modified the target checkout")
			}
			if err := os.WriteFile(filepath.Join(f.dir, "pelican.svg"), []byte("conflicting target\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			gitT(t, f.dir, "add", "pelican.svg")
			gitT(t, f.dir, "commit", "-qm", "conflict")
			pin, _, err = localrun.ResolveInitialAgentCopyPin(ctx, spec, true)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.s.PrepareReviewInput(ctx, in, pin); !errors.Is(err, ErrReviewInputUnavailable) {
				t.Fatalf("conflicting review input admitted: %v", err)
			}
		})
	}
}
