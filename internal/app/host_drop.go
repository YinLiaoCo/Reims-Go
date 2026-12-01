package app

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Nwflower/reims-go/internal/guesttools"
	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

const MaxHostDropFileBytes int64 = 2 << 30
const MaxHostDropTotalBytes int64 = 4 << 30

const MaxHostDropFolderFiles = 256

// Windows exposes reparse tags other than ordinary symlinks and junctions.
// FileInfo.Sys returns *syscall.Win32FileAttributeData on Windows.
func dropLink(st os.FileInfo) bool {
	if st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return true
	}
	if runtime.GOOS == "windows" {
		attrs := reflect.ValueOf(st.Sys()).Elem().FieldByName("FileAttributes")
		return attrs.Uint()&0x400 != 0 // FILE_ATTRIBUTE_REPARSE_POINT
	}
	return false
}

func dropSegment(s string) bool {
	return filepath.IsLocal(s) && !strings.HasPrefix(s, ".") &&
		!strings.ContainsAny(s, "/\\\x00:\u003c\u003e|\"?*\r\n")
}

var hostDropPublishMu sync.Mutex
var errDropSize = errors.New("host drop size limit exceeded")

func validateHostDropPath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" || strings.ContainsRune(raw, 0) ||
		strings.HasPrefix(strings.ReplaceAll(raw, "\\", "/"), "//") || !filepath.IsAbs(raw) {
		return "", fmt.Errorf("%w: expected an absolute local path", guesttools.ErrInvalidHostDrop)
	}
	clean := filepath.Clean(raw)
	st, err := os.Lstat(clean)
	if err != nil {
		return "", fmt.Errorf("%w: %v", guesttools.ErrInvalidHostDrop, err)
	}
	if dropLink(st) {
		return "", fmt.Errorf("%w: symbolic link", guesttools.ErrInvalidHostDrop)
	}
	return clean, nil
}

func (a *App) handleHostDrop(vmKey, name string, req guesttools.HostDropRequest) (guesttools.HostDropResult, error) {
	var id [16]byte
	rand.Read(id[:])
	result := guesttools.HostDropResult{
		DropID: hex.EncodeToString(id[:]), Mode: "l1_share", Delivered: []string{},
	}
	paths := make([]string, 0, len(req.Paths))
	for _, raw := range req.Paths {
		path, err := validateHostDropPath(raw)
		if err != nil {
			return result, err
		}
		paths = append(paths, path)
	}
	var total int64
	var dropEventItems, dropTargetPaths, items, dirs []string
	sharedDir := a.vmSharedDir(name)
	for _, path := range paths {
		st, err := os.Lstat(path)
		if err != nil {
			return result, err
		}
		base := filepath.Base(path)
		if !dropSegment(base) || dropLink(st) || len(dropEventItems) >= MaxHostDropFolderFiles {
			result.Skipped = append(result.Skipped, base)
			continue
		}
		if st.IsDir() {
			folder, nested, size, err := stageDropFolder(sharedDir, path, MaxHostDropFolderFiles-len(dropEventItems), MaxHostDropTotalBytes-total)
			if err != nil {
				return result, err
			}
			if len(nested) == 0 {
				result.Skipped = append(result.Skipped, base)
				continue
			}
			total += size
			dirs = append(dirs, folder)
			result.Delivered = append(result.Delivered, folder)
			dropEventItems = append(dropEventItems, nested...)
			for _, item := range nested {
				dropTargetPaths = append(dropTargetPaths, base+"/"+strings.TrimPrefix(item, folder+"/"))
			}
			continue
		}
		if !st.Mode().IsRegular() {
			result.Skipped = append(result.Skipped, base)
			continue
		}
		delivered, size, err := a.deliverHostFileLimited(name, path, st, min(MaxHostDropFileBytes, MaxHostDropTotalBytes-total))
		if errors.Is(err, errDropSize) {
			a.emitVMLog(name, fmt.Sprintf("Skipped %s: host drop size limit exceeded", base))
			result.Skipped = append(result.Skipped, base)
			continue
		}
		if err != nil {
			return result, err
		}
		total += size
		items = append(items, delivered)
		dropEventItems = append(dropEventItems, delivered)
		dropTargetPaths = append(dropTargetPaths, base)
		result.Delivered = append(result.Delivered, delivered)
	}
	if len(result.Delivered) > 0 {
		if srv := a.currentGuestToolsServer(); srv != nil && srv.HasDropEventListener(vmKey) {
			now := time.Now()
			staged := stagedHostDrop{
				vmKey: vmKey, vmName: name, sharedDir: a.vmSharedDir(name),
				items: items, dirs: dirs, expiresAt: now.Add(5 * time.Minute),
			}
			a.mu.Lock()
			if a.stagedDrops == nil {
				a.stagedDrops = make(map[string]stagedHostDrop)
			}
			for id, record := range a.stagedDrops {
				if !now.Before(record.expiresAt) {
					delete(a.stagedDrops, id)
				}
			}
			a.stagedDrops[result.DropID] = staged
			a.mu.Unlock()
			if srv.EnqueueDropEvent(vmKey, guesttools.DropEvent{
				DropID: result.DropID, DisplayIndex: req.DisplayIndex, NormX: req.NormX,
				NormY: req.NormY, InImage: req.InImage, Items: dropEventItems, TargetPaths: dropTargetPaths,
			}) {
				result.Mode = "l2_queued"
			} else {
				a.mu.Lock()
				delete(a.stagedDrops, result.DropID)
				a.mu.Unlock()
			}
		}
	}
	a.emitVMLog(name, fmt.Sprintf("Host drop %s: delivered %d, skipped %d", result.DropID, len(result.Delivered), len(result.Skipped)))
	if a.ctx != nil && len(result.Delivered) > 0 {
		wailsRuntime.EventsEmit(a.ctx, "reims:host-drop", map[string]any{
			"vm": name, "drop_id": result.DropID, "delivered": result.Delivered, "skipped": result.Skipped, "mode": result.Mode,
		})
	}
	return result, nil
}

