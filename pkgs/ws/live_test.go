package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A ws in a sandbox hands over to the current one only when both are in
// the store, it is the sandbox's installed ws, and the other is another
// build of the same package called ws.
func TestLiveTarget(t *testing.T) {
	if storeDir("/nix/store/abc-ws-0.1.0/bin/ws") != "/nix/store/abc-ws-0.1.0" || storeDir("/home/x/ws") != "" || storeDir("/nix/store/") != "" {
		t.Fatal("storeDir")
	}
	if storeName("/nix/store/abc123-ws-0.1.0") != "ws-0.1.0" {
		t.Fatal("storeName")
	}
	dir := t.TempDir()
	self := filepath.Join(dir, "ws")
	if err := os.WriteFile(self, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "profile-ws")
	if err := os.Symlink(self, link); err != nil {
		t.Fatal(err)
	}
	// Outside the store, the same file, a path that is not there, a
	// relative one: all carry on as they are.
	for _, live := range []string{"", link, self, filepath.Join(dir, "gone"), "ws"} {
		if to := liveTarget(live, self, self); to != "" {
			t.Errorf("liveTarget(%q) = %q", live, to)
		}
	}
	// What is not an installed build leaves no link for sandboxes.
	root := filepath.Join(dir, "sandbox", "workspace")
	if err := noteLive(root, self); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(liveDir(root), "ws")); err == nil {
		t.Error("a link to a ws outside the store")
	}
}
