// fleet plugin: injects caveman + ponytail instructions into every routed
// request, and exposes Fleet management data for the native React console.
package main

/*
#include <stdint.h>
#include <stdlib.h>

#include "hostapi.h"

typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);

*/
import "C"

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	pluginabi "github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	pluginapi "github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if plugin == nil {
		return 1
	}
	C.fleet_host_store(host)
	plugin.abi_version = C.uint32_t(pluginabi.ABIVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) C.int {
	if response != nil {
		response.ptr = nil
		response.len = 0
	}
	if method == nil {
		writeResponse(response, errorEnvelope("invalid_method", "method is required"))
		return 1
	}
	raw, errHandle := handleMethod(C.GoString(method), C.GoBytes(unsafe.Pointer(request), C.int(requestLen)))
	if errHandle != nil {
		writeResponse(response, errorEnvelope("plugin_error", errHandle.Error()))
		return 1
	}
	writeResponse(response, raw)
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, len C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
	_ = len
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {}

// ---------------------------------------------------------------------------
// config

type pluginConfig struct {
	Caveman           bool             `yaml:"caveman"`
	Ponytail          bool             `yaml:"ponytail"`
	ClientTools       clientToolConfig `yaml:"client_tools"`
	Models            []string         `yaml:"models"` // model prefixes to inject; empty = all
	ModelPoliciesPath string           `yaml:"model_policies_path"`
	PxpipeEvents      string           `yaml:"pxpipe_events"`  // events.jsonl path
	UsageGain         string           `yaml:"usage_gain"`     // pi usage-gain.jsonl path
	PxpipeEnabled     bool             `yaml:"pxpipe_enabled"` // route eligible bodies through the pxpipe transform shim
	PxpipeURL         string           `yaml:"pxpipe_url"`     // pxpipe-transform shim base URL
}

var state = struct {
	mu                                sync.Mutex
	config                            pluginConfig
	policies                          map[string]modelFeaturePolicy
	policyPath                        string
	policyUnavailable                 bool
	injections                        int64
	quota                             quotaSource
	pace                              paceTracker
	lastEditModel                     string
	lastEditCaveman, lastEditPonytail bool
	quotaCache                        struct {
		at       time.Time
		snap     map[string]providerQuota
		err      error
		fetching bool
	}
}{}

type lifecycleRequest struct {
	SchemaVersion int    `json:"schema_version"`
	ConfigYAML    []byte `json:"config_yaml"`
}

func configure(raw []byte) error {
	var req lifecycleRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return err
		}
	}
	cfg := pluginConfig{
		Caveman:  true,
		Ponytail: true,
	}
	if len(req.ConfigYAML) > 0 {
		if err := yaml.Unmarshal(req.ConfigYAML, &cfg); err != nil {
			return err
		}
	}
	home, homeErr := os.UserHomeDir()
	if cfg.PxpipeEvents == "" {
		cfg.PxpipeEvents = filepath.Join(home, ".pxpipe", "events.jsonl")
	}
	if cfg.UsageGain == "" {
		cfg.UsageGain = filepath.Join(home, ".pi", "agent", "usage-gain.jsonl")
	}
	if cfg.ModelPoliciesPath == "" {
		cfg.ModelPoliciesPath = filepath.Join(home, ".cli-proxy-api", "fleet-policies.json")
	}
	configuredPolicyPath := cfg.ModelPoliciesPath
	for _, path := range []*string{&cfg.PxpipeEvents, &cfg.UsageGain, &cfg.ModelPoliciesPath} {
		slashPath := filepath.ToSlash(*path)
		if slashPath == "~" || strings.HasPrefix(slashPath, "~/") {
			if homeErr != nil {
				return fmt.Errorf("expand Fleet configuration path: %w", homeErr)
			}
			*path = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(slashPath, "~"), "/"))
		}
	}
	if cfg.PxpipeURL == "" {
		cfg.PxpipeURL = "http://127.0.0.1:47822"
	}
	policyPath := cfg.ModelPoliciesPath
	if configuredPolicyPath != policyPath {
		if _, err := os.Stat(policyPath); os.IsNotExist(err) {
			// Keep using existing overrides until the operator moves them.
			if _, err := os.Lstat(configuredPolicyPath); !os.IsNotExist(err) {
				policyPath = configuredPolicyPath
			}
		}
	}
	policies, err := loadModelPolicies(policyPath)
	// A registration error would leave the host serving without grant checks.
	state.mu.Lock()
	state.policyUnavailable = err != nil
	state.config = cfg
	state.policies = policies
	state.policyPath = policyPath
	state.mu.Unlock()
	return nil
}

