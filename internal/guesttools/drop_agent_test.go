package guesttools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestToolsDiskImageIncludesDropResolveJS(t *testing.T) {
	if bytes.Contains(GuestAgentScript(), []byte("\r")) {
		t.Fatal("guest agent contains a carriage return")
	}
	resolver := strings.ReplaceAll(guestDropResolveJS, "\r\n", "\n")
	if !strings.Contains(resolver, "com.apple.finder") || strings.Contains(resolver, "'Finder'") {
		t.Fatal("drop resolver must identify Finder by bundle ID")
	}
	if strings.Contains(resolver, "\r") {
		t.Fatal("drop resolver contains a carriage return")
	}
	path := filepath.Join(t.TempDir(), "tools.img")
	if err := BuildToolsDiskImage(path, VMConfig{VMName: "mac"}); err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(image, []byte(resolver)) {
		t.Fatalf("missing resolver in image: %v", err)
	}
	install := string(GuestInstallScript())
	agent := string(GuestAgentScript())
	if !strings.Contains(install, `cp "$SRC/drop-resolve.js" "$APP_DIR/drop-resolve.js"`) ||
		!strings.Contains(install, `chmod 755 "$APP_DIR/drop-resolve.js"`) ||
		!strings.Contains(agent, `\"agent_version\":11,`) ||
		!strings.Contains(agent, "drop_events_loop &\nDROP_EVENTS_PID=$!") {
		t.Fatal("missing resolver installation or v11 drop agent startup")
	}
}

