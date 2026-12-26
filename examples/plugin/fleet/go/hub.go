package main

// hub.go: the fleet control plane. One page, one state endpoint, and the
// write relays that need a server-side hop (pxpipe's dashboard API is not
// CORS-enabled, so the plugin relays through host.http.do).
//
// State the plugin owns directly: plugin flags, pxpipe scope (config.json + live),
// quota (openusage), provider inventory
// (config.yaml + auth files, metadata only). Writes the plugin cannot do
// itself (provider toggles, its own config) stay on the key-gated core
// management API — the page calls those with the user's management key.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	pluginapi "github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const (
	pxpipeProxyURL      = "http://127.0.0.1:47821"
	pxpipeConfigPath    = ".config/pxpipe/config.json"
	pxpipeRemovalsFile  = "fleet-pending-removals.json"
	legacyFleetProvider = "fleet-router"
	legacyFleetModel    = "cpa router"
)

func isLegacyFleetProvider(filename, provider string) bool {
	return filename == legacyFleetProvider+".json" || strings.EqualFold(strings.TrimSpace(provider), legacyFleetProvider)
}

func isLegacyFleetModel(model string) bool {
	return strings.EqualFold(strings.TrimSpace(model), legacyFleetModel)
}

// ---------------------------------------------------------------------------
// state

type hubProvider struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"` // "oauth" | "compat" | "plugin"
	Disabled bool     `json:"disabled"`
	Models   []string `json:"models"`
	Detail   string   `json:"detail,omitempty"`
	PatchKey string   `json:"patch_key,omitempty"`
}

type hubQuotaResource struct {
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	Remaining float64  `json:"remaining"`
	Limit     float64  `json:"limit"`
	UsedFrac  float64  `json:"used_frac"`
	PacedFrac *float64 `json:"elapsed_frac,omitempty"`
	Paced     bool     `json:"paced"`
	ResetsAt  string   `json:"resets_at,omitempty"`
}

type hubQuotaProvider struct {
	Name      string             `json:"name"`
	Plan      string             `json:"plan"`
	Stale     bool               `json:"stale"`
	Resources []hubQuotaResource `json:"resources"`
}

type hubPxpipe struct {
	ProxyURL    string   `json:"proxy_url"`
	Reachable   bool     `json:"reachable"`
	Compressing *bool    `json:"compressing,omitempty"`
	Scope       []string `json:"scope"`
	ScopeSource string   `json:"scope_source"` // "config.json" | "env" | "default"
	ShimURL     string   `json:"shim_url"`
	ShimEnabled bool     `json:"shim_enabled"`
	ShimUp      bool     `json:"shim_up"`
}

type hubFlags struct {
	Caveman  bool `json:"caveman"`
	Ponytail bool `json:"ponytail"`
	Pxpipe   bool `json:"pxpipe"`
}

type hubState struct {
	GeneratedAt string             `json:"generated_at"`
	Link        string             `json:"link"`
	Flags       hubFlags           `json:"flags"`
	Providers   []hubProvider      `json:"providers"`
	Models      []string           `json:"models"`
	Quota       []hubQuotaProvider `json:"quota"`
	Pace        paceView           `json:"pace"`
	Pxpipe      hubPxpipe          `json:"pxpipe"`
	Features    hubFeatureState    `json:"features"`
	Keys        []publicGrant      `json:"keys"`
}

// hubConfig mirrors the provider fields the hub reads from config.yaml.
type hubConfig struct {
	OAuthExcluded map[string][]string `yaml:"oauth-excluded-models"`
	Compat        []struct {
		Name     string `yaml:"name"`
		Prefix   string `yaml:"prefix"`
		Disabled bool   `yaml:"disabled"`
		Models   []struct {
			Name  string `yaml:"name"`
			Alias string `yaml:"alias"`
		} `yaml:"models"`
	} `yaml:"openai-compatibility"`
}

func loadHubConfig() hubConfig {
	var out hubConfig
	home, _ := os.UserHomeDir()
	raw, err := os.ReadFile(filepath.Join(home, ".cli-proxy-api", "config.yaml"))
	if err != nil {
		return out
	}
	_ = yaml.Unmarshal(raw, &out)
	return out
}

// authFileView is the read-only view of a file-backed auth. Only the provider
// type, model ids, and disabled flag are extracted — credential material
// never leaves the file. File is the on-disk name, the PATCH key for
// /auth-files/status.
type authFileView struct {
	File     string `json:"-"`
	Provider string `json:"type"`
	Disabled bool   `json:"disabled"`
	Models   []struct {
		ID string `json:"id"`
	} `json:"models"`
}

