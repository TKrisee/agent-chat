package updater

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRetentionPreservesUnknownAndPending(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "versions")
	os.Mkdir(dir, 0700)
	bundle := func(n string, marked bool) string {
		p := filepath.Join(dir, n)
		os.Mkdir(p, 0700)
		os.WriteFile(filepath.Join(p, "agentchat"), []byte(n), 0600)
		if marked {
			v, e := inventory(p)
			if e != nil {
				t.Fatal(e)
			}
			os.WriteFile(filepath.Join(p, inventoryFile), []byte(v), 0600)
		}
		return p
	}
	old := bundle("1.0.0", true)
	prev := bundle("1.1.0", true)
	active := bundle("1.2.0", true)
	unknown := bundle("0.9.0", false)
	changed := bundle("0.8.0", true)
	os.WriteFile(filepath.Join(changed, "extra"), []byte("user"), 0600)
	os.WriteFile(filepath.Join(root, "active-version"), []byte("1.2.0"), 0600)
	os.WriteFile(filepath.Join(root, "previous-version"), []byte("1.2.0\n1.1.0"), 0600)
	h := Handler{Root: root, Version: "1.2.0"}
	os.WriteFile(filepath.Join(root, "update-request"), []byte("1.3.0"), 0600)
	if e := h.retainVersions(); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(old); e != nil {
		t.Fatal(e)
	}
	os.Remove(filepath.Join(root, "update-request"))
	// A crash or failed activation leaves a record for a different target.
	os.WriteFile(filepath.Join(root, "previous-version"), []byte("1.3.0\n1.2.0"), 0600)
	if e := h.retainVersions(); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(old); e != nil {
		t.Fatal("mismatched record must retain old bundle")
	}
	os.WriteFile(filepath.Join(root, "previous-version"), []byte("1.2.0\n1.1.0"), 0600)
	if e := h.retainVersions(); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(old); !os.IsNotExist(e) {
		t.Fatal("old bundle retained")
	}
	for _, p := range []string{prev, active, unknown, changed} {
		if _, e := os.Stat(p); e != nil {
			t.Fatal(e)
		}
	}
}

func TestRemoveInventoryPreservesNewEntries(t *testing.T) {
	p := t.TempDir()
	os.Mkdir(filepath.Join(p, "web"), 0700)
	os.WriteFile(filepath.Join(p, "web", "app"), []byte("known"), 0600)
	manifest, e := inventory(p)
	if e != nil {
		t.Fatal(e)
	}
	os.WriteFile(filepath.Join(p, inventoryFile), []byte(manifest), 0600)
	os.WriteFile(filepath.Join(p, "web", "new-user-file"), []byte("keep"), 0600)
	if e = removeInventoried(p, manifest); e == nil {
		t.Fatal("unknown file should prevent directory removal")
	}
	if b, e := os.ReadFile(filepath.Join(p, "web", "new-user-file")); e != nil || string(b) != "keep" {
		t.Fatal("unknown file lost")
	}
}

func TestApplyRejectsArchiveSuppliedInventory(t *testing.T) {
	root := t.TempDir()
	stage := filepath.Join(root, "stage")
	payload := filepath.Join(stage, "payload")
	if err := os.MkdirAll(payload, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payload, inventoryFile), []byte("untrusted"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "versions"), 0700); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	close(ready)
	stopped := false
	released := false
	h := Handler{Root: root, Version: "1.0.0", stage: stage, release: Release{Version: "1.1.0"}, Stop: func() { stopped = true }}
	h.applyAfterDrain(ready, func() { released = true }, filepath.Join(root, "versions", "1.1.0"))
	if h.state != "error" || !released || stopped {
		t.Fatalf("state=%s released=%v stopped=%v", h.state, released, stopped)
	}
	if _, err := os.Stat(filepath.Join(root, "versions", "1.1.0")); !os.IsNotExist(err) {
		t.Fatal("untrusted payload promoted")
	}
	if _, err := os.Stat(filepath.Join(root, "update-request")); !os.IsNotExist(err) {
		t.Fatal("restart requested")
	}
}
