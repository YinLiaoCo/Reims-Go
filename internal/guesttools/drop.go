package guesttools

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
)

const MaxHostDropBodyBytes = 256 << 10
const MaxHostDropPaths = 64

var ErrInvalidHostDrop = errors.New("invalid host drop")

type HostDropRequest struct {
	DisplayIndex int      `json:"display_index"`
	NormX        float64  `json:"norm_x"`
	NormY        float64  `json:"norm_y"`
	InImage      bool     `json:"in_image"`
	Paths        []string `json:"paths"`
}

type HostDropResult struct {
	DropID    string   `json:"drop_id"`
	Delivered []string `json:"delivered"`
	Skipped   []string `json:"skipped,omitempty"`
	Mode      string   `json:"mode"`
}

func (s *Server) HostDropToken(driverID, vmName string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if vm := s.vms[vmRegistryKey(driverID, vmName)]; vm != nil {
		return vm.hostDropToken
	}
	return ""
}

func (s *Server) authenticateHostDrop(r *http.Request) (string, string) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || len(token) != 64 {
		return "", ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, vm := range s.vms {
		if subtle.ConstantTimeCompare([]byte(token), []byte(vm.hostDropToken)) == 1 {
			return vm.key, vm.name
		}
	}
	return "", ""
}

func (s *Server) SetHostDropHandler(fn func(string, string, HostDropRequest) (HostDropResult, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onHostDrop = fn
}

func (s *Server) handleHostDrop(w http.ResponseWriter, r *http.Request) {
	key, name := s.authenticateHostDrop(r)
	if key == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxHostDropBodyBytes+1))
	if err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if len(body) > MaxHostDropBodyBytes {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	var req HostDropRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || req.DisplayIndex < 0 ||
		math.IsNaN(req.NormX) || math.IsInf(req.NormX, 0) || math.IsNaN(req.NormY) || math.IsInf(req.NormY, 0) ||
		len(req.Paths) == 0 || len(req.Paths) > MaxHostDropPaths {
		http.Error(w, "invalid host drop", http.StatusBadRequest)
		return
	}
	req.NormX = min(1, max(0, req.NormX))
	req.NormY = min(1, max(0, req.NormY))
	s.mu.RLock()
	fn := s.onHostDrop
	s.mu.RUnlock()
	if fn == nil {
		http.Error(w, "host drop unavailable", http.StatusServiceUnavailable)
		return
	}
	result, err := fn(key, name, req)
	if errors.Is(err, ErrInvalidHostDrop) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, "host drop failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}