func listAuthFiles() []authFileView {
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".cli-proxy-api")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []authFileView
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || e.Name() == legacyFleetProvider+".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var v authFileView
		if json.Unmarshal(raw, &v) != nil || v.Provider == "" || isLegacyFleetProvider(e.Name(), v.Provider) {
			continue
		}
		v.File = e.Name()
		out = append(out, v)
	}
	return out
}

func maskAuthFile(name string) string {
	at := strings.Index(name, "@")
	if at >= 2 {
		return name[:2] + "…@" + name[at+1:]
	}
	if strings.HasSuffix(name, ".json") {
		return strings.TrimSuffix(name, ".json")
	}
	return name
}

func buildProviders(cfg hubConfig, auths []authFileView) []hubProvider {
	out := []hubProvider{}
	excludedAll := map[string]bool{}
	for p, pats := range cfg.OAuthExcluded {
		for _, pat := range pats {
			if strings.TrimSpace(pat) == "*" {
				excludedAll[p] = true
			}
		}
	}
	for _, a := range auths {
		if isLegacyFleetProvider(a.File, a.Provider) {
			continue
		}
		models := make([]string, 0, len(a.Models))
		for _, m := range a.Models {
			if m.ID != "" {
				models = append(models, m.ID)
			}
		}
		out = append(out, hubProvider{
			Name: a.Provider, Kind: "oauth",
			Disabled: a.Disabled || excludedAll[a.Provider],
			Models:   models, Detail: maskAuthFile(a.File), PatchKey: a.File,
		})
	}
	for _, c := range cfg.Compat {
		if isLegacyFleetProvider("", c.Name) {
			continue
		}
		models := make([]string, 0, len(c.Models))
		for _, m := range c.Models {
			id := m.Alias
			if id == "" {
				id = m.Name
			}
			if c.Prefix != "" {
				id = c.Prefix + "/" + id
			}
			models = append(models, id)
		}
		out = append(out, hubProvider{
			Name: c.Name, Kind: "compat", Disabled: c.Disabled,
			Models: models, Detail: "prefix " + c.Prefix,
		})
	}
	return out
}