type stagedHostDrop struct {
	vmKey, vmName, sharedDir string
	items, dirs              []string
	expiresAt                time.Time
}

func (a *App) currentGuestToolsServer() *guesttools.Server {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.guestTools
}

func (a *App) handleHostDropAck(vmKey, name string, ack guesttools.DropEventAck) {
	a.mu.Lock()
	staged, ok := a.stagedDrops[ack.DropID]
	if ok && staged.vmKey == vmKey {
		delete(a.stagedDrops, ack.DropID)
	}
	a.mu.Unlock()
	if ok && staged.vmKey == vmKey && time.Now().Before(staged.expiresAt) && ack.Status == "placed" {
		for _, dir := range staged.dirs {
			if dropSegment(dir) {
				if err := os.RemoveAll(filepath.Join(staged.sharedDir, dir)); err != nil {
					a.emitVMLog(name, fmt.Sprintf("Host drop %s: cleanup of %s failed: %v", ack.DropID, dir, err))
				}
			}
		}
		for _, item := range staged.items {
			if !filepath.IsLocal(item) || filepath.Base(item) != item || item == "." || item == ".." || strings.ContainsAny(item, "/\\") {
				continue
			}
			if err := os.Remove(filepath.Join(staged.sharedDir, item)); err != nil && !errors.Is(err, os.ErrNotExist) {
				a.emitVMLog(name, fmt.Sprintf("Host drop %s: cleanup of %s failed: %v", ack.DropID, item, err))
			}
		}
	}
	a.emitVMLog(name, fmt.Sprintf("Host drop %s: %s (%s)", ack.DropID, ack.Status, ack.TargetKind))
	if a.ctx != nil {
		wailsRuntime.EventsEmit(a.ctx, "reims:host-drop-ack", map[string]any{
			"vm": name, "drop_id": ack.DropID, "status": ack.Status, "target_kind": ack.TargetKind,
			"target_label": ack.TargetLabel, "placed_names": ack.PlacedNames, "error": ack.Error,
		})
	}
}

