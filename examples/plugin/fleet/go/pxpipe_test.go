package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	pluginapi "github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func postPxpipeManagement(t *testing.T, route, body string) pluginapi.ManagementResponse {
	t.Helper()
	env := callMethod(t, "management.handle", pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/fleet/pxpipe/" + route,
		Body:   []byte(body),
	})
	var resp pluginapi.ManagementResponse
	if !env.OK {
		t.Fatalf("POST %s: %+v", route, env.Error)
	}
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func writeTestPxpipeConfig(t *testing.T, config string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PXPIPE_MODELS", "fixture-env")
	path := filepath.Join(home, pxpipeConfigPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPxpipeScopeSetRejectsMissingOrInvalidModels(t *testing.T) {
	const original = `{"models":["fixture-a"]}`
	path := writeTestPxpipeConfig(t, original)
	originalHostHTTP := hostHTTP
	t.Cleanup(func() { hostHTTP = originalHostHTTP })
	hostHTTP = func(req pluginapi.HTTPRequest) (*pluginapi.HTTPResponse, error) {
		t.Fatalf("invalid request made a live call to %s", req.URL)
		return nil, nil
	}
	for _, body := range []string{`{}`, `{"models":null}`, `{"models":"off"}`} {
		resp := postPxpipeManagement(t, "scope", body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST %s: got %d %s, want 400", body, resp.StatusCode, resp.Body)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != original {
			t.Fatalf("POST %s: config = %s (%v), want %s", body, got, err, original)
		}
	}
}

func TestPxpipeScopeSetRetriesFailedRemoval(t *testing.T) {
	path := writeTestPxpipeConfig(t, `{"models":["fixture-a","fixture-b"],"extra":{"enabled":true}}`)
	checkConfig := func(want []string) {
		t.Helper()
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var config struct {
			Models []string `json:"models"`
			Extra  struct {
				Enabled bool `json:"enabled"`
			} `json:"extra"`
		}
		if err := json.Unmarshal(contents, &config); err != nil {
			t.Fatal(err)
		}
		if config.Models == nil || !slices.Equal(config.Models, want) || !config.Extra.Enabled {
			t.Fatalf("persisted config = %s, want models %v and extra property", contents, want)
		}
	}
	originalHostHTTP := hostHTTP
	t.Cleanup(func() {
		hostHTTP = originalHostHTTP
		pxpipeScopeWrites.Lock()
		pxpipeScopeWrites.pendingRemovals = nil
		pxpipeScopeWrites.Unlock()
	})

	type change struct {
		Model string `json:"model"`
		On    bool   `json:"on"`
	}
	var pushes []change
	failFirstModel := true
	hostHTTP = func(req pluginapi.HTTPRequest) (*pluginapi.HTTPResponse, error) {
		if req.Method != http.MethodPost || req.URL != pxpipeProxyURL+"/fragments/models" {
			t.Fatalf("unexpected push %s %s", req.Method, req.URL)
		}
		var push change
		if err := json.Unmarshal(req.Body, &push); err != nil {
			t.Fatal(err)
		}
		pushes = append(pushes, push)
		if failFirstModel && push.Model == "fixture-a" {
			return nil, errors.New("dashboard unavailable")
		}
		return &pluginapi.HTTPResponse{StatusCode: http.StatusNoContent}, nil
	}
	for _, step := range []struct {
		fail    bool
		status  int
		pushes  []change
		pending []string
	}{
		{true, http.StatusBadGateway, []change{{Model: "fixture-a"}, {Model: "fixture-b"}}, []string{"fixture-a"}},
		{false, http.StatusOK, []change{{Model: "fixture-a"}}, nil},
		{false, http.StatusOK, nil, nil},
	} {
		failFirstModel, pushes = step.fail, nil
		resp := postPxpipeManagement(t, "scope", `{"models":[]}`)
		var result struct {
			Scope     []string `json:"scope"`
			Persisted bool     `json:"persisted"`
			Failed    []string `json:"live_push_failed"`
		}
		if err := json.Unmarshal(resp.Body, &result); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != step.status || !result.Persisted || result.Scope == nil || len(result.Scope) != 0 ||
			!slices.Equal(pushes, step.pushes) || !slices.Equal(result.Failed, step.pending) {
			t.Fatalf("got status %d, pushes %+v and body %s, want status %d, pushes %+v and failed %v",
				resp.StatusCode, pushes, resp.Body, step.status, step.pushes, step.pending)
		}
		checkConfig([]string{})
	}

	resp := postPxpipeManagement(t, "scope/toggle", `{"model":"fixture-c","on":true}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("toggle: got %d %s, want 200", resp.StatusCode, resp.Body)
	}
	checkConfig([]string{"fixture-c"})
}

func TestPxpipeScopeUsesShimDisabledValues(t *testing.T) {
	for _, disabled := range []string{"0", "false", "no", "off", " NONE "} {
		t.Run(disabled, func(t *testing.T) {
			writeTestPxpipeConfig(t, `{"models":"`+disabled+`"}`)
			scope, source := pxpipeScope()
			if scope == nil || len(scope) != 0 || source != "config.json" {
				t.Fatalf("scope = %v (%s), want explicit empty config scope", scope, source)
			}
		})
	}
}

func TestPxpipeCompressionReportsUpstreamRejection(t *testing.T) {
	originalHostHTTP := hostHTTP
	t.Cleanup(func() { hostHTTP = originalHostHTTP })
	for _, upstreamStatus := range []int{http.StatusNoContent, http.StatusFound, http.StatusInternalServerError} {
		hostHTTP = func(req pluginapi.HTTPRequest) (*pluginapi.HTTPResponse, error) {
			if req.Method != http.MethodPost || req.URL != pxpipeProxyURL+"/api/compression" ||
				string(req.Body) != `{"enabled":true}` {
				t.Fatalf("unexpected compression request %s %s %s", req.Method, req.URL, req.Body)
			}
			return &pluginapi.HTTPResponse{StatusCode: upstreamStatus}, nil
		}
		resp := postPxpipeManagement(t, "compression", `{"enabled":true}`)
		var result struct {
			Enabled        *bool  `json:"compression_enabled"`
			UpstreamStatus int    `json:"upstream_status"`
			Error          string `json:"error"`
		}
		if err := json.Unmarshal(resp.Body, &result); err != nil {
			t.Fatal(err)
		}
		if result.UpstreamStatus != upstreamStatus {
			t.Fatalf("upstream %d: response payload = %s", upstreamStatus, resp.Body)
		}
		if upstreamStatus == http.StatusNoContent {
			if resp.StatusCode != http.StatusOK || result.Enabled == nil || !*result.Enabled {
				t.Fatalf("upstream succeeded: got %d %s", resp.StatusCode, resp.Body)
			}
		} else if resp.StatusCode != http.StatusBadGateway || result.Enabled != nil || result.Error == "" {
			t.Fatalf("upstream rejected the write: got %d %s", resp.StatusCode, resp.Body)
		}
	}
}
