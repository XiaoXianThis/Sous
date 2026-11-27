package localrun

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
)

func agentCopyGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@local"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func realTemp(t *testing.T) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func putCopyFile(t *testing.T, dir, rel, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, rel), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func agentCopyTestRepo(t *testing.T) AgentCopySpec {
	t.Helper()
	src := realTemp(t)
	agentCopyGit(t, src, "init", "--initial-branch=main", "-q")
	putCopyFile(t, src, "a.txt", "clean\n")
	putCopyFile(t, src, ".env", "not for the guest\n")
	if err := os.Symlink("a.txt", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	agentCopyGit(t, src, "add", ".")
	agentCopyGit(t, src, "commit", "-qm", "base")
	id, err := IdentifySource(src)
	if err != nil {
		t.Fatal(err)
	}
	return AgentCopySpec{Home: realTemp(t), Project: "proj", Agent: "one", Source: src, SourceIdentity: id, TargetRef: "refs/heads/main", BaseOID: agentCopyGit(t, src, "rev-parse", "HEAD"), Mode: AgentCopyGitWrite}
}

func TestConflictInputChangesWorktreeNotBaseline(t *testing.T) {
	spec := agentCopyTestRepo(t)
	agentCopyGit(t, spec.Source, "switch", "-c", "fixture-source")
	putCopyFile(t, spec.Source, "a.txt", "conflicted input\n")
	agentCopyGit(t, spec.Source, "commit", "-qam", "input")
	source := agentCopyGit(t, spec.Source, "rev-parse", "HEAD")
	tree := agentCopyGit(t, spec.Source, "rev-parse", "HEAD^{tree}")
	agentCopyGit(t, spec.Source, "switch", "main")
	spec.ConflictInputOID = agentCopyGit(t, spec.Source, "commit-tree", tree, "-p", spec.BaseOID, "-p", source, "-m", "seed")
	copy, err := PrepareAgentCopy(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(copy.work, "a.txt")); err != nil || string(got) != "conflicted input\n" {
		t.Fatalf("seeded worktree bytes=%q (%v)", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(copy.base, "files", "a.txt")); err != nil || string(got) != "clean\n" || copy.Baseline().BaseOID != spec.BaseOID {
		t.Fatalf("baseline changed to the seed: %q %+v (%v)", got, copy.Baseline(), err)
	}
	seed, err := copy.Checkpoint(t.Context())
	if err != nil || !slices.Equal(seed.Paths, []string{"a.txt"}) {
		t.Fatalf("seed changes were not recoverable: %+v (%v)", seed, err)
	}
	expected := copy.Baseline()
	spec.ConflictInputOID = ""
	resumed, err := OpenAgentCopy(spec, expected)
	if err != nil {
		t.Fatal(err)
	}
	if next, err := resumed.Checkpoint(t.Context()); err != nil || next.ManifestDigest != seed.ManifestDigest || !slices.Equal(next.Paths, seed.Paths) {
		t.Fatalf("reopen lost seed checkpoint: %+v (%v)", next, err)
	}
}

func TestPrivateCopyPublishesAndReopensProductionULIDs(t *testing.T) {
	s := agentCopyTestRepo(t)
	s.Project, s.Agent = ids.New(), ids.New()
	a, err := PrepareAgentCopy(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	project, agent := "u-"+strings.ToLower(s.Project), "u-"+strings.ToLower(s.Agent)
	want := guestwork.ProjectRoot + "/.sous/" + project + "/" + agent
	if a.spec != s || a.writableGuestPath() != want || !guestwork.IsWritablePrivateCopyPath(want) ||
		a.work != filepath.Join(s.Home, "projects", ".sous", project, agent) ||
		a.receipt != filepath.Join(s.Home, "project-base", ".sous", project, "agents", agent+".json") {
		t.Fatalf("unexpected private copy layout: %+v", a)
	}
	reopened, err := OpenAgentCopy(s, a.Baseline())
	if err != nil || reopened.work != a.work || reopened.Baseline() != a.Baseline() {
		t.Fatalf("could not reopen the exact copy: %v", err)
	}
	lower := s
	lower.Project, lower.Agent = strings.ToLower(s.Project), strings.ToLower(s.Agent)
	legacy, err := agentCopyLayout(lower)
	if err != nil || strings.EqualFold(a.work, legacy.work) || strings.EqualFold(a.receipt, legacy.receipt) {
		t.Fatalf("canonical IDs must not alias legacy lowercase paths: %v", err)
	}
}

func TestAgentCopyPinRefusesDriftBeforePublication(t *testing.T) {
	s := agentCopyTestRepo(t)
	base := s.BaseOID
	s.BaseOID = ""
	p, err := ResolveAgentCopyPin(t.Context(), s)
	if err != nil || len(p.PhysicalKey) != 64 || p.TargetRef != s.TargetRef || p.BaseOID != base || p.ManifestDigest != "" {
		t.Fatalf("unexpected read-only pin: %+v (%v)", p, err)
	}
	if _, err := os.Lstat(filepath.Join(s.Home, "projects")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read-only pin prepared a copy")
	}
	s.PhysicalKey, s.BaseOID = strings.Repeat("0", 64), p.BaseOID
	if _, err := PrepareAgentCopy(t.Context(), s); !errors.Is(err, ErrAgentCopyPinDrift) {
		t.Fatalf("changed physical key was not rejected: %v", err)
	}
	s.PhysicalKey = p.PhysicalKey
	agentCopyGit(t, s.Source, "commit", "--allow-empty", "-qm", "advanced after pin")
	if _, err := PrepareAgentCopy(t.Context(), s); !errors.Is(err, ErrAgentCopyPinDrift) {
		t.Fatalf("advanced target was not rejected: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(s.Home, "projects")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("drift published a copy")
	}
}

func TestInitialAgentCopyPinUsesHostCheckoutAndWriteGrant(t *testing.T) {
	git := agentCopyTestRepo(t)
	plain := realTemp(t)
	plainID, err := IdentifySource(plain)
	if err != nil {
		t.Fatal(err)
	}
	input := AgentCopySpec{Home: git.Home, Project: git.Project, Agent: git.Agent, Source: git.Source, SourceIdentity: git.SourceIdentity}
	for _, tc := range []struct {
		name          string
		input         AgentCopySpec
		writable      bool
		mode          AgentCopyMode
		wantRef, base string
	}{
		{"git-write", input, true, AgentCopyGitWrite, git.TargetRef, git.BaseOID},
		{"git-read", input, false, AgentCopyReadOnly, git.TargetRef, git.BaseOID},
		{"plain-write", AgentCopySpec{Source: plain, SourceIdentity: plainID}, true, AgentCopyPlainWrite, "", ""},
		{"plain-read", AgentCopySpec{Source: plain, SourceIdentity: plainID}, false, AgentCopyReadOnly, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, b, err := ResolveInitialAgentCopyPin(t.Context(), tc.input, tc.writable)
			if err != nil || s.Mode != tc.mode || s.PhysicalKey == "" || s.PhysicalKey != b.PhysicalKey ||
				s.TargetRef != tc.wantRef || b.TargetRef != tc.wantRef || s.BaseOID != tc.base || b.BaseOID != tc.base {
				t.Fatalf("incorrect initial pin: spec=%+v baseline=%+v error=%v", s, b, err)
			}
		})
	}
	if _, _, err := ResolveInitialAgentCopyPin(t.Context(), git, true); err == nil {
		t.Fatal("initial discovery accepted an already pinned spec")
	}
}

func TestAgentCopyRejectsDetachedHeadBeforePinOrPublication(t *testing.T) {
	for _, mode := range []AgentCopyMode{AgentCopyReadOnly, AgentCopyGitWrite} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := t.Context()
			git := agentCopyTestRepo(t)
			git.Mode = mode
			writable := mode == AgentCopyGitWrite
			input := git
			input.TargetRef, input.BaseOID, input.Mode = "", "", ""
			pinned, pin, err := ResolveInitialAgentCopyPin(ctx, input, writable)
			if err != nil || pinned.TargetRef != git.TargetRef || pin.BaseOID != git.BaseOID {
				t.Fatalf("attached checkout pin: %+v %+v %v", pinned, pin, err)
			}
			sentinel := pinned
			sentinel.TargetRef = AgentCopyDetachedTarget
			rejectExplicit := func(s AgentCopySpec) {
				t.Helper()
				if b, err := ResolveAgentCopyPin(ctx, s); !errors.Is(err, ErrAgentDetachedHead) || b != (AgentCopyBaseline{}) {
					t.Fatalf("detached checkout produced a pin: %+v, %v", b, err)
				}
				if _, err := PrepareAgentCopy(ctx, s); !errors.Is(err, ErrAgentDetachedHead) {
					t.Fatalf("detached checkout entered copy publication: %v", err)
				}
			}
			// Reject a supplied sentinel even when the source remains attached.
			rejectExplicit(sentinel)
			agentCopyGit(t, git.Source, "checkout", "--detach", "-q", git.BaseOID)
			if s, b, err := ResolveInitialAgentCopyPin(ctx, input, writable); !errors.Is(err, ErrAgentDetachedHead) || s != (AgentCopySpec{}) || b != (AgentCopyBaseline{}) {
				t.Fatalf("initial discovery produced a detached pin: %+v %+v %v", s, b, err)
			}
			// Neither the sentinel nor the previously admitted branch can hide a
			// detached checkout; the branch and HEAD still point at the same OID.
			rejectExplicit(sentinel)
			rejectExplicit(pinned)
			if err := (AgentCopy{spec: pinned, manifest: agentCopyManifest{Baseline: pin}}).checkSource(ctx); !errors.Is(err, ErrAgentDetachedHead) {
				t.Fatalf("publication recheck accepted a detached checkout: %v", err)
			}
			if entries, err := os.ReadDir(git.Home); err != nil || len(entries) != 0 {
				t.Fatalf("detached rejection left copy state: %v, %v", entries, err)
			}
		})
	}
}

