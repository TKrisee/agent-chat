package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCompositeLayoutMirrorsMembers(t *testing.T) {
	for _, tc := range []struct {
		folders []string
		want    []string
	}{
		{[]string{"/Users/k/Herd/shop", "/Users/k/Herd/billing"}, []string{"shop", "billing"}},
		{[]string{"/Users/k/Herd/shop", "/Users/k/pkgs/core"}, []string{"Herd/shop", "pkgs/core"}},
		{[]string{"/a/x", "/b/y"}, []string{"a/x", "b/y"}},
		{[]string{"/Users/k/Herd/shop"}, []string{"shop"}},
	} {
		got, err := CompositeLayout(tc.folders)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("CompositeLayout(%v) = %v, %v; want %v", tc.folders, got, err, tc.want)
		}
	}
	for _, bad := range [][]string{{"/a/x", "/a/x/y"}, {"/a/x", "/a/x"}, {"relative", "/a"}, {}} {
		if _, err := CompositeLayout(bad); err == nil {
			t.Errorf("CompositeLayout(%v) accepted overlapping or invalid folders", bad)
		}
	}
}

func TestCompositeCheckoutKeepsRelativePathDependencies(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	m, err := New(filepath.Join(root, "worktrees"))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	herd := filepath.Join(root, "herd")
	if err := os.Mkdir(herd, 0700); err != nil {
		t.Fatal(err)
	}
	billing, err := m.Create(ctx, filepath.Join(herd, "billing"))
	if err != nil {
		t.Fatal(err)
	}
	shop, err := m.Create(ctx, filepath.Join(herd, "shop"))
	if err != nil {
		t.Fatal(err)
	}
	gitIn := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgSign=false"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.WriteFile(filepath.Join(billing.Folder, "refund.php"), []byte("<?php\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitIn(billing.Folder, "add", "refund.php")
	gitIn(billing.Folder, "commit", "-m", "billing")
	if err := os.MkdirAll(filepath.Join(shop.Folder, "vendor"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../billing", filepath.Join(shop.Folder, "vendor", "billing")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../elsewhere", filepath.Join(shop.Folder, "vendor", "elsewhere")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("elsewhere", filepath.Join(shop.Folder, "vendor", "chain")); err != nil {
		t.Fatal(err)
	}
	gitIn(shop.Folder, "add", "vendor")
	gitIn(shop.Folder, "commit", "-m", "shop")
	shopBase, billingBase := gitIn(shop.Folder, "rev-parse", "HEAD"), gitIn(billing.Folder, "rev-parse", "HEAD")

	var recorded Composite
	composite, err := m.PrepareComposite(ctx, []CompositeMember{{Project: shop, Base: shopBase}, {Project: billing, Base: billingBase}},
		func(c Composite) error {
			recorded = c
			if c.Identity == "" || c.Members[0].Identity == "" || c.Members[1].Identity == "" {
				t.Fatal("journal lacks ownership proof")
			}
			for _, tree := range c.Members {
				if _, err := os.Lstat(filepath.Join(tree.Path, ".git")); !os.IsNotExist(err) {
					t.Fatal("checkout was registered before its journal")
				}
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if recorded.Root != composite.Root || len(recorded.Members) != 2 || !slices.Equal(composite.Layout, []string{"shop", "billing"}) {
		t.Fatalf("composite was not journaled before checkout: %+v %+v", recorded, composite)
	}
	forged := composite
	forged.Identity += "-forged"
	if err := m.RemoveComposite(ctx, forged); err == nil {
		t.Fatal("unowned root was accepted for cleanup")
	}
	target := composite.Members[0]
	if _, err := os.ReadFile(filepath.Join(target.Path, "vendor", "billing", "refund.php")); err != nil {
		t.Fatalf("relative path dependency does not resolve inside the composite: %v", err)
	}
	outside, err := m.OutsideLinks(ctx, composite)
	if err != nil || len(outside) != 2 || !strings.HasPrefix(outside[0], filepath.Join("shop", "vendor", "chain")) || !strings.HasPrefix(outside[1], filepath.Join("shop", "vendor", "elsewhere")) {
		t.Fatalf("outside links: %v %v", outside, err)
	}
	if err := os.WriteFile(filepath.Join(target.Path, "checkout.php"), []byte("<?php\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveComposite(ctx, composite); err == nil {
		t.Fatal("removed a composite with unsettled edits")
	}
	commit, err := m.Capture(ctx, target, []string{"checkout.php"}, "Checkout")
	if err != nil || commit == "" {
		t.Fatalf("capture in a composite member failed: %v", err)
	}
	target.SettledHead = commit
	composite.Members[0] = target
	if err := m.RemoveComposite(ctx, composite); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(composite.Root); !os.IsNotExist(err) {
		t.Fatalf("composite root remains: %v", err)
	}
	for _, folder := range []string{shop.Folder, billing.Folder} {
		if list := gitIn(folder, "worktree", "list", "--porcelain"); strings.Contains(list, "composite-") {
			t.Fatalf("worktree registration remains in %s:\n%s", folder, list)
		}
	}
	if _, err := os.Lstat(filepath.Join(shop.Folder, "checkout.php")); !os.IsNotExist(err) {
		t.Fatal("the operator's folder was changed")
	}
}