// quotaCached serves the dashboard: a 15s TTL on the --force fetch keeps a
// polling page from hammering openusage's live refresh.
func quotaCached() (map[string]providerQuota, error) {
	now := nowFunc()
	state.mu.Lock()
	age := now.Sub(state.quotaCache.at)
	if state.quotaCache.fetching || (!state.quotaCache.at.IsZero() && age >= 0 && age < 15*time.Second) {
		snap, err := state.quotaCache.snap, state.quotaCache.err
		state.mu.Unlock()
		return snap, err
	}
	src := state.quota
	state.quotaCache.fetching = true
	state.mu.Unlock()
	defer func() {
		state.mu.Lock()
		state.quotaCache.fetching = false
		state.mu.Unlock()
	}()
	if src == nil {
		src = defaultQuota()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	snap, err := src.fetch(ctx)
	state.mu.Lock()
	state.quotaCache.at = nowFunc()
	state.quotaCache.snap = snap
	state.quotaCache.err = err
	state.mu.Unlock()
	return snap, err
}

func buildQuota() []hubQuotaProvider {
	snap, err := quotaCached()
	if err != nil {
		return []hubQuotaProvider{}
	}
	now := nowFunc()
	out := make([]hubQuotaProvider, 0, len(snap))
	for name, p := range snap {
		qp := hubQuotaProvider{
			Name: name, Plan: p.Plan, Stale: p.Stale || (!p.ExpiresAt.IsZero() && !now.Before(p.ExpiresAt)),
			Resources: make([]hubQuotaResource, 0, len(p.Resources)),
		}
		for rn, r := range p.Resources {
			qr := hubQuotaResource{
				Name: rn, Kind: r.Kind, Remaining: r.Remaining, Limit: r.Limit,
			}
			if r.Limit > 0 {
				qr.UsedFrac = 1 - r.Remaining/r.Limit
			}
			if r.WindowSeconds > 0 && !r.ResetsAt.IsZero() {
				left := r.ResetsAt.Sub(now).Seconds()
				if left < 0 {
					left = 0
				}
				lf := left / float64(r.WindowSeconds)
				if lf > 1 {
					lf = 1
				}
				elapsed := 1 - lf
				qr.PacedFrac = &elapsed
				qr.ResetsAt = r.ResetsAt.UTC().Format(time.RFC3339)
				qr.Paced = elapsed >= 0.05 && qr.UsedFrac/elapsed > 1
			}
			qp.Resources = append(qp.Resources, qr)
		}
		out = append(out, qp)
	}
	return out
}

func pxpipeScope() ([]string, string) {
	home, _ := os.UserHomeDir()
	raw, err := os.ReadFile(filepath.Join(home, pxpipeConfigPath))
	if err == nil {
		var doc struct {
			Models any `json:"models"`
		}
		if json.Unmarshal(raw, &doc) == nil {
			switch v := doc.Models.(type) {
			case []any:
				out := make([]string, 0, len(v))
				for _, m := range v {
					if s, ok := m.(string); ok && strings.TrimSpace(s) != "" {
						out = append(out, s)
					}
				}
				return out, "config.json"
			case string:
				switch strings.ToLower(strings.TrimSpace(v)) {
				case "0", "false", "no", "off", "none":
					return []string{}, "config.json"
				}
			}
		}
	}
	if env := strings.TrimSpace(os.Getenv("PXPIPE_MODELS")); env != "" {
		return strings.Split(env, ","), "env"
	}
	return []string{"claude-fable-5"}, "default"
}

var pxpipeScopeMu sync.Mutex

func writePxpipeScope(path string, models []string) error {
	doc := map[string]json.RawMessage{}
	if existing, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(existing, &doc); err != nil {
			return fmt.Errorf("read pxpipe scope config: %w", err)
		}
		if doc == nil {
			return fmt.Errorf("pxpipe scope config must be a JSON object")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	encodedModels, err := json.Marshal(models)
	if err != nil {
		return err
	}
	doc["models"] = encodedModels
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return replacePxpipeFile(path, raw)
}

func replacePxpipeFile(path string, raw []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".fleet-pxpipe-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func readPxpipeRemovals(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var removals []string
	if err := json.Unmarshal(raw, &removals); err != nil {
		return nil, err
	}
	return removals, nil
}

func writePxpipeRemovals(path string, removals []string) error {
	if len(removals) == 0 {
		err := os.Remove(path)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	raw, err := json.Marshal(removals)
	if err != nil {
		return err
	}
	return replacePxpipeFile(path, raw)
}

func pxpipeBaseID(id string) string {
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return id[i+1:]
	}
	return id
}

func pxpipeStatus() (bool, *bool) {
	resp, err := hostHTTPTimeout(pluginapi.HTTPRequest{
		Method: http.MethodGet,
		URL:    pxpipeProxyURL + "/proxy-stats",
	}, 2*time.Second)
	if err != nil || resp == nil || resp.StatusCode != http.StatusOK {
		return false, nil
	}
	var status struct {
		Compressing *bool `json:"compression_enabled"`
	}
	if json.Unmarshal(resp.Body, &status) != nil {
		return true, nil
	}
	return true, status.Compressing
}

func shimUp(cfg pluginConfig) bool {
	resp, err := hostHTTPTimeout(pluginapi.HTTPRequest{
		Method: http.MethodGet,
		URL:    strings.TrimRight(cfg.PxpipeURL, "/") + "/health",
	}, 2*time.Second)
	return err == nil && resp != nil && resp.StatusCode == http.StatusOK
}

func buildHubState(headers http.Header) hubState {
	cfg := loadHubConfig()
	auths := listAuthFiles()
	scope, scopeSrc := pxpipeScope()
	state.mu.Lock()
	pluginCfg := state.config
	pace := buildPaceView()
	state.mu.Unlock()
	models := servedModels(headers)
	pxpipeReachable, pxpipeCompressing := pxpipeStatus()
	return hubState{
		GeneratedAt: nowFunc().UTC().Format(time.RFC3339),
		Link:        "http://127.0.0.1:8317",
		Flags: hubFlags{
			Caveman:  pluginCfg.Caveman,
			Ponytail: pluginCfg.Ponytail,
			Pxpipe:   pluginCfg.PxpipeEnabled,
		},
		Providers: buildProviders(cfg, auths),
		Models:    models,
		Features:  buildFeatureState(models),
		Quota:     buildQuota(),
		Pace:      pace,
		Pxpipe: hubPxpipe{
			ProxyURL:    pxpipeProxyURL,
			Reachable:   pxpipeReachable,
			Compressing: pxpipeCompressing,
			Scope:       scope,
			ScopeSource: scopeSrc,
			ShimURL:     pluginCfg.PxpipeURL,
			ShimEnabled: pluginCfg.PxpipeEnabled,
			ShimUp:      shimUp(pluginCfg),
		},
		Keys: publicGrantsForHub(headers),
	}
}

// ---------------------------------------------------------------------------
// handlers

func jsonResp(v any, code int) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return okEnvelope(pluginapi.ManagementResponse{
		StatusCode: code,
		Headers:    http.Header{"Content-Type": []string{"application/json"}},
		Body:       raw,
	})
}

func hubStateHandler(req *pluginapi.ManagementRequest) ([]byte, error) {
	return jsonResp(buildHubState(req.Headers), http.StatusOK)
}

// pxpipeScopeSet persists the scope to config.json and pushes each delta to
// the live pxpipe dashboard API so the change applies without a restart.
func pxpipeScopeSet(raw []byte) ([]byte, error) {
	var req struct {
		Models []string `json:"models"`
	}
	if err := json.Unmarshal(raw, &req); err != nil || req.Models == nil {
		return jsonResp(map[string]string{"error": "invalid_body"}, http.StatusBadRequest)
	}
	pxpipeScopeMu.Lock()
	defer pxpipeScopeMu.Unlock()
	before, _ := pxpipeScope()
	return applyPxpipeScope(req.Models, before, req.Models)
}

// pxpipeScopeToggle flips one base-model entry in the shared pxpipe scope.
func pxpipeScopeToggle(raw []byte) ([]byte, error) {
	var req struct {
		Model string `json:"model"`
		On    bool   `json:"on"`
	}
	if err := json.Unmarshal(raw, &req); err != nil || strings.TrimSpace(req.Model) == "" {
		return jsonResp(map[string]string{"error": "invalid_body"}, http.StatusBadRequest)
	}
	pxpipeScopeMu.Lock()
	defer pxpipeScopeMu.Unlock()
	scope, _ := pxpipeScope()
	set := map[string]bool{}
	for _, m := range scope {
		set[pxpipeBaseID(m)] = true
	}
	key := pxpipeBaseID(req.Model)
	if req.On {
		set[key] = true
	} else {
		delete(set, key)
	}
	next := make([]string, 0, len(set))
	for m := range set {
		next = append(next, m)
	}
	slices.Sort(next)
	if req.On {
		return applyPxpipeScope(next, nil, []string{key})
	}
	return applyPxpipeScope(next, []string{key}, nil)
}

// applyPxpipeScope writes removal intent before changing the shared scope.
// The dashboard receives idempotent on/off requests, so an interrupted relay
// can be retried from disk on the next scope edit.
func applyPxpipeScope(models, removalCandidates, enable []string) ([]byte, error) {
	home, _ := os.UserHomeDir()
	configPath := filepath.Join(home, pxpipeConfigPath)
	journalPath := filepath.Join(filepath.Dir(configPath), pxpipeRemovalsFile)
	pending, err := readPxpipeRemovals(journalPath)
	if err != nil {
		return jsonResp(map[string]string{"error": err.Error()}, http.StatusInternalServerError)
	}
	wanted := make(map[string]bool, len(models))
	for _, model := range models {
		wanted[model] = true
	}
	removals := slices.Clone(pending)
	for _, model := range removalCandidates {
		if !wanted[model] {
			removals = append(removals, model)
		}
	}
	slices.Sort(removals)
	removals = slices.Compact(removals)
	if !slices.Equal(removals, pending) {
		if err := writePxpipeRemovals(journalPath, removals); err != nil {
			return jsonResp(map[string]string{"error": err.Error()}, http.StatusInternalServerError)
		}
	}
	if err := writePxpipeScope(configPath, models); err != nil {
		return jsonResp(map[string]string{"error": err.Error()}, http.StatusInternalServerError)
	}

	var remaining []string
	for _, model := range removals {
		if !wanted[model] {
			if err := pushPxpipeModel(model, false); err != nil {
				remaining = append(remaining, model)
			}
		}
	}
	failed := slices.Clone(remaining)
	for _, model := range enable {
		if err := pushPxpipeModel(model, true); err != nil {
			failed = append(failed, model)
		}
	}
	out := map[string]any{"scope": models, "persisted": true}
	if len(failed) > 0 {
		out["live_push_failed"] = failed
	}
	if !slices.Equal(removals, remaining) {
		if err := writePxpipeRemovals(journalPath, remaining); err != nil {
			out["error"] = err.Error()
			return jsonResp(out, http.StatusInternalServerError)
		}
	}
	if len(failed) > 0 {
		return jsonResp(out, http.StatusBadGateway)
	}
	return jsonResp(out, http.StatusOK)
}

func pushPxpipeModel(model string, on bool) error {
	body, _ := json.Marshal(map[string]any{"model": model, "on": on})
	resp, err := hostHTTP(pluginapi.HTTPRequest{
		Method:  http.MethodPost,
		URL:     pxpipeProxyURL + "/fragments/models",
		Headers: http.Header{"content-type": []string{"application/json"}},
		Body:    body,
	})
	if err != nil || resp == nil {
		return fmt.Errorf("pxpipe unreachable")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("pxpipe status %d", resp.StatusCode)
	}
	return nil
}

func htmlPage(body string) ([]byte, error) {
	return okEnvelope(pluginapi.ManagementResponse{
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
		Body:       []byte(body),
	})
}

func fleetRelPath(path string) (kind, rel string) {
	path = strings.TrimRight(path, "/")
	const resourcePrefix = "/v0/resource/plugins/fleet"
	const managementPrefix = "/v0/management"
	switch {
	case path == resourcePrefix:
		return "resource", "/"
	case strings.HasPrefix(path, resourcePrefix+"/"):
		return "resource", strings.TrimPrefix(path, resourcePrefix)
	case strings.HasPrefix(path, managementPrefix+"/"):
		return "management", strings.TrimPrefix(path, managementPrefix)
	case path == "/hub" || path == "/savings" || path == "/router" || path == "/keys":
		return "resource", path
	case strings.HasPrefix(path, "/fleet/"):
		return "management", path
	default:
		return "", path
	}
}

// managementDispatch routes legacy resource links (unauthenticated) and
// management JSON/writes (key-gated by the host) by exact registered path.
func managementDispatch(req *pluginapi.ManagementRequest) ([]byte, error) {
	kind, rel := fleetRelPath(req.Path)
	switch {
	case kind == "resource" && (rel == "/hub" || rel == "/" || rel == "/savings" || rel == "/router" || rel == "/keys"):
		return htmlPage(legacyPage(rel))
	case kind == "management" && rel == "/fleet/state":
		return hubStateHandler(req)
	case kind == "management" && rel == "/fleet/savings":
		return savingsJSON()
	case kind == "management" && rel == "/fleet/todos" && req.Method == http.MethodGet:
		return todosHandler.handle()
	case kind == "management" && rel == "/fleet/pxpipe/scope/toggle" && req.Method == http.MethodPost:
		return pxpipeScopeToggle(req.Body)
	case kind == "management" && rel == "/fleet/pxpipe/scope" && req.Method == http.MethodPost:
		return pxpipeScopeSet(req.Body)
	case kind == "management" && rel == "/fleet/pxpipe/compression" && req.Method == http.MethodPost:
		return pxpipeCompression(req.Body)
	case kind == "management" && rel == "/fleet/features" && req.Method == http.MethodPost:
		return setModelFeature(req.Body)
	case kind == "management" && rel == "/fleet/keys" && req.Method == http.MethodGet:
		return keysListHandler(req)
	case kind == "management" && rel == "/fleet/keys" && req.Method == http.MethodPost:
		return keysCreateHandler(req)
	case kind == "management" && rel == "/fleet/keys" && req.Method == http.MethodPatch:
		return keysPatchHandler(req)
	case kind == "management" && rel == "/fleet/keys" && req.Method == http.MethodDelete:
		return keysDeleteHandler(req)
	case kind == "management" && rel == "/fleet/keys/adopt" && req.Method == http.MethodPost:
		return keysAdoptHandler(req)
	}
	return errorEnvelope("not_found", "no fleet handler for "+req.Method+" "+req.Path), nil
}

func pxpipeCompression(raw []byte) ([]byte, error) {
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return jsonResp(map[string]string{"error": "invalid_body"}, http.StatusBadRequest)
	}
	resp, err := hostHTTP(pluginapi.HTTPRequest{
		Method:  http.MethodPost,
		URL:     pxpipeProxyURL + "/api/compression",
		Headers: http.Header{"content-type": []string{"application/json"}},
		Body:    []byte(fmt.Sprintf(`{"enabled":%t}`, req.Enabled)),
	})
	if err != nil || resp == nil {
		return jsonResp(map[string]string{"error": "pxpipe unreachable"}, http.StatusBadGateway)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return jsonResp(map[string]any{"error": "pxpipe rejected compression update", "upstream_status": resp.StatusCode}, http.StatusBadGateway)
	}
	return jsonResp(map[string]any{"compression_enabled": req.Enabled, "upstream_status": resp.StatusCode}, http.StatusOK)
}