func TestAgentCheckoutHeadRechecksCachedLinkedWorktree(t *testing.T) {
	spec := agentCopyTestRepo(t)
	linked := filepath.Join(realTemp(t), "linked")
	agentCopyGit(t, spec.Source, "worktree", "add", "-b", "linked", linked)
	file, err := AgentCheckoutHeadFile(t.Context(), linked)
	if err != nil || CheckAgentCheckoutHead(t.Context(), linked, file) != nil {
		t.Fatalf("attached linked checkout HEAD: %q (%v)", file, err)
	}
	agentCopyGit(t, linked, "switch", "--detach", spec.BaseOID)
	if err := CheckAgentCheckoutHead(t.Context(), linked, file); !errors.Is(err, ErrAgentDetachedHead) {
		t.Fatalf("cached linked checkout did not detect detachment: %v", err)
	}
	main, err := AgentCheckoutHeadFile(t.Context(), spec.Source)
	if err != nil || main == file || CheckAgentCheckoutHead(t.Context(), spec.Source, main) != nil {
		t.Fatalf("main checkout should remain attached: %q (%v)", main, err)
	}
}

func TestAgentCheckoutHeadRechecksReftable(t *testing.T) {
	dir := realTemp(t)
	out, err := exec.Command("git", "-C", dir, "init", "-q", "-b", "main", "--ref-format=reftable").CombinedOutput()
	if err != nil {
		if strings.Contains(string(out), "unknown option") || strings.Contains(string(out), "invalid ref storage format") {
			return // This Git cannot create this backend. Linked-worktree coverage still runs.
		}
		t.Fatalf("git init reftable: %v %s", err, out)
	}
	agentCopyGit(t, dir, "commit", "--allow-empty", "-qm", "base")
	file, err := AgentCheckoutHeadFile(t.Context(), dir)
	if err != nil || CheckAgentCheckoutHead(t.Context(), dir, file) != nil {
		t.Fatalf("attached reftable checkout: %q (%v)", file, err)
	}
	agentCopyGit(t, dir, "switch", "--detach", "HEAD")
	if err := CheckAgentCheckoutHead(t.Context(), dir, file); !errors.Is(err, ErrAgentDetachedHead) {
		t.Fatalf("cached reftable checkout did not detect detachment: %v", err)
	}
}

