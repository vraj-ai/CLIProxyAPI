package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	pluginapi "github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func TestHubQuotaOmitsUnknownElapsed(t *testing.T) {
	freezeNow(t)
	useQuotaSource(t, fakeQuota{snap: map[string]providerQuota{
		"test": {Resources: map[string]quotaResource{
			"unknown": {Kind: "consumption", Remaining: 75, Limit: 100},
			"known":   {Kind: "consumption", Remaining: 75, Limit: 100, WindowSeconds: 100, ResetsAt: testNow.Add(50 * time.Second)},
			"start":   {Kind: "consumption", Remaining: 100, Limit: 100, WindowSeconds: 100, ResetsAt: testNow.Add(100 * time.Second)},
		}},
	}})

	providers := buildQuota()
	if len(providers) != 1 || len(providers[0].Resources) != 3 {
		t.Fatalf("quota shape = %+v", providers)
	}
	seen := make(map[string]bool)
	for _, resource := range providers[0].Resources {
		seen[resource.Name] = true
		encoded, err := json.Marshal(resource)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(encoded, &doc); err != nil {
			t.Fatal(err)
		}
		elapsed, present := doc["elapsed_frac"]
		switch resource.Name {
		case "unknown":
			if present {
				t.Fatalf("unknown elapsed fraction was serialized as %v", elapsed)
			}
		case "known":
			if elapsed != float64(0.5) {
				t.Fatalf("known elapsed fraction = %v, want 0.5", elapsed)
			}
		case "start":
			if elapsed != float64(0) {
				t.Fatalf("start elapsed fraction = %v, want 0", elapsed)
			}
		}
	}
	if !seen["unknown"] || !seen["known"] || !seen["start"] {
		t.Fatalf("quota resource names = %+v", seen)
	}
}

func TestHubQuotaMarksCachedReadingStaleAtExpiry(t *testing.T) {
	now := testNow
	oldNow := nowFunc
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = oldNow })
	snap, err := parseOpenusage([]byte(`{"schema":"openusage.limits.v1","providers":{"fixture":{"expiresAt":"2026-09-12T12:00:02Z","stale":false}}}`))
	if err != nil {
		t.Fatal(err)
	}
	useQuotaSource(t, fakeQuota{snap: snap})

	before := buildQuota()
	if len(before) != 1 || before[0].Name != "fixture" || before[0].Stale {
		t.Fatalf("before expiry = %+v, want one current reading", before)
	}
	state.mu.Lock()
	state.quota = fakeQuota{err: errors.New("unexpected quota refresh")}
	state.mu.Unlock()
	now = now.Add(2 * time.Second)
	after := buildQuota()
	if len(after) != 1 || after[0].Name != "fixture" || !after[0].Stale {
		t.Fatalf("at expiry = %+v, want the cached reading marked stale", after)
	}
}

func TestManagementDispatchRejectsSuffixMatch(t *testing.T) {
	out, err := managementDispatch(&pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/resource/plugins/fleet/not/hub",
	})
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	var env envelope
	if json.Unmarshal(out, &env) != nil || env.OK || env.Error == nil || env.Error.Code != "not_found" {
		t.Fatalf("expected not_found, got %s", out)
	}
}

func TestLegacyFleetResourceRedirectsToNativeRoute(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{"/v0/resource/plugins/fleet/hub", "/management.html#/fleet"},
		{"/v0/resource/plugins/fleet/keys", "/management.html#/fleet/access"},
		{"/v0/resource/plugins/fleet/savings", "/management.html#/fleet/activity"},
		{"/v0/resource/plugins/fleet/router", "/management.html#/fleet"},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			out, err := managementDispatch(&pluginapi.ManagementRequest{Method: http.MethodGet, Path: tt.path})
			if err != nil {
				t.Fatal(err)
			}
			var env envelope
			if err := json.Unmarshal(out, &env); err != nil || !env.OK {
				t.Fatalf("envelope: %v %s", err, out)
			}
			var resp pluginapi.ManagementResponse
			if err := json.Unmarshal(env.Result, &resp); err != nil {
				t.Fatal(err)
			}
			body := string(resp.Body)
			if resp.StatusCode != http.StatusOK ||
				!strings.Contains(body, `<meta http-equiv="refresh" content="0;url=`+tt.want+`">`) ||
				!strings.Contains(body, `location.replace(`) ||
				strings.Contains(body, "<iframe") {
				t.Fatalf("legacy page did not redirect directly to native route: %s", resp.Body)
			}
		})
	}
}

