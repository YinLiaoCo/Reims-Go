package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Nwflower/reims-go/internal/config"
	"github.com/Nwflower/reims-go/internal/driver"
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
	res, err := a.handleHostDrop("mac", "mac", guesttools.HostDropRequest{Paths: []string{first, skip, second}})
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

func TestHostDropL2QueueAndCleanup(t *testing.T) {
	a, cfg, request := queuedDropFixture(t)
	const path = "/v1/drop-events"
	dir := a.vmSharedDir(cfg.VMName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "demo.txt")
	original := filepath.Join(dir, "demo.txt")
	for file, content := range map[string]string{src: "new", original: "original"} {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, status := range []string{"placed", "fallback_share"} {
		res, err := a.handleHostDrop(driver.NewVMRef(cfg.DriverID, cfg.VMName).Key(), cfg.VMName, guesttools.HostDropRequest{Paths: []string{src}})
		if err != nil || res.Mode != "l2_queued" || len(res.Delivered) != 1 {
			t.Fatalf("drop %+v: %v", res, err)
		}
		var ev guesttools.DropEvent
		if err := json.Unmarshal(request("GET", path+"?wait=0", "", 200), &ev); err != nil || ev.DropID != res.DropID || !reflect.DeepEqual(ev.Items, res.Delivered) ||
			!reflect.DeepEqual(ev.Items, []string{"demo (1).txt"}) || !reflect.DeepEqual(ev.TargetPaths, []string{"demo.txt"}) {
			t.Fatalf("event %+v: %v", ev, err)
		}
		body := fmt.Sprintf(`{"drop_id":%q,"status":%q,"target_kind":"share","placed_names":["demo.txt"]}`, ev.DropID, status)
		request("POST", path+"/ack", body, 200)
		data, err := os.ReadFile(filepath.Join(dir, res.Delivered[0]))
		if status == "placed" && !os.IsNotExist(err) || status == "fallback_share" && (err != nil || string(data) != "new") {
			t.Fatalf("%s staged file: %q, %v", status, data, err)
		}
		if data, err := os.ReadFile(original); err != nil || string(data) != "original" {
			t.Fatalf("original file: %q, %v", data, err)
		}
	}
}

func queuedDropFixture(t *testing.T) (*App, guesttools.VMConfig, func(string, string, string, int) []byte) {
	t.Helper()
	srv := guesttools.NewServer(nil)
	port, err := srv.Start(-1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close(context.Background()) })
	cfg := guesttools.VMConfig{VMName: "mac", Token: "guest"}
	srv.RegisterVM(cfg)
	a := &App{cfg: &config.Config{DataRoot: t.TempDir()}, guestTools: srv}
	srv.SetDropAckHandler(a.handleHostDropAck)
	const path = "/v1/drop-events"
	request := func(method, route, body string, status int) []byte {
		t.Helper()
		req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", port, route), strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != status {
			t.Fatalf("response %d %q: %v", resp.StatusCode, data, err)
		}
		return data
	}
	request("GET", path+"?wait=0", "", 204)
	return a, cfg, request
}

func TestHostDropRecursiveFolder(t *testing.T) {
	a, cfg, request := queuedDropFixture(t)
	shared := a.vmSharedDir(cfg.VMName)
	src := filepath.Join(t.TempDir(), "MyFolder")
	empty := filepath.Join(t.TempDir(), "empty")
	original := filepath.Join(shared, "MyFolder", "keep")
	for _, dir := range []string{filepath.Dir(original), filepath.Join(src, "sub"), empty} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{original, filepath.Join(src, "a.txt"), filepath.Join(src, "sub", "b.txt")} {
		if err := os.WriteFile(file, []byte(filepath.Base(file)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	key := driver.NewVMRef(cfg.DriverID, cfg.VMName).Key()
	res, err := a.handleHostDrop(key, cfg.VMName, guesttools.HostDropRequest{Paths: []string{src, empty}})
	if err != nil || res.Mode != "l2_queued" || !reflect.DeepEqual(res.Delivered, []string{"MyFolder (1)"}) ||
		!reflect.DeepEqual(res.Skipped, []string{"empty"}) {
		t.Fatalf("result %+v: %v", res, err)
	}
	var event guesttools.DropEvent
	want := []string{"MyFolder (1)/a.txt", "MyFolder (1)/sub/b.txt"}
	if err := json.Unmarshal(request("GET", "/v1/drop-events?wait=0", "", 200), &event); err != nil || !reflect.DeepEqual(event.Items, want) ||
		!reflect.DeepEqual(event.TargetPaths, []string{"MyFolder/a.txt", "MyFolder/sub/b.txt"}) {
		t.Fatalf("event %+v: %v", event, err)
	}
	for _, item := range want {
		data, err := os.ReadFile(filepath.Join(shared, item))
		if err != nil || string(data) != filepath.Base(item) {
			t.Fatalf("%s: %q, %v", item, data, err)
		}
	}
	a.handleHostDropAck(key, cfg.VMName, guesttools.DropEventAck{DropID: res.DropID, Status: "placed"})
	if _, err := os.Lstat(filepath.Join(shared, "MyFolder (1)")); !os.IsNotExist(err) {
		t.Fatalf("staged directory: %v", err)
	}
	if data, err := os.ReadFile(original); err != nil || string(data) != "keep" {
		t.Fatalf("original: %q, %v", data, err)
	}
}
