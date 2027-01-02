package daemon

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// buildReadOnlyModuleTree lays out a subtree shaped like Go's module cache:
// directories 0555 and files 0444, which os.RemoveAll cannot delete as a
// non-root owner.
func buildReadOnlyModuleTree(t *testing.T, root string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	mod := filepath.Join(root, "gopath", "pkg", "mod", "example.com", "lib@v1.0.0")
	if err := os.MkdirAll(filepath.Join(mod, "internal", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"go.mod", "lib.go", filepath.Join("internal", "sub", "x.go")} {
		if err := os.WriteFile(filepath.Join(mod, f), []byte("package x\n"), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	// An unreadable directory must be recovered too, not only read-only ones.
	if err := os.Mkdir(filepath.Join(mod, "locked"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mod, "locked", "y.go"), nil, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(mod, "locked"), 0o111); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{filepath.Join(mod, "internal", "sub"), filepath.Join(mod, "internal"), mod} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { makeTreeWritable(root) })
}

func makeTreeWritable(root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && d.Type()&fs.ModeSymlink == 0 {
			_ = os.Chmod(p, 0o755)
		}
		return nil
	})
}

func TestRemoveTreeLinkSafeRemovesReadOnlyModuleCache(t *testing.T) {
	root := filepath.Join(t.TempDir(), "task")
	buildReadOnlyModuleTree(t, root)

	// A link to a read-only directory outside root must keep its target's mode.
	outside := t.TempDir()
	if err := os.Chmod(outside, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o755) })
	if err := os.Symlink(outside, filepath.Join(root, "outside-link")); err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(root); err == nil {
		t.Fatal("precondition: plain os.RemoveAll unexpectedly removed the read-only tree")
	}
	if err := removeTreeLinkSafe(root); err != nil {
		t.Fatalf("removeTreeLinkSafe: %v", err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("root still exists: %v", err)
	}
	info, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o555 {
		t.Fatalf("link target mode = %o, want 555", got)
	}
}

func TestTrashDrainClearsReadOnlyLeftoverFromEarlierRun(t *testing.T) {
	workspaces := t.TempDir()
	tm := newTrashManager(workspaces, nil)
	// Leftover staged by an earlier daemon whose drain failed on it.
	entry := filepath.Join(tm.trashDir(), newTrashEntryName("task-dir"))
	buildReadOnlyModuleTree(t, entry)

	if removed, failed := tm.DrainOnce(context.Background()); removed != 1 || failed != 0 {
		t.Fatalf("DrainOnce = (%d removed, %d failed), want (1, 0)", removed, failed)
	}
	if count, _ := tm.Stats(); count != 0 {
		t.Fatalf("%d entries left in the trash, want 0", count)
	}
}