// ---------------------------------------------------------------------------
// instruction injection

const cavemanText = "Reply in ultra-compressed technical English: drop filler, articles, and pleasantries while keeping full technical accuracy. Never compress security warnings, irreversible-action confirmations, or multi-step instructions."

const ponytailText = "Choose the laziest solution that actually works: prefer deletion and minimal diffs, no speculative abstraction, no boilerplate. Mark deliberate simplifications with a `ponytail:` comment naming the ceiling and upgrade path."

// styleOwnerMarker marks a request whose system prompt already owns the
// caveman/ponytail style directive (Pi's SYSTEM.md carries it). The proxy
// skips re-injecting so the model sees one copy of the directive.
const styleOwnerMarker = "fleet-style-owner"

// instructionsForModel resolves the policy once and returns the text together
// with which instructions it holds, so reported flags match the inserted body.
func instructionsForModel(cfg pluginConfig, model string) (text string, caveman, ponytail bool) {
	parts := make([]string, 0, 2)
	if caveman = modelFeatureEnabled(cfg, model, featureCaveman); caveman {
		parts = append(parts, cavemanText)
	}
	if ponytail = modelFeatureEnabled(cfg, model, featurePonytail); ponytail {
		parts = append(parts, ponytailText)
	}
	return strings.Join(parts, "\n\n"), caveman, ponytail
}

func modelAllowed(model string, prefixes []string) bool {
	if len(prefixes) == 0 {
		return true
	}
	for _, p := range prefixes {
		if strings.HasPrefix(model, p) {
			return true
		}
	}
	return false
}

// inject adds text to the request's system context according to its source format.
func inject(text, format string, body []byte) ([]byte, bool) {
	if text == "" || len(body) == 0 {
		return body, false
	}
	var doc map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if decoder.Decode(&doc) != nil || doc == nil || len(bytes.Trim(body[decoder.InputOffset():], " \t\r\n")) != 0 {
		return body, false
	}
	var out []byte
	var changed bool
	switch format {
	case "openai":
		if hasStyleOwnerMessage(doc["messages"]) {
			return body, false
		}
		out, changed = injectOpenAI(text, doc)
	case "claude":
		if hasStyleOwnerText(doc["system"]) {
			return body, false
		}
		out, changed = injectAnthropic(text, doc)
	case "openai-response", "codex":
		if hasStyleOwnerText(doc["instructions"]) || hasStyleOwnerMessage(doc["input"]) {
			return body, false
		}
		out, changed = injectResponses(text, doc)
	default:
		return body, false
	}
	if !changed {
		return body, false
	}
	return out, true
}

func hasStyleOwnerMessage(value any) bool {
	messages, _ := value.([]any)
	for _, item := range messages {
		message, _ := item.(map[string]any)
		role, _ := message["role"].(string)
		kind, _ := message["type"].(string)
		if (role == "system" || role == "developer") && (kind == "" || kind == "message") &&
			hasStyleOwnerText(message["content"]) {
			return true
		}
	}
	return false
}

func hasStyleOwnerText(value any) bool {
	switch content := value.(type) {
	case string:
		return strings.Contains(content, styleOwnerMarker)
	case []any:
		for _, item := range content {
			block, _ := item.(map[string]any)
			switch block["type"] {
			case "text", "input_text":
				text, _ := block["text"].(string)
				if strings.Contains(text, styleOwnerMarker) {
					return true
				}
			}
		}
	}
	return false
}

func injectOpenAI(text string, doc map[string]any) ([]byte, bool) {
	msgs, ok := doc["messages"].([]any)
	if !ok {
		return nil, false
	}
	if len(msgs) > 0 {
		if first, ok := msgs[0].(map[string]any); ok && first["role"] == "system" {
			switch c := first["content"].(type) {
			case string:
				first["content"] = c + "\n\n" + text
			case []any:
				first["content"] = append([]any{map[string]any{"type": "text", "text": text}}, c...)
			default:
				return nil, false
			}
			return marshalDoc(doc)
		}
	}
	doc["messages"] = append([]any{map[string]any{"role": "system", "content": text}}, msgs...)
	return marshalDoc(doc)
}

