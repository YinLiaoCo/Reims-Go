package guesttools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestHostDropEndpoint(t *testing.T) {
	s := NewServer(nil)
	port, err := s.Start(-1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(context.Background())
	cfg := VMConfig{VMName: "mac", Token: strings.Repeat("g", 64)}
	s.RegisterVM(cfg)
	host := s.HostDropToken(cfg.DriverID, cfg.VMName)
	if len(host) != 64 || host == cfg.Token {
		t.Fatal("invalid host-only credential")
	}
	request := func(method, path, token, body string, status int) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		if resp.StatusCode != status {
			t.Fatalf("%s %s: got %d, want %d", method, path, resp.StatusCode, status)
		}
		return resp
	}
	const path = "/v1/host-drop"
	const valid = `{"display_index":2,"norm_x":-1,"norm_y":2,"in_image":true,"paths":["demo"]}`
	request("POST", path, "", valid, 401)
	request("POST", path, cfg.Token, valid, 401)
	request("GET", "/v1/config", host, "", 401)
	request("GET", "/v1/files", host, "", 401)
	request("GET", path, host, "", 405)
	for _, invalid := range []string{"{", `{"paths":[]}`, `{"paths":["a"],"display_index":-1}`,
		`{"paths":["a"],"norm_x":NaN}`, `{"paths":["a"],"extra":0}`, valid + "{}",
		`{"paths":[` + strings.Repeat(`"a",`, MaxHostDropPaths) + `"a"]}`} {
		request("POST", path, host, invalid, 400)
	}
	request("POST", path, host, strings.Repeat(" ", MaxHostDropBodyBytes+1), 413)
	request("POST", path, host, valid, 503)
	want := HostDropResult{DropID: "id", Mode: "l1_share", Delivered: []string{"demo"}}
	s.SetHostDropHandler(func(key, name string, req HostDropRequest) (HostDropResult, error) {
		if key != vmRegistryKey(cfg.DriverID, cfg.VMName) || name != cfg.VMName ||
			req.NormX != 0 || req.NormY != 1 || req.DisplayIndex != 2 || !req.InImage || !reflect.DeepEqual(req.Paths, []string{"demo"}) {
			t.Error("unexpected drop callback arguments")
		}
		return want, nil
	})
	resp := request("POST", path, host, valid, 200)
	var result HostDropResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || !reflect.DeepEqual(result, want) {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	if s.IsConnected(cfg.VMName, time.Minute) {
		t.Fatal("host drop marked the guest connected")
	}
}
