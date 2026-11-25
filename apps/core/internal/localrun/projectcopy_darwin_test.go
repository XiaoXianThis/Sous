package localrun

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestProjectCopySyncAndCollect(t *testing.T) {
	ctx := context.Background()
	src, _ := filepath.EvalSymlinks(t.TempDir())
	home, _ := filepath.EvalSymlinks(t.TempDir())
	write(t, filepath.Join(src, "main.go"), "package main\n")
	write(t, filepath.Join(src, "lib/a.go"), "a\n")
	write(t, filepath.Join(src, "gone.txt"), "old\n")
	write(t, filepath.Join(src, ".env"), "SECRET=1\n")
	write(t, filepath.Join(src, "node_modules/x/i.js"), "dep\n")
	write(t, filepath.Join(src, "secret.pem"), "key\n")
	if err := os.Symlink("/etc/passwd", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	c := CopyFor(home, "p1", src)
	res, err := c.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Files != 3 || !slices.Equal(res.Paths, []string{"gone.txt", "lib", "lib/a.go", "main.go"}) {
		t.Fatalf("synced %+v", res)
	}
	for _, p := range []string{".env", "node_modules", "secret.pem", "link"} {
		if _, err := os.Lstat(filepath.Join(c.Work, p)); err == nil {
			t.Fatalf("%s was copied", p)
		}
	}
	// A second sync with nothing changed writes nothing.
	if res, err = c.Sync(ctx); err != nil || len(res.Paths) != 0 {
		t.Fatalf("resync %+v %v", res, err)
	}

	// The Guest edits, adds, deletes, leaves a cache, a link and a dir in place of a file.
	write(t, filepath.Join(c.Work, "main.go"), "package main // fixed\n")
	write(t, filepath.Join(c.Work, "new.go"), "new\n")
	os.Remove(filepath.Join(c.Work, "gone.txt"))
	write(t, filepath.Join(c.Work, "node_modules/y/j.js"), "cache\n")
	os.Symlink("/etc/hosts", filepath.Join(c.Work, "evil"))
	before, after, err := c.Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(after.files["main.go"]) != "package main // fixed\n" || string(before.files["main.go"]) != "package main\n" {
		t.Fatalf("main.go %q -> %q", before.files["main.go"], after.files["main.go"])
	}
	if _, ok := after.files["new.go"]; !ok {
		t.Fatal("new file missing")
	}
	if _, ok := before.files["gone.txt"]; !ok {
		t.Fatal("removal missing")
	}
	if len(after.files) != 2 || len(before.files) != 2 {
		t.Fatalf("changes before=%v after=%v", keys(before.files), keys(after.files))
	}

	// The next task starts from the host's state; the cache stays.
	write(t, filepath.Join(src, "lib/a.go"), "a2\n")
	os.MkdirAll(filepath.Join(c.Work, "lib"), 0o700)
	os.Remove(filepath.Join(c.Work, "lib/a.go"))
	os.Symlink("/etc", filepath.Join(c.Work, "lib/a.go")) // a link where a file belongs
	if _, err = c.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(c.Work, "main.go")); string(b) != "package main\n" {
		t.Fatalf("work copy not reset: %q", b)
	}
	if st, err := os.Lstat(filepath.Join(c.Work, "lib/a.go")); err != nil || !st.Mode().IsRegular() {
		t.Fatalf("link not replaced: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(c.Work, "node_modules/y/j.js")); string(b) != "cache\n" {
		t.Fatal("cache lost")
	}
	if b, _ := os.ReadFile("/etc/passwd"); len(b) == 0 {
		t.Fatal("host file damaged")
	}
	if before, after, err = c.Collect(ctx); err != nil || len(before.files)+len(after.files) != 0 {
		t.Fatalf("fresh copy shows changes: %v %v %v", keys(before.files), keys(after.files), err)
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