func allocUniqueDir(parent, base string) (string, error) {
	hostDropPublishMu.Lock()
	defer hostDropPublishMu.Unlock()
	for n := 0; ; n++ {
		candidate := base
		if n != 0 {
			candidate = fmt.Sprintf("%s (%d)", base, n)
		}
		err := os.Mkdir(filepath.Join(parent, candidate), 0o755)
		if err == nil {
			return candidate, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
}

func stageDropFolder(shared, src string, count int, limit int64) (string, []string, int64, error) {
	type entry struct {
		rel string
		st  os.FileInfo
	}
	var files []entry
	var estimated int64
	var walk func(string, int) error
	walk = func(rel string, depth int) error {
		dir := filepath.Join(src, rel)
		children, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, child := range children {
			if len(files) == count {
				break
			}
			if !dropSegment(child.Name()) {
				continue
			}
			next := filepath.Join(rel, child.Name())
			st, err := os.Lstat(filepath.Join(src, next))
			if err != nil {
				return err
			}
			if dropLink(st) {
				continue
			}
			if st.IsDir() && depth < guesttools.MaxSharedDepth {
				if err := walk(next, depth+1); err != nil {
					return err
				}
			}
			if st.Mode().IsRegular() && st.Size() <= min(MaxHostDropFileBytes, limit-estimated) {
				files = append(files, entry{next, st})
				estimated += st.Size()
			}
		}
		return nil
	}
	if err := walk("", 2); err != nil || len(files) == 0 {
		return "", nil, 0, err
	}
	if err := os.MkdirAll(shared, 0o755); err != nil {
		return "", nil, 0, err
	}
	folder, err := allocUniqueDir(shared, filepath.Base(src))
	if err != nil {
		return "", nil, 0, err
	}
	dest := filepath.Join(shared, folder)
	var items []string
	var total int64
	for _, f := range files {
		parent := filepath.Dir(filepath.Join(dest, f.rel))
		base, size, err := deliverHostFileLimited(parent, filepath.Join(src, f.rel), f.st, min(MaxHostDropFileBytes, limit-total))
		if err != nil {
			return "", nil, 0, errors.Join(err, os.RemoveAll(dest))
		}
		items = append(items, filepath.ToSlash(filepath.Join(folder, filepath.Dir(f.rel), base)))
		total += size
	}
	return folder, items, total, nil
}

func (a *App) deliverHostFileLimited(name, path string, expected os.FileInfo, limit int64) (string, int64, error) {
	return deliverHostFileLimited(a.vmSharedDir(name), path, expected, limit)
}

func deliverHostFileLimited(dir, path string, expected os.FileInfo, limit int64) (string, int64, error) {
	if expected.Size() > limit {
		return "", 0, errDropSize
	}
	src, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer src.Close()
	st, err := src.Stat()
	if err != nil {
		return "", 0, err
	}
	if !st.Mode().IsRegular() || !os.SameFile(expected, st) {
		return "", 0, fmt.Errorf("%w: source changed", guesttools.ErrInvalidHostDrop)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, err
	}
	tmp, err := os.CreateTemp(dir, ".reims-deliver-*")
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(tmp.Name())
	size, copyErr := io.Copy(tmp, io.LimitReader(src, limit+1))
	closeErr := tmp.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return "", 0, err
	}
	if size > limit {
		return "", 0, errDropSize
	}
	base, err := deliverHostFileUnique(dir, filepath.Base(path), tmp.Name())
	return base, size, err
}

// Link publishes the completed file atomically and fails if another writer
// already owns the name, including writers outside this process.
func deliverHostFileUnique(dir, base, tmp string) (string, error) {
	hostDropPublishMu.Lock()
	defer hostDropPublishMu.Unlock()
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	candidate := base
	for n := 1; ; n++ {
		err := os.Link(tmp, filepath.Join(dir, candidate))
		if err == nil {
			return candidate, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		candidate = fmt.Sprintf("%s (%d)%s", stem, n, ext)
	}
}
