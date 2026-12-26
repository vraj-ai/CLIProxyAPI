package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pluginabi "github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	pluginapi "github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

const testText = "fleet test"

func callMethod(t *testing.T, method string, request any) envelope {
	t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	out, err := handleMethod(method, raw)
	if err != nil {
		t.Fatalf("handleMethod(%s) error: %v", method, err)
	}
	var env envelope
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("response is not an envelope: %v", err)
	}
	return env
}

func TestRegistrationNeverExposesCPARouterFromLegacyConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Cleanup(func() { resetState(pluginConfig{}) })

	reg := callMethod(t, pluginabi.MethodPluginRegister, lifecycleRequest{
		SchemaVersion: int(pluginabi.SchemaVersion),
		ConfigYAML:    []byte("router_enabled: true\nrouter_agent: pi\n"),
	})
	var registration pluginRegistration
	if err := json.Unmarshal(reg.Result, &registration); err != nil || !reg.OK {
		t.Fatalf("registration payload: %v", err)
	}
	if registration.Capabilities.ModelRegistrar || registration.Capabilities.Executor || registration.Capabilities.AuthProvider {
		t.Fatalf("router capabilities remain registered: %+v", registration.Capabilities)
	}
	for _, field := range registration.Metadata.ConfigFields {
		if strings.Contains(strings.ToLower(field.Name), "router") {
			t.Fatalf("registration exposes legacy router config: %+v", field)
		}
	}
	if strings.Contains(string(reg.Result), "Fleet Router") {
		t.Fatalf("registration exposes a router menu: %s", reg.Result)
	}

	models := callMethod(t, pluginabi.MethodModelRegister, map[string]any{})
	if models.OK || models.Error == nil || models.Error.Code != "unknown_method" {
		t.Fatalf("legacy router config exposed a model registrar: %+v", models)
	}
	out, err := handleMethod(pluginabi.MethodExecutorIdentifier, nil)
	if err != nil {
		t.Fatal(err)
	}
	var unknown envelope
	if err := json.Unmarshal(out, &unknown); err != nil || unknown.OK || unknown.Error == nil || unknown.Error.Code != "unknown_method" {
		t.Fatalf("executor identifier remains registered: %s", out)
	}
}

func TestRegistrationDetectsLiteralTildePolicy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(t.TempDir())
	t.Cleanup(func() { resetState(pluginConfig{}) })
	path := "~/logs/policies.json"
	disabled := false
	if err := saveModelPolicies(path, map[string]modelFeaturePolicy{"gpt-x": {Caveman: &disabled}}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(lifecycleRequest{SchemaVersion: int(pluginabi.SchemaVersion), ConfigYAML: []byte("model_policies_path: " + path)})
	if err != nil {
		t.Fatal(err)
	}
	useGrantTestStore(t)
	principal := hashSecret("fixture")
	if err := saveGrantStore(fleetKeyStore{Grants: []fleetKeyGrant{{ID: "k_fixture", KeyHash: principal, Mode: grantModeList, Models: []string{"gpt-x"}}}}); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		if _, err := handleMethod(pluginabi.MethodPluginRegister, raw); err != nil {
			t.Fatal(err)
		}
		req := pluginapi.RequestInterceptRequest{Model: "other", AuthenticatedPrincipalHash: principal}
		resp := runIntercept(t, pluginabi.MethodRequestInterceptBefore, req)
		if !resp.Terminate || resp.StatusCode != want {
			t.Fatalf("interception status %d, want %d", resp.StatusCode, want)
		}
	}
	check(http.StatusForbidden)
	if state.policyPath != path || modelFeatureEnabled(state.config, "gpt-x", featureCaveman) {
		t.Fatal("lost existing literal-path override")
	}
	target := filepath.Join(home, "logs", "policies.json")
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, target); err != nil {
		t.Fatal(err)
	}
	edit := `{"model":"gpt-x","feature":"caveman","value":true}`
	out, err := setModelFeature([]byte(edit))
	var env envelope
	var resp pluginapi.ManagementResponse
	if err != nil || json.Unmarshal(out, &env) != nil || json.Unmarshal(env.Result, &resp) != nil || resp.StatusCode != http.StatusConflict {
		t.Fatal("edit while migration was pending did not report a conflict")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("edit recreated the literal path")
	}
	check(http.StatusForbidden)
	setModelFeatureOK(t, edit)
	if err := os.Rename(target, path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	check(http.StatusServiceUnavailable)
	if err := saveModelPolicies(filepath.Join(home, "logs", "policies.json"), nil); err != nil {
		t.Fatal(err)
	}
	check(http.StatusForbidden)
	if len(state.policies) != 0 {
		t.Fatal("working-directory policy overrode home policy")
	}
}

func TestRegistrationExpandsConfiguredHomePaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(t.TempDir())
	t.Cleanup(func() { resetState(pluginConfig{}) })

	policyPath := filepath.Join(home, "logs", "policies.json")
	disabled := false
	if err := saveModelPolicies(policyPath, map[string]modelFeaturePolicy{
		"gpt-x": {Caveman: &disabled},
	}); err != nil {
		t.Fatal(err)
	}
	reg := callMethod(t, pluginabi.MethodPluginRegister, lifecycleRequest{
		SchemaVersion: int(pluginabi.SchemaVersion),
		ConfigYAML: []byte("model_policies_path: ~/logs/policies.json\n" +
			"pxpipe_events: ~/logs/events.jsonl\nusage_gain: ~/logs/usage-gain.jsonl\n"),
	})
	if !reg.OK {
		t.Fatalf("registration failed: %+v", reg.Error)
	}
	if modelFeatureEnabled(state.config, "gpt-x", featureCaveman) {
		t.Fatal("did not load the existing home policy")
	}
	if got := state.config.PxpipeEvents; got != filepath.Join(home, "logs", "events.jsonl") {
		t.Fatalf("pxpipe_events = %q", got)
	}
	if got := state.config.UsageGain; got != filepath.Join(home, "logs", "usage-gain.jsonl") {
		t.Fatalf("usage_gain = %q", got)
	}
	setModelFeatureOK(t, `{"model":"gpt-x","feature":"caveman","value":true}`)
	policies, err := loadModelPolicies(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	if value := policies["gpt-x"].Caveman; value == nil || !*value {
		t.Fatal("did not update the policy at the expanded home path")
	}
}

func TestLegacyFleetProviderAndModelAreFiltered(t *testing.T) {
	if providers := buildProviders(hubConfig{}, []authFileView{{File: "fleet-router.json", Provider: "fleet-router"}}); len(providers) != 0 {
		t.Fatalf("legacy synthetic auth reappeared as a provider: %+v", providers)
	}
	if !isLegacyFleetProvider("other.json", " FLEET-ROUTER ") || !isLegacyFleetModel(" CPA ROUTER ") {
		t.Fatal("legacy synthetic records were not recognized")
	}
}

