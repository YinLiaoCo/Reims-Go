package app

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Nwflower/reims-go/internal/guesttools"
	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

const MaxHostDropFileBytes int64 = 2 << 30
const MaxHostDropTotalBytes int64 = 4 << 30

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
	if st.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: symbolic link", guesttools.ErrInvalidHostDrop)
	}
	return clean, nil
}

func (a *App) handleHostDrop(name string, req guesttools.HostDropRequest) (guesttools.HostDropResult, error) {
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
	for _, path := range paths {
		st, err := os.Lstat(path)
		if err != nil {
			return result, err
		}
		base := filepath.Base(path)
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
		result.Delivered = append(result.Delivered, delivered)
	}
	a.emitVMLog(name, fmt.Sprintf("Host drop %s: delivered %d, skipped %d", result.DropID, len(result.Delivered), len(result.Skipped)))
	if a.ctx != nil && len(result.Delivered) > 0 {
		wailsRuntime.EventsEmit(a.ctx, "reims:host-drop", map[string]any{
			"vm": name, "drop_id": result.DropID, "delivered": result.Delivered, "skipped": result.Skipped, "mode": result.Mode,
		})
	}
	return result, nil
}

func (a *App) deliverHostFileLimited(name, path string, expected os.FileInfo, limit int64) (string, int64, error) {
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
	dir := a.vmSharedDir(name)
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