func injectAnthropic(text string, doc map[string]any) ([]byte, bool) {
	switch s := doc["system"].(type) {
	case string:
		doc["system"] = s + "\n\n" + text
	case []any:
		doc["system"] = append([]any{map[string]any{"type": "text", "text": text}}, s...)
	case nil:
		doc["system"] = text
	default:
		return nil, false
	}
	return marshalDoc(doc)
}

func injectResponses(text string, doc map[string]any) ([]byte, bool) {
	if v, exists := doc["instructions"]; exists && v != nil {
		ins, ok := v.(string)
		if !ok {
			return nil, false
		}
		doc["instructions"] = text + "\n\n" + ins
		return marshalDoc(doc)
	}
	doc["instructions"] = text
	return marshalDoc(doc)
}

func marshalDoc(doc map[string]any) ([]byte, bool) {
	raw, err := json.Marshal(doc)
	return raw, err == nil
}

// ---------------------------------------------------------------------------
// rpc dispatch

// handleMethod recovers panics: a panic crossing the cgo boundary aborts the
// whole host process, not just this call.
func handleMethod(method string, request []byte) (out []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, err = nil, fmt.Errorf("panic in %s: %v", method, r)
		}
	}()
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		if err := configure(request); err != nil {
			return nil, err
		}
		return okEnvelope(buildRegistration())
	case pluginabi.MethodRequestInterceptBefore:
		return intercept(request)
	case pluginabi.MethodRequestInterceptAfter:
		return interceptAfter(request)
	case pluginabi.MethodRequestComplete:
		return handleRequestComplete(request)
	case pluginabi.MethodUsageHandle:
		return handleUsage(request)
	case pluginabi.MethodResponseInterceptAfter:
		return interceptModelsResponse(request)
	case "management.register":
		return okEnvelopeJSON(`{"routes":[
			{"Method":"GET","Path":"/fleet/state"},
			{"Method":"GET","Path":"/fleet/savings"},
			{"Method":"GET","Path":"/fleet/todos"},
			{"Method":"GET","Path":"/fleet/keys"},
			{"Method":"POST","Path":"/fleet/keys"},
			{"Method":"PATCH","Path":"/fleet/keys"},
			{"Method":"DELETE","Path":"/fleet/keys"},
			{"Method":"POST","Path":"/fleet/keys/adopt"},
			{"Method":"POST","Path":"/fleet/pxpipe/scope"},
			{"Method":"POST","Path":"/fleet/pxpipe/scope/toggle"},
			{"Method":"POST","Path":"/fleet/pxpipe/compression"},
			{"Method":"POST","Path":"/fleet/features"}
		],"resources":[
			{"Path":"/hub","Menu":"","Description":"Legacy route to the Fleet console."},
			{"Path":"/keys","Menu":"","Description":"Legacy route to Fleet access."},
			{"Path":"/savings","Menu":"","Description":"Legacy route to Fleet activity."},
			{"Path":"/router","Menu":"","Description":"Legacy route to the Fleet console."}
		]}`)
	case "management.handle":
		var req struct {
			pluginapi.ManagementRequest
			HostCallbackID string `json:"host_callback_id"`
		}
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, err
		}
		if req.Headers == nil {
			req.Headers = make(http.Header)
		}
		req.Headers.Set(callbackMetadata, req.HostCallbackID)
		return managementDispatch(&req.ManagementRequest)
	default:
		return errorEnvelope("unknown_method", "unknown method: "+method), nil
	}
}

type registrationCapability struct {
	RequestInterceptor     bool     `json:"request_interceptor"`
	ResponseInterceptor    bool     `json:"response_interceptor"`
	RequestLifecyclePlugin bool     `json:"request_lifecycle_plugin"`
	UsagePlugin            bool     `json:"usage_plugin"`
	ManagementAPI          bool     `json:"management_api"`
	ModelRegistrar         bool     `json:"model_registrar"`
	AuthProvider           bool     `json:"auth_provider"`
	Executor               bool     `json:"executor"`
	ExecutorModelScope     string   `json:"executor_model_scope,omitempty"`
	ExecutorInputFormats   []string `json:"executor_input_formats,omitempty"`
	ExecutorOutputFormats  []string `json:"executor_output_formats,omitempty"`
}

type pluginRegistration struct {
	SchemaVersion uint32                 `json:"schema_version"`
	Metadata      pluginapi.Metadata     `json:"metadata"`
	Capabilities  registrationCapability `json:"capabilities"`
}