func TestAgentCopiesPinGitTreesAndDoNotResyncOnResume(t *testing.T) {
	s := agentCopyTestRepo(t)
	putCopyFile(t, s.Source, "a.txt", "user dirty\n")
	putCopyFile(t, s.Source, "untracked", "not part of the committed tree\n")
	a, err := PrepareAgentCopy(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	s.Agent = "two"
	b, err := PrepareAgentCopy(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	if a.base != b.base || a.work == b.work || a.Baseline() != b.Baseline() {
		t.Fatal("copies do not share only the immutable base")
	}
	putCopyFile(t, a.work, "a.txt", "only agent one\n")
	for _, p := range []string{b.work, filepath.Join(a.base, "files")} {
		data, err := os.ReadFile(filepath.Join(p, "a.txt"))
		if err != nil || string(data) != "clean\n" {
			t.Fatalf("cross-copy write: %q %v", data, err)
		}
	}
	for _, p := range []string{".env", "untracked", ".git", "link"} {
		if _, err := os.Lstat(filepath.Join(a.work, p)); !os.IsNotExist(err) {
			t.Fatalf("private copy imported %s: %v", p, err)
		}
	}
	one, err := a.Checkpoint(t.Context())
	if err != nil || !slices.Equal(one.Paths, []string{"a.txt"}) {
		t.Fatalf("checkpoint: %+v %v", one, err)
	}
	two, err := b.Checkpoint(t.Context())
	if err != nil || len(two.Paths) != 0 {
		t.Fatalf("sibling checkpoint: %+v %v", two, err)
	}
	agentCopyGit(t, s.Source, "commit", "--allow-empty", "-qm", "moved")
	s.Agent = "three"
	if _, err := PrepareAgentCopy(t.Context(), s); err == nil {
		t.Fatal("copied a moved ref under the old OID")
	}
	s.Agent = "one"
	recovered, err := OpenAgentCopy(s, a.Baseline())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := recovered.Checkpoint(t.Context()); err != nil || got.ManifestDigest != one.ManifestDigest {
		t.Fatalf("resumed copy lost its original state: %+v %v", got, err)
	}
}

func TestCollectedReportCarriesItsSourceCheckpoint(t *testing.T) {
	a, err := PrepareAgentCopy(t.Context(), agentCopyTestRepo(t))
	if err != nil {
		t.Fatal(err)
	}
	putCopyFile(t, a.work, "a.txt", "final\n")
	want, err := a.Checkpoint(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	where, got, err := a.CollectReport(t.Context(), realTemp(t), 0, nil)
	if err != nil || where == "" || got.ManifestDigest != want.ManifestDigest || !slices.Equal(got.Paths, []string{"a.txt"}) {
		t.Fatalf("report checkpoint: %q, %+v, %v", where, got, err)
	}
	putCopyFile(t, a.work, "a.txt", "newer\n")
	newer, err := a.Checkpoint(t.Context())
	if err != nil || newer.ManifestDigest == got.ManifestDigest || !slices.Equal(newer.Paths, got.Paths) {
		t.Fatalf("later bytes must not be confused with collected evidence: %+v, %v", newer, err)
	}
}

func TestAgentCopyRejectsSpecialReplacementAndSharedReadOnlyPin(t *testing.T) {
	s := agentCopyTestRepo(t)
	a, err := PrepareAgentCopy(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(a.work, "a.txt")
	if err = os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(filepath.Join(s.Source, "a.txt"), file); err != nil {
		t.Fatal(err)
	}
	if _, _, err = a.CollectReport(t.Context(), realTemp(t), 0, nil); err == nil {
		t.Fatal("symlink replacing a verified baseline was treated as a deletion")
	}
	s.Agent, s.Mode = "readerone", AgentCopyReadOnly
	r, err := PrepareAgentCopy(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	s.Agent = "readertwo"
	r2, err := PrepareAgentCopy(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	if r.readOnly != r2.readOnly {
		t.Fatal("read-only agents do not share the pinned base export")
	}
	st, err := os.Stat(filepath.Join(r.readOnly, "a.txt"))
	if err != nil || st.Mode().Perm()&0o222 != 0 {
		t.Fatalf("writable read-only export: %v, %v", st, err)
	}
}

func TestProjectPhysicalKeyCollapsesLinkedGitWorktrees(t *testing.T) {
	s := agentCopyTestRepo(t)
	a, isGit, err := ProjectPhysicalKey(t.Context(), s.Source, s.SourceIdentity)
	if err != nil || !isGit {
		t.Fatalf("source identity: %s %v", a, err)
	}
	second := filepath.Join(realTemp(t), "linked")
	agentCopyGit(t, s.Source, "worktree", "add", "-q", "-b", "feature", second)
	id, err := IdentifySource(second)
	if err != nil {
		t.Fatal(err)
	}
	b, git, err := ProjectPhysicalKey(t.Context(), second, id)
	if err != nil || !git || a != b {
		t.Fatalf("linked repo identity differs: %s %s %v", a, b, err)
	}
}

func TestCopyRetentionUsesTerminalTimeAndProtectsLiveEvidence(t *testing.T) {
	term := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		age, days                           int
		drained, evidence, delegation, want bool
	}{
		{6, 0, true, false, false, false}, {7, 0, true, false, false, true}, {8, 14, true, false, false, false},
		{10, 0, false, false, false, false}, {10, 0, true, true, false, false}, {10, 0, true, false, true, false},
	} {
		if got := CopyRetentionDue(term.AddDate(0, 0, tc.age), term, tc.days, tc.drained, tc.evidence, tc.delegation); got != tc.want {
			t.Fatalf("retention %+v returned %v", tc, got)
		}
	}
}