func TestManagementDispatchStateOmitsRouter(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PXPIPE_MODELS", "")
	dir := filepath.Join(home, ".cli-proxy-api")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"config.yaml":        "api-keys: [fixture-restricted]\nopenai-compatibility:\n  - name: fixture-compat\n  - name: fleet-router\n",
		"fixture-oauth.json": `{"type":"fixture-oauth"}`,
		"fleet-router.json":  `{"type":"fleet-router"}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldHostHTTP := hostHTTP
	hostHTTP = func(req pluginapi.HTTPRequest) (*pluginapi.HTTPResponse, error) {
		if req.Method == http.MethodGet && req.URL == "http://127.0.0.1:8317/v0/management/served-models" &&
			req.Headers.Get("Authorization") == "Bearer fixture-management" {
			return &pluginapi.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"object":"list","data":[{"id":"fixture-a"},{"id":"fixture-b"},{"id":"CPA Router"}]}`)}, nil
		}
		return &pluginapi.HTTPResponse{StatusCode: http.StatusServiceUnavailable}, nil
	}
	t.Cleanup(func() { hostHTTP = oldHostHTTP })
	useQuotaSource(t, fakeQuota{snap: map[string]providerQuota{}})

	out, err := managementDispatch(&pluginapi.ManagementRequest{
		Method:  http.MethodGet,
		Path:    "/v0/management/fleet/state",
		Headers: http.Header{"Authorization": {"Bearer fixture-management"}},
	})
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	var env envelope
	if err := json.Unmarshal(out, &env); err != nil || !env.OK {
		t.Fatalf("envelope: %v %s", err, out)
	}
	var resp pluginapi.ManagementResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatalf("result: %v", err)
	}
	var st hubState
	if err := json.Unmarshal(resp.Body, &st); err != nil {
		t.Fatalf("state decode: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(resp.Body, &body); err != nil {
		t.Fatal(err)
	}
	flags := body["flags"].(map[string]any)
	if _, exists := flags["router"]; exists {
		t.Fatalf("Fleet state exposes a router flag: %s", resp.Body)
	}
	var providerNames []string
	for _, provider := range st.Providers {
		providerNames = append(providerNames, provider.Name)
	}
	slices.Sort(providerNames)
	if !slices.Equal(providerNames, []string{"fixture-compat", "fixture-oauth"}) {
		t.Fatalf("Fleet state providers = %v", providerNames)
	}
	if !slices.Equal(st.Models, []string{"fixture-a", "fixture-b"}) {
		t.Fatalf("Fleet model inventory = %v, want both served models", st.Models)
	}
}