func buildRegistration() pluginRegistration {
	return pluginRegistration{
		SchemaVersion: pluginabi.SchemaVersion,
		Metadata: pluginapi.Metadata{
			Name:             "fleet",
			Version:          "0.1.0",
			Author:           "vraj",
			GitHubRepository: "https://github.com/vraj-ai/CLIProxyAPI",
			ConfigFields: []pluginapi.ConfigField{
				{Name: "caveman", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Inject caveman compressed-reply instruction into routed requests."},
				{Name: "ponytail", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Inject ponytail lazy-solution instruction into routed requests."},
				{Name: "models", Type: pluginapi.ConfigFieldTypeArray, Description: "Model prefixes to inject; empty means all."},
				{Name: "pxpipe_enabled", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Route in-scope request bodies through the pxpipe transform shim so the cliproxyapi link includes pxpipe."},
				{Name: "pxpipe_url", Type: pluginapi.ConfigFieldTypeString, Description: "pxpipe-transform shim base URL (default http://127.0.0.1:47822)."},
				{Name: "client_tools", Type: pluginapi.ConfigFieldTypeObject, Description: "Opt-in client layers. Headroom is a local context proxy and RTK rewrites shell output."},
				{Name: "model_policies_path", Type: pluginapi.ConfigFieldTypeString, Description: "Private path for exact-model feature overrides."},
			},
		},
		Capabilities: registrationCapability{
			RequestInterceptor:     true,
			ResponseInterceptor:    true,
			RequestLifecyclePlugin: true,
			UsagePlugin:            true,
			ManagementAPI:          true,
		},
	}
}

type fleetRequestInterceptRequest struct {
	pluginapi.RequestInterceptRequest
	AuthenticatedPrincipalHash *string
}

func intercept(raw []byte) ([]byte, error) {
	var req fleetRequestInterceptRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if raw, hit, err := requestDenial(req); hit || err != nil {
		return raw, err
	}
	state.mu.Lock()
	cfg := state.config
	state.pace.markRunning(req.RequestID, req.Model)
	state.mu.Unlock()
	body := pxpipeTransform(cfg, req.SourceFormat, req.Model, req.Body)
	if modelAllowed(req.Model, cfg.Models) || modelAllowed(req.RequestedModel, cfg.Models) {
		// Resolved before locking: modelFeatureEnabled takes state.mu.
		text, caveman, ponytail := instructionsForModel(cfg, req.Model)
		if injected, ok := inject(text, req.SourceFormat, body); ok {
			body = injected
			state.mu.Lock()
			state.injections++
			state.lastEditModel = req.Model
			state.lastEditCaveman, state.lastEditPonytail = caveman, ponytail
			state.mu.Unlock()
		}
	}
	return okEnvelope(pluginapi.RequestInterceptResponse{Headers: req.Headers, Body: body})
}

func interceptAfter(raw []byte) ([]byte, error) {
	var req fleetRequestInterceptRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if rawOut, hit, err := requestDenial(req); hit || err != nil {
		return rawOut, err
	}
	return okEnvelope(pluginapi.RequestInterceptResponse{Headers: req.Headers, Body: req.Body})
}

func requestDenial(req fleetRequestInterceptRequest) ([]byte, bool, error) {
	state.mu.Lock()
	unavailable := state.policyUnavailable
	state.mu.Unlock()
	statusCode, responseBody := http.StatusForbidden, deniedModelBody
	if req.AuthenticatedPrincipalHash == nil {
		statusCode = http.StatusServiceUnavailable
		responseBody = []byte(`{"error":{"message":"Install the matching CLIProxyAPI host and Fleet plugin together.","type":"server_error","code":"fleet_host_upgrade_required"}}`)
	} else if unavailable {
		statusCode = http.StatusServiceUnavailable
		responseBody = []byte(`{"error":{"message":"Check the Fleet model policy file and reload configuration.","type":"server_error","code":"fleet_policy_unavailable"}}`)
	} else {
		if raw, hit, err := terminateUnusable(req.RequestInterceptRequest); hit || err != nil {
			return raw, hit, err
		}
		if grantAllowsRequest(*req.AuthenticatedPrincipalHash, req.RequestInterceptRequest) {
			return nil, false, nil
		}
	}
	raw, err := okEnvelope(pluginapi.RequestInterceptResponse{
		Headers:         req.Headers,
		Body:            req.Body,
		Terminate:       true,
		StatusCode:      statusCode,
		ResponseHeaders: http.Header{"Content-Type": []string{"application/json"}},
		ResponseBody:    responseBody,
	})
	return raw, true, err
}

func interceptModelsResponse(raw []byte) ([]byte, error) {
	var req struct {
		pluginapi.ResponseInterceptRequest
		AuthenticatedPrincipalHash *string
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	resp := pluginapi.ResponseInterceptResponse{Headers: req.ResponseHeaders, Body: req.Body}
	catalog := req.ModelCatalog
	if req.AuthenticatedPrincipalHash == nil && req.Model == "" && req.RequestedModel == "" {
		// Older hosts leave both model fields empty when intercepting a catalog.
		catalog = true
	}
	if catalog {
		allow := func(string) bool { return false }
		if req.AuthenticatedPrincipalHash != nil {
			if grant, err := grantForHash(*req.AuthenticatedPrincipalHash); err == nil {
				allow = func(id string) bool { return allowServedModel(id, grant) }
			}
		}
		resp.Body = filterModelList(req.Body, req.SourceFormat, allow)
	}
	return okEnvelope(resp)
}

// ---------------------------------------------------------------------------
// savings resource

type pxEvent struct {
	Method            string `json:"method"`
	Model             string `json:"model"`
	Compressed        bool   `json:"compressed"`
	Status            int    `json:"status"`
	OrigChars         *int64 `json:"orig_chars"`
	OutgoingTextChars *int64 `json:"outgoing_text_chars"`
	CompressedChars   int64  `json:"compressed_chars"`
	InputTokens       int64  `json:"input_tokens"`
	OutputTokens      int64  `json:"output_tokens"`
}

type ugEvent struct {
	Source        string `json:"source"`
	OriginalBytes *int64 `json:"originalBytes"`
	OutputBytes   *int64 `json:"outputBytes"`
}

// lastInstructionEdit reports the process injection count and the model whose
// body was edited most recently, with which instructions that edit included. A body edit is not model compliance.
func lastInstructionEdit() map[string]any {
	state.mu.Lock()
	defer state.mu.Unlock()
	return map[string]any{"count": state.injections, "model": state.lastEditModel, "caveman": state.lastEditCaveman, "ponytail": state.lastEditPonytail}
}

// recentPxpipeRows returns the tail of the pxpipe event log as proof rows.
// The log is local telemetry; no credential material is read.
func recentPxpipeRows(path string) []map[string]any {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	rows := make([]map[string]any, 0, 12)
	for sc.Scan() {
		var e pxEvent
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.Method != "POST" {
			continue
		}
		row := map[string]any{
			"model":      e.Model,
			"status":     e.Status,
			"compressed": e.Compressed,
		}
		if e.OrigChars != nil {
			row["orig_chars"] = *e.OrigChars
		}
		if e.OutgoingTextChars != nil {
			row["outgoing_text_chars"] = *e.OutgoingTextChars
		}
		if e.CompressedChars > 0 {
			row["compressed_chars"] = e.CompressedChars
		}
		rows = append(rows, row)
		if len(rows) > 10 {
			rows = rows[len(rows)-10:]
		}
	}
	if sc.Err() != nil || len(rows) == 0 {
		return nil
	}
	return rows
}

type pxStats struct {
	Requests               int64            `json:"requests"`
	Compressed             int64            `json:"compressed"`
	Measured               int64            `json:"measured"`
	CompressedChars        int64            `json:"compressed_chars"`
	CompressedCharsByModel map[string]int64 `json:"compressed_chars_by_model"`
	InputTokens            int64            `json:"input_tokens"`
	OutputTokens           int64            `json:"output_tokens"`

	// Existing clients expect these fields. pxpipe does not log comparable
	// before and after character totals, so they carry no measured reduction.
	SavingsMeasured   bool             `json:"savings_measured"`
	CharsBefore       int64            `json:"chars_before"`
	CharsAfter        int64            `json:"chars_after"`
	SavedPct          float64          `json:"saved_pct"`
	SavedCharsByModel map[string]int64 `json:"saved_chars_by_model"`
}

type ugStats struct {
	Events   int64   `json:"events"`
	Before   int64   `json:"bytes_before"`
	After    int64   `json:"bytes_after"`
	SavedPct float64 `json:"saved_pct"`
}

var savingsMemo struct {
	mu    sync.Mutex
	pxKey savingsFileKey
	ugKey savingsFileKey
	px    pxStats
	ug    ugStats
}

type savingsFileKey struct {
	path       string
	modifiedAt time.Time
	size       int64
}

func fileKey(path string) savingsFileKey {
	st, err := os.Stat(path)
	if err != nil {
		return savingsFileKey{}
	}
	return savingsFileKey{path: path, modifiedAt: st.ModTime(), size: st.Size()}
}

func savingsJSON() ([]byte, error) {
	state.mu.Lock()
	cfg := state.config
	state.mu.Unlock()
	px, ug, err := loadSavings(cfg)
	if err != nil {
		return nil, err
	}
	lastEdit := lastInstructionEdit()
	payload := map[string]any{
		"pxpipe":                  px,
		"subagent_context":        ug,
		"injections_this_process": lastEdit["count"],
		"last_instruction_edit":   lastEdit,
		"recent_pxpipe":           recentPxpipeRows(cfg.PxpipeEvents),
		"note":                    "Historical local logs, not attributed to this proxy route. Pxpipe records text converted to images. Comparable before and after sizes are unavailable. Character and byte totals do not measure token or dollar savings. Injection counts record body edits, not model compliance.",
	}
	return jsonResp(payload, http.StatusOK)
}

func loadSavings(cfg pluginConfig) (pxStats, ugStats, error) {
	pxKey, ugKey := fileKey(cfg.PxpipeEvents), fileKey(cfg.UsageGain)
	savingsMemo.mu.Lock()
	if pxKey.path != "" && ugKey.path != "" && pxKey == savingsMemo.pxKey && ugKey == savingsMemo.ugKey {
		px, ug := savingsMemo.px, savingsMemo.ug
		savingsMemo.mu.Unlock()
		return px, ug, nil
	}
	savingsMemo.mu.Unlock()

	px := pxStats{
		CompressedCharsByModel: map[string]int64{},
		SavedCharsByModel:      map[string]int64{},
	}

	if f, err := os.Open(cfg.PxpipeEvents); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var e pxEvent
			if json.Unmarshal(sc.Bytes(), &e) != nil || e.Method != "POST" {
				continue
			}
			px.Requests++
			px.InputTokens += e.InputTokens
			px.OutputTokens += e.OutputTokens
			if e.Compressed && e.Status >= 200 && e.Status < 300 {
				px.Compressed++
				if e.CompressedChars > 0 {
					px.Measured++
					px.CompressedChars += e.CompressedChars
					px.CompressedCharsByModel[e.Model] += e.CompressedChars
				}
			}
		}
		errScan := sc.Err()
		errClose := f.Close()
		if errScan != nil || errClose != nil {
			return pxStats{}, ugStats{}, fmt.Errorf("telemetry read failed; measurements unavailable")
		}
	} else {
		return pxStats{}, ugStats{}, fmt.Errorf("telemetry unavailable; measurements not reported")
	}

	ug := ugStats{}
	if f, err := os.Open(cfg.UsageGain); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var e ugEvent
			if json.Unmarshal(sc.Bytes(), &e) != nil || e.Source != "compression" || e.OriginalBytes == nil || e.OutputBytes == nil || *e.OriginalBytes <= 0 || *e.OutputBytes < 0 {
				continue
			}
			ug.Events++
			ug.Before += *e.OriginalBytes
			ug.After += *e.OutputBytes
		}
		errScan := sc.Err()
		errClose := f.Close()
		if errScan != nil || errClose != nil {
			return pxStats{}, ugStats{}, fmt.Errorf("telemetry read failed; measurements unavailable")
		}
	} else {
		return pxStats{}, ugStats{}, fmt.Errorf("telemetry unavailable; measurements not reported")
	}
	if ug.Before > 0 {
		ug.SavedPct = float64(ug.Before-ug.After) / float64(ug.Before) * 100
	}
	savingsMemo.mu.Lock()
	savingsMemo.pxKey, savingsMemo.ugKey = pxKey, ugKey
	savingsMemo.px, savingsMemo.ug = px, ug
	savingsMemo.mu.Unlock()
	return px, ug, nil
}

// ---------------------------------------------------------------------------
// envelope helpers

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	Retryable  bool   `json:"retryable,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

func okEnvelope(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{OK: true, Result: raw})
}

func okEnvelopeJSON(result string) ([]byte, error) {
	return json.Marshal(envelope{OK: true, Result: json.RawMessage(result)})
}

func errorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: code, Message: message}})
	return raw
}

func writeResponse(response *C.cliproxy_buffer, raw []byte) {
	if response == nil || len(raw) == 0 {
		return
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
}
