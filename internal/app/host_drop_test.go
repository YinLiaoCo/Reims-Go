package app

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Nwflower/reims-go/internal/config"
	"github.com/Nwflower/reims-go/internal/guesttools"
)

func TestValidateHostDropPath(t *testing.T) {
	for _, raw := range []string{"", "  ", "relative", `\\server\share`, "//server/share", `\\?\C:\foo`, `\\.\pipe\x`, "a\x00b"} {
		if _, err := validateHostDropPath(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		link := filepath.Join(dir, "link")
		if err := os.Symlink(dir, link); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		if _, err := validateHostDropPath(link); err == nil {
			t.Fatal("accepted symlink")
		}
	})
}

func TestHostDropUniqueDelivery(t *testing.T) {
	a := &App{cfg: &config.Config{DataRoot: t.TempDir()}}
	dir := a.vmSharedDir("mac")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first := filepath.Join(t.TempDir(), "demo.txt")
	second := filepath.Join(t.TempDir(), "demo.txt")
	write(first, "one")
	write(second, "two")
	write(filepath.Join(dir, "demo.txt"), "original")
	skip := t.TempDir()
	res, err := a.handleHostDrop("mac", guesttools.HostDropRequest{Paths: []string{first, skip, second}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(res.Delivered, []string{"demo (1).txt", "demo (2).txt"}) ||
		!reflect.DeepEqual(res.Skipped, []string{filepath.Base(skip)}) || len(res.DropID) != 32 || res.Mode != "l1_share" {
		t.Fatalf("unexpected result: %+v", res)
	}
	for name, want := range map[string]string{"demo.txt": "original", "demo (1).txt": "one", "demo (2).txt": "two"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(data) != want {
			t.Errorf("%s: got %q, err %v", name, data, err)
		}
	}
}