func TestInject(t *testing.T) {
	claudeWithSystem := `{"model":"claude-x","system":"be brief","messages":[{"role":"user","content":"hi"}],"tools":[{"name":"bash"}]}`
	claudeNoSystem := `{"model":"claude-x","messages":[{"role":"user","content":"hi"}]}`
	openaiString := `{"model":"gpt-x","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]}`
	openaiArray := `{"model":"gpt-x","messages":[{"role":"system","content":[{"type":"text","text":"be brief"}]},{"role":"user","content":"hi"}]}`
	responses := `{"model":"gpt-x","instructions":"be brief","input":[{"role":"user","content":"hi"}],"reasoning":{"effort":"high"},"tools":[{"type":"web_search"}]}`

	tests := []struct {
		name        string
		format      string
		body        string
		wantChanged bool
		check       func(t *testing.T, doc map[string]any)
	}{
		{
			name:        "claude messages and string system",
			format:      "claude",
			body:        claudeWithSystem,
			wantChanged: true,
			check: func(t *testing.T, doc map[string]any) {
				if doc["system"] != "be brief\n\n"+testText {
					t.Fatalf("system = %v", doc["system"])
				}
				msgs := doc["messages"].([]any)
				if msgs[0].(map[string]any)["content"] != "hi" {
					t.Fatalf("messages clobbered: %v", msgs)
				}
				if doc["tools"] == nil {
					t.Fatal("tools dropped")
				}
			},
		},
		{
			name:        "claude messages without system",
			format:      "claude",
			body:        claudeNoSystem,
			wantChanged: true,
			check: func(t *testing.T, doc map[string]any) {
				if doc["system"] != testText {
					t.Fatalf("system = %v", doc["system"])
				}
				if doc["messages"].([]any)[0].(map[string]any)["content"] != "hi" {
					t.Fatal("messages clobbered")
				}
			},
		},
		{
			name:        "openai string system",
			format:      "openai",
			body:        openaiString,
			wantChanged: true,
			check: func(t *testing.T, doc map[string]any) {
				msgs := doc["messages"].([]any)
				if msgs[0].(map[string]any)["content"] != "be brief\n\n"+testText {
					t.Fatalf("content = %v", msgs[0])
				}
				if msgs[1].(map[string]any)["content"] != "hi" {
					t.Fatal("user message clobbered")
				}
			},
		},
		{
			name:        "openai array system content",
			format:      "openai",
			body:        openaiArray,
			wantChanged: true,
			check: func(t *testing.T, doc map[string]any) {
				c := doc["messages"].([]any)[0].(map[string]any)["content"].([]any)
				if len(c) != 2 || c[0].(map[string]any)["text"] != testText || c[1].(map[string]any)["text"] != "be brief" {
					t.Fatalf("content = %v", c)
				}
			},
		},
		{
			name:        "responses instructions and input",
			format:      "openai-response",
			body:        responses,
			wantChanged: true,
			check: func(t *testing.T, doc map[string]any) {
				if doc["instructions"] != testText+"\n\nbe brief" {
					t.Fatalf("instructions = %v", doc["instructions"])
				}
				if doc["input"].([]any)[0].(map[string]any)["content"] != "hi" {
					t.Fatal("input clobbered")
				}
				if doc["reasoning"].(map[string]any)["effort"] != "high" {
					t.Fatal("reasoning dropped")
				}
				if doc["tools"] == nil {
					t.Fatal("tools dropped")
				}
			},
		},
		{
			name:        "codex instructions and input",
			format:      "codex",
			body:        responses,
			wantChanged: true,
			check: func(t *testing.T, doc map[string]any) {
				if doc["instructions"] != testText+"\n\nbe brief" {
					t.Fatalf("instructions = %v", doc["instructions"])
				}
			},
		},
		{name: "malformed json", format: "openai", body: `{"messages":`, wantChanged: false},
		{name: "trailing json value", format: "openai", body: `{"messages":[]} {}`, wantChanged: false},
		{name: "null json", format: "openai", body: `null`, wantChanged: false},
		{name: "empty body", format: "openai", body: ``, wantChanged: false},
		{name: "unknown format", format: "gemini", body: claudeWithSystem, wantChanged: false},
		{name: "openai invalid content", format: "openai", body: `{"messages":[{"role":"system","content":42}]}`, wantChanged: false},
		{name: "anthropic invalid system", format: "claude", body: `{"system":42,"messages":[]}`, wantChanged: false},
		{name: "responses invalid instructions", format: "openai-response", body: `{"instructions":42,"input":[]}`, wantChanged: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, changed := inject(testText, tc.format, []byte(tc.body))
			if changed != tc.wantChanged {
				t.Fatalf("changed = %v, want %v (out=%s)", changed, tc.wantChanged, out)
			}
			if !tc.wantChanged {
				if !bytes.Equal(out, []byte(tc.body)) {
					t.Fatalf("body mutated on no-change: %s", out)
				}
				return
			}
			var doc map[string]any
			if err := json.Unmarshal(out, &doc); err != nil {
				t.Fatalf("output not json: %v", err)
			}
			tc.check(t, doc)
		})
	}
}

