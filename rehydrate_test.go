package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRehydrateReportsAScriptItCannotWrite(t *testing.T) {
	h := home(t)
	growJournal(t, h)
	script := scriptPath(h, kindCommand, "entry")
	if err := os.Remove(script); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(script, 0755); err != nil {
		t.Fatal(err)
	}
	if err := rehydrate(h); err == nil {
		t.Fatal("reconstruction claimed success with an unreplaceable script")
	}
	if _, err := os.Stat(scriptPath(h, kindView, "journal")); err != nil {
		t.Fatalf("one failed installation cost another capability: %v", err)
	}
}

// An earlier kernel kept script bytes under cap/blob and made each run file a
// symlink into it. The next use turns the link into the script itself.
func TestLegacySymlinkedScriptBecomesAFile(t *testing.T) {
	h := home(t)
	growJournal(t, h)
	script := scriptPath(h, kindCommand, "entry")
	want, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	blob := filepath.Join(capDir(h), "blob", "0123")
	if err := os.MkdirAll(filepath.Dir(blob), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(script, blob); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(blob, script); err != nil {
		t.Fatal(err)
	}
	if _, err := testRun(h, replayed(t, h), "entry", []string{"still", "works"}, doorCLI, ""); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(script)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("the script is still not a plain file: %v %v", info, err)
	}
	if got, _ := os.ReadFile(script); string(got) != string(want) {
		t.Fatalf("the script changed in the move: %q", got)
	}
	if err := rehydrate(h); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(blob)); !os.IsNotExist(err) {
		t.Fatalf("rehydrate left the old blob store: %v", err)
	}
}

func TestRehydrateReportsCleanupFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	h := home(t)
	growJournal(t, h)
	parent := filepath.Join(capDir(h), string(kindCommand))
	stale := filepath.Join(parent, "stale")
	if err := os.WriteFile(stale, []byte("stale"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0755) })
	if err := rehydrate(h); err == nil {
		t.Fatal("reconstruction ignored cleanup permission failure")
	}
	if _, err := os.Stat(stale); err != nil {
		t.Fatalf("fixture did not prevent removal: %v", err)
	}
}

func TestRehydrateDoesNotFollowStaleSymlink(t *testing.T) {
	h := home(t)
	growJournal(t, h)
	outside := t.TempDir()
	file := filepath.Join(outside, "keep")
	if err := os.WriteFile(file, []byte("outside the instance"), 0644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(capDir(h), string(kindCommand), "stale")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := rehydrate(h); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("stale symlink survived: %v", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("cleanup followed the symlink: %v", err)
	}
}