func TestDropAgentPlacementAndFallback(t *testing.T) {
	lockShellFixture(t)
	sh, err := exec.LookPath("sh")
	if runtime.GOOS == "windows" {
		const gitSH = "C:/Program Files/Git/bin/sh.exe"
		if _, statErr := os.Stat(gitSH); statErr == nil {
			sh, err = gitSH, nil
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := VMConfig{VMName: "mac", Token: "guest", SharedDir: t.TempDir()}
	write(filepath.Join(cfg.SharedDir, "demo.txt"), "download")
	s := NewServer(nil)
	port, err := s.Start(-1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(context.Background())
	s.RegisterVM(cfg)
	acks := make(chan DropEventAck, 1)
	s.SetDropAckHandler(func(_, _ string, ack DropEventAck) { acks <- ack })

	for _, tc := range []struct{ id, item, kind, status string }{
		{"finder", "demo.txt", "finder_window", "placed"},
		{"staged_rename", "photo (1).png", "finder_window", "placed"},
		{"folder", "MyFolder/a.txt\nMyFolder/sub/b.txt", "finder_window", "placed"},
		{"share", "demo.txt", "share", "fallback_share"},
		{"traversal", "../escape.txt", "finder_window", "fallback_share"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			work := t.TempDir()
			target := filepath.Join(work, "target")
			if err := os.Mkdir(target, 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.id == "folder" {
				if err := os.Mkdir(filepath.Join(target, "MyFolder"), 0o755); err != nil {
					t.Fatal(err)
				}
				write(filepath.Join(target, "MyFolder", "keep.txt"), "original folder")
				if err := os.MkdirAll(filepath.Join(cfg.SharedDir, "MyFolder", "sub"), 0o755); err != nil {
					t.Fatal(err)
				}
				for _, item := range strings.Split(tc.item, "\n") {
					write(filepath.Join(cfg.SharedDir, item), item)
				}
			}
			write(filepath.Join(target, "demo.txt"), "existing")
			write(filepath.Join(work, "osascript"), `#!/bin/sh
[ "$1" = -l ] && [ "$2" = JavaScript ] && [ "$3" = "./drop-resolve.js" ] || exit 1
shift 3
case "$1" in
    parse-event) [ -s "$2" ] || exit 1; printf '%s\t0\t0.5\t0.5\ttrue\n%s\n' "$ID" "$ITEM_LINES" ;;
    resolve)
        if [ "$KIND" = share ]; then printf 'share\tReimsShare\t\n'
        else printf 'finder_window\tFolder\t%s/target\n' "$PWD"; fi ;;
    encode-ack)
        printf '{"drop_id":"%s","status":"%s","target_kind":"%s","target_label":"%s"' "$2" "$3" "$4" "$5"
        [ "$#" -le 7 ] || exit 1
        if [ "$#" -gt 6 ]; then printf ',"placed_names":["%s"]' "$7"; fi
        printf '}\n' ;;
    *) exit 1 ;;
esac
`)
			ev := DropEvent{DropID: tc.id, Items: strings.Split(tc.item, "\n"), InImage: true}
			if tc.id == "staged_rename" {
				ev.TargetPaths = []string{"photo.png"}
				write(filepath.Join(cfg.SharedDir, tc.item), "download")
			}
			var itemLines []string
			for i, src := range ev.Items {
				dst := src
				if len(ev.TargetPaths) != 0 {
					dst = ev.TargetPaths[i]
				}
				itemLines = append(itemLines, src+"\t"+dst)
			}
			if !s.EnqueueDropEvent(vmRegistryKey(cfg.DriverID, cfg.VMName), ev) {
				t.Fatal("enqueue failed")
			}
			cmd := exec.Command(sh, "-s")
			cmd.Dir = work
			cmd.Env = append(os.Environ(), "ID="+tc.id, "ITEM_LINES="+strings.Join(itemLines, "\n"), "KIND="+tc.kind,
				"REIMS_TOKEN="+cfg.Token, fmt.Sprintf("REIMS_HOST_URL=http://127.0.0.1:%d", port))
			cmd.Stdin = strings.NewReader(`set -eu
PATH="$PWD:$PATH"
APP_DIR=.
TMP_DIR=.
mount_mode=webdav
curl -fsS -m 5 -H "Authorization: Bearer $REIMS_TOKEN" "$REIMS_HOST_URL/v1/drop-events" -o event
` + guestURLencode + guestDropAgent + "\nprocess_drop_event event\n")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("sh: %v\n%s", err, out)
			}
			select {
			case ack := <-acks:
				kind := tc.kind
				if tc.status == "fallback_share" {
					kind = "share"
				}
				if ack.DropID != tc.id || ack.Status != tc.status || ack.TargetKind != kind {
					t.Fatalf("unexpected ack: %+v", ack)
				}
				if tc.id == "folder" {
					original := filepath.Join(target, "MyFolder")
					entries, err := os.ReadDir(original)
					if err != nil || len(entries) != 1 || entries[0].Name() != "keep.txt" {
						t.Fatalf("original folder changed: %v, %v", entries, err)
					}
					data, err := os.ReadFile(filepath.Join(original, "keep.txt"))
					if err != nil || string(data) != "original folder" {
						t.Fatalf("original content: %q, %v", data, err)
					}
					if !reflect.DeepEqual(ack.PlacedNames, []string{"MyFolder (1)"}) {
						t.Fatalf("placed names: %q", ack.PlacedNames)
					}
					for _, item := range strings.Split(tc.item, "\n") {
						data, err := os.ReadFile(filepath.Join(target, "MyFolder (1)", strings.TrimPrefix(item, "MyFolder/")))
						if err != nil || string(data) != item {
							t.Fatalf("%s: got %q, err %v", item, data, err)
						}
					}
				} else if tc.status == "placed" {
					wantName := "demo (1).txt"
					if tc.id == "staged_rename" {
						wantName = "photo.png"
						if _, err := os.Lstat(filepath.Join(target, tc.item)); !os.IsNotExist(err) {
							t.Fatalf("unexpected staged name at target: %v", err)
						}
					}
					if !reflect.DeepEqual(ack.PlacedNames, []string{wantName}) {
						t.Fatalf("placed names: %q", ack.PlacedNames)
					}
					data, err := os.ReadFile(filepath.Join(target, wantName))
					if err != nil || string(data) != "download" {
						t.Fatalf("placed content %q: %v", data, err)
					}
				}
			default:
				t.Fatal("missing acknowledgement")
			}
			data, err := os.ReadFile(filepath.Join(target, "demo.txt"))
			if err != nil || string(data) != "existing" {
				t.Fatalf("original content %q: %v", data, err)
			}
			if _, err := os.Lstat(filepath.Join(work, "escape.txt")); !os.IsNotExist(err) {
				t.Fatalf("unexpected traversal result: %v", err)
			}
		})
	}
}