func TestBuildHubStateReportsObservedPxpipeCompression(t *testing.T) {
	cases := []struct {
		name  string
		stats string
		want  *bool
	}{
		{name: "enabled", stats: `{"compression_enabled":true}`, want: boolPointer(true)},
		{name: "disabled", stats: `{"compression_enabled":false}`, want: boolPointer(false)},
		{name: "unknown", stats: `{}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if err := os.MkdirAll(filepath.Join(home, ".cli-proxy-api"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, ".cli-proxy-api", "config.yaml"), []byte("api-keys: []\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", home)
			t.Setenv("PXPIPE_MODELS", "")

			oldHostHTTP := hostHTTP
			hostHTTP = func(req pluginapi.HTTPRequest) (*pluginapi.HTTPResponse, error) {
				switch req.URL {
				case pxpipeProxyURL + "/proxy-stats":
					return &pluginapi.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(tc.stats)}, nil
				case "http://127.0.0.1:47822/health":
					return &pluginapi.HTTPResponse{StatusCode: http.StatusOK}, nil
				default:
					return &pluginapi.HTTPResponse{StatusCode: http.StatusServiceUnavailable}, nil
				}
			}
			t.Cleanup(func() { hostHTTP = oldHostHTTP })

			state.mu.Lock()
			oldConfig, oldQuota, oldCache := state.config, state.quota, state.quotaCache
			state.config = pluginConfig{PxpipeEnabled: true, PxpipeURL: "http://127.0.0.1:47822"}
			state.quota = fakeQuota{snap: map[string]providerQuota{}}
			state.quotaCache = struct {
				at       time.Time
				snap     map[string]providerQuota
				err      error
				fetching bool
			}{}
			state.mu.Unlock()
			t.Cleanup(func() {
				state.mu.Lock()
				state.config, state.quota, state.quotaCache = oldConfig, oldQuota, oldCache
				state.mu.Unlock()
			})

			got := buildHubState(nil).Pxpipe
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			var payload map[string]json.RawMessage
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatal(err)
			}
			encoded, exists := payload["compressing"]
			if tc.want == nil {
				if exists {
					t.Fatalf("unknown compression state was serialized as %s", encoded)
				}
				return
			}
			var compressing bool
			if !exists || json.Unmarshal(encoded, &compressing) != nil || compressing != *tc.want {
				t.Fatalf("compressing = %s, want %t; full pxpipe state %s", encoded, *tc.want, raw)
			}
		})
	}
}

func boolPointer(value bool) *bool { return &value }

func TestManagementDispatchUnknown(t *testing.T) {
	out, err := managementDispatch(&pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/management/fleet/nope",
	})
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	var env envelope
	if json.Unmarshal(out, &env) != nil || env.OK {
		t.Fatalf("expected error envelope, got %s", out)
	}
	if env.Error.Code != "not_found" {
		t.Fatalf("code = %q", env.Error.Code)
	}
}

func TestPxpipeScopeToggle(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PXPIPE_MODELS", "")
	type push struct {
		Model string `json:"model"`
		On    bool   `json:"on"`
	}
	var pushed []push
	orig := hostHTTP
	hostHTTP = func(req pluginapi.HTTPRequest) (*pluginapi.HTTPResponse, error) {
		var body push
		if req.Method != http.MethodPost || req.URL != pxpipeProxyURL+"/fragments/models" {
			t.Fatalf("unexpected push %s %s", req.Method, req.URL)
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			t.Fatal(err)
		}
		pushed = append(pushed, body)
		return &pluginapi.HTTPResponse{StatusCode: 200}, nil
	}
	defer func() { hostHTTP = orig }()

	out, err := pxpipeScopeToggle([]byte(`{"model":"grok-4.6","on":true}`))
	if err != nil {
		t.Fatalf("toggle: %v", err)
	}
	var env envelope
	if json.Unmarshal(out, &env) != nil || !env.OK {
		t.Fatalf("envelope: %s", out)
	}
	scope, src := pxpipeScope()
	if src != "config.json" {
		t.Fatalf("scope source = %s", src)
	}
	var hasGrok bool
	for _, m := range scope {
		if m == "grok-4.6" {
			hasGrok = true
		}
	}
	if !hasGrok {
		t.Fatalf("scope = %v, want grok-4.6 present", scope)
	}
	if len(pushed) != 1 || pushed[0].Model != "grok-4.6" || !pushed[0].On {
		t.Fatalf("live push = %v", pushed)
	}
}

func TestPxpipeScopeToggleReportsLivePushFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	orig := hostHTTP
	hostHTTP = func(pluginapi.HTTPRequest) (*pluginapi.HTTPResponse, error) {
		return &pluginapi.HTTPResponse{StatusCode: http.StatusBadGateway}, nil
	}
	defer func() { hostHTTP = orig }()

	out, err := pxpipeScopeToggle([]byte(`{"model":"grok-4.6","on":true}`))
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	if json.Unmarshal(out, &env) != nil || !env.OK {
		t.Fatalf("envelope: %s", out)
	}
	var resp pluginapi.ManagementResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(resp.Body), "live_push_failed") {
		t.Fatalf("response = %+v %s", resp, resp.Body)
	}
}

func TestPxpipeTransformSkips(t *testing.T) {
	state.mu.Lock()
	oldPolicies := state.policies
	state.policies = nil
	state.mu.Unlock()
	t.Cleanup(func() {
		state.mu.Lock()
		state.policies = oldPolicies
		state.mu.Unlock()
	})
	cfg := pluginConfig{PxpipeEnabled: true, PxpipeURL: "http://shim.test"}
	calls := 0
	orig := hostHTTP
	hostHTTP = func(req pluginapi.HTTPRequest) (*pluginapi.HTTPResponse, error) {
		calls++
		resp, _ := json.Marshal(map[string]any{
			"applied": true,
			"body":    map[string]any{"model": "x", "transformed": true},
		})
		return &pluginapi.HTTPResponse{StatusCode: 200, Body: resp}, nil
	}
	defer func() { hostHTTP = orig }()

	body := []byte(`{"model":"gpt-6-astra","messages":[]}`)

	marked := []byte(`{"model":"x","messages":[{"role":"system","content":"injected by pxpipe"}]}`)
	if got := pxpipeTransform(cfg, "openai", "gpt-6-astra", marked); string(got) != string(marked) {
		t.Fatal("marked body must bypass pxpipe")
	}

	got := pxpipeTransform(cfg, "openai", "gpt-6-astra", body)
	if !strings.Contains(string(got), "transformed") {
		t.Fatalf("expected transformed body, got %s", got)
	}
	if calls != 1 {
		t.Fatalf("shim calls = %d", calls)
	}

	cfg.PxpipeEnabled = false
	if got := pxpipeTransform(cfg, "openai", "gpt-6-astra", body); string(got) != string(body) {
		t.Fatal("disabled shim must pass through")
	}
}

// The Management Center maps these arrays unguarded, so a nil slice (JSON null)
// crashes the Fleet page.
func TestHubStateEmitsEmptyArraysNotNull(t *testing.T) {
	freezeNow(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PXPIPE_MODELS", "")
	if err := os.MkdirAll(filepath.Join(home, ".config", "pxpipe"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".config", "pxpipe", "config.json"), []byte(`{"models":"off"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	oldGrantPath := grantFilePath
	grantFilePath = func() string { return filepath.Join(home, "fleet-keys.json") }
	t.Cleanup(func() { grantFilePath = oldGrantPath })
	if err := os.WriteFile(grantFilePath(), []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}

	oldHostHTTP := hostHTTP
	hostHTTP = func(pluginapi.HTTPRequest) (*pluginapi.HTTPResponse, error) {
		return &pluginapi.HTTPResponse{StatusCode: http.StatusServiceUnavailable}, nil
	}
	t.Cleanup(func() { hostHTTP = oldHostHTTP })

	setQuota := func(src quotaSource) {
		state.mu.Lock()
		state.quota = src
		state.quotaCache.at = time.Time{}
		state.quotaCache.fetching = false
		state.mu.Unlock()
	}
	state.mu.Lock()
	oldQuota, oldCache := state.quota, state.quotaCache
	state.mu.Unlock()
	t.Cleanup(func() {
		state.mu.Lock()
		state.quota, state.quotaCache = oldQuota, oldCache
		state.mu.Unlock()
	})

	decode := func() map[string]any {
		t.Helper()
		raw, err := json.Marshal(buildHubState(nil))
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	requireArray := func(label string, v any) []any {
		t.Helper()
		arr, ok := v.([]any)
		if !ok {
			t.Fatalf("%s = %#v, want a JSON array", label, v)
		}
		return arr
	}

	setQuota(fakeQuota{err: errors.New("quota offline")})
	doc := decode()
	requireArray("providers", doc["providers"])
	requireArray("models", doc["models"])
	requireArray("quota (fetch failed)", doc["quota"])
	requireArray("keys", doc["keys"])
	requireArray("pxpipe.scope", doc["pxpipe"].(map[string]any)["scope"])

	setQuota(fakeQuota{snap: map[string]providerQuota{"bare": {Plan: "free"}}})
	quota := requireArray("quota", decode()["quota"])
	if len(quota) != 1 {
		t.Fatalf("quota = %#v", quota)
	}
	requireArray("quota[0].resources", quota[0].(map[string]any)["resources"])
}