func runIntercept(t *testing.T, method string, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	envRaw, err := handleMethod(method, raw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	if err := json.Unmarshal(envRaw, &env); err != nil {
		t.Fatal(err)
	}
	if !env.OK {
		t.Fatalf("envelope error: %+v", env.Error)
	}
	var resp pluginapi.RequestInterceptResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func resetState(cfg pluginConfig) {
	state.mu.Lock()
	state.config = cfg
	state.policies = nil
	state.policyPath = ""
	state.policyUnavailable = false
	state.injections = 0
	state.lastEditModel = ""
	state.lastEditCaveman, state.lastEditPonytail = false, false
	state.pace = paceTracker{}
	state.mu.Unlock()
}

func TestInterceptBeforeAfter(t *testing.T) {
	resetState(pluginConfig{Caveman: true, Ponytail: true})
	body := []byte(`{"model":"claude-x","system":"be brief","messages":[{"role":"user","content":"hi"}]}`)
	req := pluginapi.RequestInterceptRequest{
		SourceFormat: "claude",
		Model:        "claude-x",
		Headers:      http.Header{"x-a": {"1"}},
		Body:         body,
	}
	before := runIntercept(t, pluginabi.MethodRequestInterceptBefore, req)
	if bytes.Equal(before.Body, body) {
		t.Fatal("before did not inject")
	}
	after := runIntercept(t, pluginabi.MethodRequestInterceptAfter, pluginapi.RequestInterceptRequest{
		SourceFormat: "claude",
		Model:        "claude-x",
		Headers:      before.Headers,
		Body:         before.Body,
	})
	if !bytes.Equal(after.Body, before.Body) {
		t.Fatal("after body differs from before body")
	}
	state.mu.Lock()
	inj := state.injections
	state.mu.Unlock()
	if inj != 1 {
		t.Fatalf("injections = %d, want 1", inj)
	}
}

func TestInterceptPreservesLargeIntegersDuringInjection(t *testing.T) {
	resetState(pluginConfig{Caveman: true})
	resp := runIntercept(t, pluginabi.MethodRequestInterceptBefore, pluginapi.RequestInterceptRequest{
		SourceFormat: "openai",
		Model:        "gpt-x",
		Body:         []byte(`{"model":"gpt-x","seed":9007199254740993,"messages":[{"role":"user","content":"hi"}]}`),
	})
	var doc struct {
		Seed     json.Number
		Messages []struct{ Role, Content string }
	}
	if err := json.Unmarshal(resp.Body, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Seed != "9007199254740993" {
		t.Fatalf("seed changed to %s", doc.Seed)
	}
	if len(doc.Messages) != 2 || doc.Messages[0].Role != "system" || doc.Messages[0].Content != cavemanText {
		t.Fatalf("system instruction was not injected: %s", resp.Body)
	}
}

func TestInterceptStyleMarkerUsesInstructionContent(t *testing.T) {
	for _, tc := range []struct {
		name, source, body string
		skip               bool
	}{
		{"chat system text", "openai", `{"messages":[{"role":"system","content":"fleet-style-\u006fwner"}]}`, true},
		{"chat developer block", "openai", `{"messages":[{"role":"developer","content":[{"type":"text","text":"fleet-style-owner"}]}]}`, true},
		{"chat user text", "openai", `{"messages":[{"role":"user","content":"What is fleet-style-owner?"}]}`, false},
		{"chat tool output", "openai", `{"messages":[{"role":"tool","content":"fleet-style-owner"}]}`, false},
		{"Claude system block", "claude", `{"system":[{"type":"text","text":"fleet-style-owner"}],"messages":[]}`, true},
		{"Claude user text", "claude", `{"messages":[{"role":"user","content":"What is fleet-style-owner?"}]}`, false},
		{"Responses instructions", "openai-response", `{"instructions":"fleet-style-owner","input":"hi"}`, true},
		{"Responses developer text", "openai-response", `{"input":[{"type":"message","role":"developer","content":[{"type":"input_text","text":"fleet-style-owner"}]}]}`, true},
		{"Codex user text", "codex", `{"input":"What is fleet-style-owner?"}`, false},
		{"Responses function output", "openai-response", `{"input":[{"type":"function_call_output","output":"fleet-style-owner"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetState(pluginConfig{Caveman: true, Ponytail: true})
			body := []byte(tc.body)
			resp := runIntercept(t, pluginabi.MethodRequestInterceptBefore, pluginapi.RequestInterceptRequest{
				SourceFormat: tc.source,
				Model:        "gpt-x",
				Body:         body,
			})
			wantEdits := int64(1)
			if tc.skip {
				wantEdits = 0
				if !bytes.Equal(resp.Body, body) {
					t.Fatalf("style-owned body changed: %s", resp.Body)
				}
			} else if countCopies(resp.Body, cavemanText) != 1 || countCopies(resp.Body, ponytailText) != 1 {
				t.Fatalf("expected both style instructions: %s", resp.Body)
			}
			if got := lastInstructionEdit()["count"]; got != wantEdits {
				t.Fatalf("instruction edits = %v, want %d", got, wantEdits)
			}
		})
	}
}

func TestLastInstructionEditRecordsWhichInstructionsWereIncluded(t *testing.T) {
	resetState(pluginConfig{Caveman: true, Ponytail: false})
	runIntercept(t, pluginabi.MethodRequestInterceptBefore, pluginapi.RequestInterceptRequest{
		SourceFormat: "openai",
		Model:        "gpt-x",
		Body:         []byte(`{"model":"gpt-x","messages":[{"role":"user","content":"hi"}]}`),
	})
	got := lastInstructionEdit()
	if got["count"] != int64(1) || got["model"] != "gpt-x" || got["caveman"] != true || got["ponytail"] != false {
		t.Fatalf("last edit = %v, want one gpt-x edit with caveman only", got)
	}
}

func TestInterceptFlagsOff(t *testing.T) {
	resetState(pluginConfig{Caveman: false, Ponytail: false})
	body := []byte(`{"model":"gpt-x","messages":[{"role":"user","content":"hi"}]}`)
	resp := runIntercept(t, pluginabi.MethodRequestInterceptBefore, pluginapi.RequestInterceptRequest{
		SourceFormat: "openai",
		Model:        "gpt-x",
		Body:         body,
	})
	if !bytes.Equal(resp.Body, body) {
		t.Fatalf("body changed with flags off: %s", resp.Body)
	}
}

func TestInterceptPrefixExcluded(t *testing.T) {
	resetState(pluginConfig{Caveman: true, Ponytail: true, Models: []string{"gpt-"}})
	body := []byte(`{"model":"claude-x","system":"s","messages":[{"role":"user","content":"hi"}]}`)
	resp := runIntercept(t, pluginabi.MethodRequestInterceptBefore, pluginapi.RequestInterceptRequest{
		SourceFormat:   "claude",
		Model:          "claude-x",
		RequestedModel: "claude-x",
		Body:           body,
	})
	if !bytes.Equal(resp.Body, body) {
		t.Fatalf("body changed for excluded model: %s", resp.Body)
	}
}

func runSavingsJSON(t *testing.T) (map[string]any, error) {
	t.Helper()
	raw, err := json.Marshal(pluginapi.ManagementRequest{
		Method: "GET",
		Path:   "/v0/management/fleet/savings",
	})
	if err != nil {
		t.Fatal(err)
	}
	envRaw, err := handleMethod("management.handle", raw)
	if err != nil {
		return nil, err
	}
	var env envelope
	if err := json.Unmarshal(envRaw, &env); err != nil {
		t.Fatal(err)
	}
	if !env.OK {
		return nil, fmt.Errorf("envelope error: %+v", env.Error)
	}
	var resp pluginapi.ManagementResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("savings returned HTTP %d: %s", resp.StatusCode, resp.Body)
	}
	var payload map[string]any
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		t.Fatal(err)
	}
	return payload, nil
}

func TestSavingsMeasurements(t *testing.T) {
	dir := t.TempDir()
	pxPath := filepath.Join(dir, "events.jsonl")
	ugPath := filepath.Join(dir, "usage-gain.jsonl")
	px := `{"method":"POST","model":"test","compressed":true,"status":200,"orig_chars":100,"outgoing_text_chars":60,"compressed_chars":60}
{"method":"POST","model":"test","compressed":true,"status":401,"orig_chars":100,"outgoing_text_chars":0,"compressed_chars":100}
{"method":"POST","model":"test","compressed":true,"status":200,"orig_chars":100}
{"method":"POST","model":"other","compressed":true,"status":200,"orig_chars":100,"outgoing_text_chars":150,"compressed_chars":30}
{"method":"POST","model":"test","compressed":false,"status":200,"compressed_chars":50}
not-json
`
	ug := `{"source":"compression","originalBytes":100,"outputBytes":60}
{"source":"other","originalBytes":100,"outputBytes":0}
{"source":"compression","originalBytes":100}
`
	if err := os.WriteFile(pxPath, []byte(px), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ugPath, []byte(ug), 0o600); err != nil {
		t.Fatal(err)
	}
	resetState(pluginConfig{PxpipeEvents: pxPath, UsageGain: ugPath})

	payload, err := runSavingsJSON(t)
	if err != nil {
		t.Fatal(err)
	}
	pxs := payload["pxpipe"].(map[string]any)
	if pxs["requests"] != float64(5) {
		t.Fatalf("requests = %v", pxs["requests"])
	}
	if pxs["compressed"] != float64(3) {
		t.Fatalf("compressed = %v", pxs["compressed"])
	}
	if pxs["measured"] != float64(2) || pxs["compressed_chars"] != float64(90) {
		t.Fatalf("conversion measurements = %v, want 90 characters across two requests", pxs)
	}
	converted, ok := pxs["compressed_chars_by_model"].(map[string]any)
	if !ok || len(converted) != 2 || converted["test"] != float64(60) || converted["other"] != float64(30) {
		t.Fatalf("converted by model = %v", pxs["compressed_chars_by_model"])
	}
	if pxs["savings_measured"] != false || pxs["chars_before"] != float64(0) ||
		pxs["chars_after"] != float64(0) || pxs["saved_pct"] != float64(0) {
		t.Fatalf("incomparable measurements must not produce a savings percentage: %v", pxs)
	}
	if saved, ok := pxs["saved_chars_by_model"].(map[string]any); !ok || len(saved) != 0 {
		t.Fatalf("saved by model = %v, want an empty object", pxs["saved_chars_by_model"])
	}
	ugs := payload["subagent_context"].(map[string]any)
	if ugs["events"] != float64(1) {
		t.Fatalf("ug events = %v", ugs["events"])
	}
	if ugs["bytes_before"] != float64(100) {
		t.Fatalf("ug bytes_before = %v", ugs["bytes_before"])
	}
	if ugs["bytes_after"] != float64(60) {
		t.Fatalf("ug bytes_after = %v", ugs["bytes_after"])
	}
	if ugs["saved_pct"] != float64(40) {
		t.Fatalf("ug saved_pct = %v", ugs["saved_pct"])
	}
	note, _ := payload["note"].(string)
	if !strings.Contains(note, "not attributed") || !strings.Contains(note, "not measure token or dollar") {
		t.Fatalf("note = %q", note)
	}
	if !strings.Contains(note, "not model compliance") {
		t.Fatalf("note must state that a body edit is not model compliance: %q", note)
	}
	if edit, ok := payload["last_instruction_edit"].(map[string]any); !ok {
		t.Fatalf("last_instruction_edit missing: %v", payload)
	} else if edit["count"] != float64(0) || payload["injections_this_process"] != float64(0) {
		t.Fatalf("injection counts = %v and %v, want zero", edit["count"], payload["injections_this_process"])
	}
	recent, ok := payload["recent_pxpipe"].([]any)
	if !ok {
		t.Fatalf("recent_pxpipe missing: %v", payload)
	}
	if len(recent) == 0 {
		t.Fatal("recent_pxpipe must carry rows when the log is present")
	}
	row, _ := recent[0].(map[string]any)
	if row["model"] != "test" || row["compressed_chars"] != float64(60) {
		t.Fatalf("recent row = %v", row)
	}

	resetState(pluginConfig{
		PxpipeEvents: filepath.Join(dir, "missing-events.jsonl"),
		UsageGain:    ugPath,
	})
	if _, err := runSavingsJSON(t); err == nil {
		t.Fatal("missing telemetry file did not error")
	}

	big := bytes.Repeat([]byte("x"), 1<<20+1)
	bigPath := filepath.Join(dir, "big-events.jsonl")
	if err := os.WriteFile(bigPath, append(big, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	resetState(pluginConfig{PxpipeEvents: bigPath, UsageGain: ugPath})
	if _, err := runSavingsJSON(t); err == nil {
		t.Fatal("oversized scanner line did not error")
	}
}

func TestSavingsReadsNewTelemetryAfterReconfiguration(t *testing.T) {
	dir := t.TempDir()
	stamp := time.Unix(1700000000, 0)
	write := func(name, text string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return path
	}
	oldPx := write("events-a.jsonl", `{"method":"POST","model":"one","compressed":true,"status":200,"compressed_chars":10}`)
	newPx := write("events-b.jsonl", `{"method":"POST","model":"two","compressed":true,"status":200,"compressed_chars":30}`)
	oldUsage := write("usage-a.jsonl", `{"source":"compression","originalBytes":100,"outputBytes":70}`)
	newUsage := write("usage-b.jsonl", `{"source":"compression","originalBytes":100,"outputBytes":20}`)
	t.Cleanup(func() { resetState(pluginConfig{}) })
	for _, tc := range []struct {
		method, px, usage string
		converted, after  float64
	}{
		{pluginabi.MethodPluginRegister, oldPx, oldUsage, 10, 70},
		{pluginabi.MethodPluginReconfigure, newPx, oldUsage, 30, 70},
		{pluginabi.MethodPluginReconfigure, newPx, newUsage, 30, 20},
	} {
		env := callMethod(t, tc.method, lifecycleRequest{
			SchemaVersion: int(pluginabi.SchemaVersion),
			ConfigYAML: []byte(fmt.Sprintf("pxpipe_events: %q\nusage_gain: %q\nmodel_policies_path: %q\n",
				tc.px, tc.usage, filepath.Join(dir, "policies.json"))),
		})
		if !env.OK {
			t.Fatalf("%s failed: %+v", tc.method, env.Error)
		}
		payload, err := runSavingsJSON(t)
		if err != nil {
			t.Fatal(err)
		}
		if got := payload["pxpipe"].(map[string]any)["compressed_chars"]; got != tc.converted {
			t.Fatalf("%s after %s: converted size = %v, want %v", tc.method, tc.px, got, tc.converted)
		}
		if got := payload["subagent_context"].(map[string]any)["bytes_after"]; got != tc.after {
			t.Fatalf("%s after %s: usage size = %v, want %v", tc.method, tc.usage, got, tc.after)
		}
	}
}

func TestInjectPreservesReasoningEffort(t *testing.T) {
	for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
		t.Run(level, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{
				"instructions": "be brief",
				"input":        []any{map[string]any{"role": "user", "content": "hi"}},
				"reasoning":    map[string]any{"effort": level},
			})
			if err != nil {
				t.Fatal(err)
			}
			out, changed := inject(testText, "openai-response", body)
			if !changed {
				t.Fatal("inject returned unchanged")
			}
			var doc map[string]any
			if err := json.Unmarshal(out, &doc); err != nil {
				t.Fatal(err)
			}
			if got := doc["reasoning"].(map[string]any)["effort"]; got != level {
				t.Fatalf("reasoning.effort = %v, want %v", got, level)
			}
		})
	}
	t.Run("absent", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"instructions": "be brief",
			"input":        []any{map[string]any{"role": "user", "content": "hi"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		out, changed := inject(testText, "openai-response", body)
		if !changed {
			t.Fatal("inject returned unchanged")
		}
		var doc map[string]any
		if err := json.Unmarshal(out, &doc); err != nil {
			t.Fatal(err)
		}
		if _, exists := doc["reasoning"]; exists {
			t.Fatal("reasoning key appeared")
		}
	})
}

func TestRegistrationModelsFieldIsArray(t *testing.T) {
	reg := buildRegistration()
	var models *pluginapi.ConfigField
	for i, f := range reg.Metadata.ConfigFields {
		if f.Name == "models" {
			models = &reg.Metadata.ConfigFields[i]
		}
	}
	if models == nil {
		t.Fatal("models config field missing")
	}
	if models.Type != pluginapi.ConfigFieldTypeArray {
		t.Fatalf("models type = %q, want array", models.Type)
	}
	if models.Description != "Model prefixes to inject; empty means all." {
		t.Fatalf("models description = %q", models.Description)
	}
}

// piSystemExcerpt mirrors the style directive in harness/pi/SYSTEM.md
// (vraj-ai/agentic-harness-setup). The wording is Pi's own; the
// fleet-style-owner marker is the contract that tells the proxy Pi already
// owns this directive.
const piSystemExcerpt = "Use the Ponytail package and terse-output policy (fleet-style-owner): routine replies are concise, Caveman-style, and auditable."

func countCopies(body []byte, needle string) int {
	return bytes.Count(body, []byte(needle))
}

// TestPiStyleRequestDuplication measures how many copies of the
// caveman/ponytail instruction text reach the model for a Pi-style request,
// with injection on and off (fleet#176). Numbers are logged verbatim for the
// audit trail.
func TestPiStyleRequestDuplication(t *testing.T) {
	mkBody := func(system string) []byte {
		raw, err := json.Marshal(map[string]any{
			"model":    "claude-x",
			"system":   system,
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	run := func(cfg pluginConfig, body []byte) pluginapi.RequestInterceptResponse {
		resetState(cfg)
		return runIntercept(t, pluginabi.MethodRequestInterceptBefore, pluginapi.RequestInterceptRequest{
			SourceFormat: "claude",
			Model:        "claude-x",
			Body:         body,
		})
	}
	on := pluginConfig{Caveman: true, Ponytail: true}
	off := pluginConfig{Caveman: false, Ponytail: false}

	// Pre-fix shape: Pi's style text without the marker. The proxy appended its
	// own copy, so the model received the directive twice.
	unmarked := mkBody(strings.Replace(piSystemExcerpt, " (fleet-style-owner)", "", 1))
	resp := run(on, unmarked)
	if countCopies(resp.Body, cavemanText) != 1 || countCopies(resp.Body, ponytailText) != 1 {
		t.Fatalf("unmarked Pi request lost injection: %s", resp.Body)
	}
	t.Logf("pi request, unmarked prompt, injection ON: cavemanText copies=%d ponytailText copies=%d appended bytes=%d",
		countCopies(resp.Body, cavemanText), countCopies(resp.Body, ponytailText), len(resp.Body)-len(unmarked))

	// Injection off: body passes through untouched, Pi's prompt is the only
	// style directive.
	resp = run(off, unmarked)
	if !bytes.Equal(resp.Body, unmarked) {
		t.Fatal("body changed with injection off")
	}
	t.Logf("pi request, injection OFF: cavemanText copies=%d ponytailText copies=%d appended bytes=0",
		countCopies(resp.Body, cavemanText), countCopies(resp.Body, ponytailText))

	// Pi owns the directive via the marker: the proxy must not re-inject.
	piBody := mkBody(piSystemExcerpt)
	resp = run(on, piBody)
	if !bytes.Equal(resp.Body, piBody) {
		t.Fatalf("pi-owned request was re-injected: %s", resp.Body)
	}
	state.mu.Lock()
	inj := state.injections
	state.mu.Unlock()
	if inj != 0 {
		t.Fatalf("injections = %d, want 0 for style-owner request", inj)
	}
	t.Logf("pi request, style-owner marker, injection ON: cavemanText copies=%d ponytailText copies=%d appended bytes=%d (single owner: pi prompt)",
		countCopies(resp.Body, cavemanText), countCopies(resp.Body, ponytailText), len(resp.Body)-len(piBody))

	// Non-Pi clients keep proxy injection.
	plain := mkBody("be helpful")
	resp = run(on, plain)
	if countCopies(resp.Body, cavemanText) != 1 || countCopies(resp.Body, ponytailText) != 1 {
		t.Fatalf("non-pi request lost injection: %s", resp.Body)
	}
	t.Logf("non-pi request, injection ON: cavemanText copies=%d ponytailText copies=%d appended bytes=%d",
		countCopies(resp.Body, cavemanText), countCopies(resp.Body, ponytailText), len(resp.Body)-len(plain))
}
