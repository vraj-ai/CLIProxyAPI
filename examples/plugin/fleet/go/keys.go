package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	claudemodels "github.com/router-for-me/CLIProxyAPI/v7/internal/client/claude/models"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

const (
	grantModeAll  = "all"
	grantModeList = "list"
	secretPrefix  = "sk-flt-"
)

type fleetKeyGrant struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Prefix    string    `json:"prefix"`
	KeyHash   string    `json:"key_hash"`
	Mode      string    `json:"mode"`
	Models    []string  `json:"models,omitempty"`
	Disabled  bool      `json:"disabled,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type fleetKeyStore struct {
	Version int             `json:"version"`
	Grants  []fleetKeyGrant `json:"grants"`
}

type publicGrant struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Prefix     string   `json:"prefix"`
	Mode       string   `json:"mode"`
	Models     []string `json:"models"`
	Disabled   bool     `json:"disabled"`
	CreatedAt  string   `json:"created_at"`
	Live       bool     `json:"live"`
	ModelCount int      `json:"model_count"`

	liveUnknown bool
}

func (g publicGrant) MarshalJSON() ([]byte, error) {
	type grantView publicGrant
	var live *bool
	if !g.liveUnknown {
		live = &g.Live
	}
	return json.Marshal(struct {
		grantView
		Live *bool `json:"live"`
	}{grantView: grantView(g), Live: live})
}

type legacyKeyView struct {
	Index  int    `json:"index"`
	Prefix string `json:"prefix"`
}

var grantsMu sync.Mutex

var grantFilePath = func() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cli-proxy-api", "fleet-keys.json")
}

var generateSecret = func() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return secretPrefix + hex.EncodeToString(raw[:]), nil
}

var generateGrantID = func() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "k_" + hex.EncodeToString(raw[:]), nil
}

func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func displayPrefix(secret string) string {
	if len(secret) < 12 {
		return "sk-…"
	}
	return secret[:8] + "…" + secret[len(secret)-4:]
}

func normalizeGrant(g fleetKeyGrant) (fleetKeyGrant, error) {
	g.Name = strings.TrimSpace(g.Name)
	g.Mode = strings.TrimSpace(g.Mode)
	if g.Mode == "" {
		g.Mode = grantModeAll
	}
	if g.Mode != grantModeAll && g.Mode != grantModeList {
		return g, fmt.Errorf("mode must be all or list")
	}
	models := make([]string, 0, len(g.Models))
	seen := map[string]struct{}{}
	for _, m := range g.Models {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		if _, ok := seen[m]; ok {
			continue
		}
		seen[m] = struct{}{}
		models = append(models, m)
	}
	g.Models = models
	if g.Mode == grantModeList && len(g.Models) == 0 {
		return g, fmt.Errorf("list mode needs at least one model")
	}
	if g.Mode == grantModeAll {
		g.Models = nil
	}
	return g, nil
}

func catalogAllows(g *fleetKeyGrant, model string) bool {
	if g == nil {
		return true
	}
	if g.Disabled {
		return false
	}
	if g.Mode == grantModeAll || g.Mode == "" {
		return true
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	for _, pattern := range g.Models {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		if pattern == "*" || pattern == model {
			return true
		}
		if strings.HasSuffix(pattern, "*") && strings.HasPrefix(model, strings.TrimSuffix(pattern, "*")) {
			return true
		}
		if strings.HasSuffix(pattern, "/") && strings.HasPrefix(model, pattern) {
			return true
		}
	}
	return false
}

func loadGrantStore() (fleetKeyStore, error) {
	path := grantFilePath()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fleetKeyStore{Version: 1}, nil
		}
		return fleetKeyStore{}, err
	}
	var store fleetKeyStore
	if json.Unmarshal(raw, &store) != nil {
		return fleetKeyStore{}, fmt.Errorf("grant store unreadable")
	}
	if store.Version == 0 {
		store.Version = 1
	}
	if store.Grants == nil {
		store.Grants = []fleetKeyGrant{}
	}
	return store, nil
}

func saveGrantStore(store fleetKeyStore) error {
	path := grantFilePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	store.Version = 1
	if store.Grants == nil {
		store.Grants = []fleetKeyGrant{}
	}
	raw, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "fleet-keys-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

func grantForHash(principalHash string) (*fleetKeyGrant, error) {
	if principalHash == "" {
		return nil, nil
	}
	grantsMu.Lock()
	defer grantsMu.Unlock()
	store, err := loadGrantStore()
	if err != nil {
		return nil, err
	}
	for i := range store.Grants {
		if store.Grants[i].KeyHash == principalHash {
			return &store.Grants[i], nil
		}
	}
	return nil, nil
}

func grantAllowsRequest(principalHash string, req pluginapi.RequestInterceptRequest) bool {
	if isLegacyFleetModel(req.Model) || isLegacyFleetModel(req.RequestedModel) || isLegacyFleetModel(req.AuthPrefixedModel) {
		return false
	}
	g, err := grantForHash(principalHash)
	if err != nil {
		return false
	}
	if g == nil {
		return true
	}
	if g.Disabled {
		return false
	}
	model := req.Model
	if req.AuthPrefixedModel != "" {
		model = req.AuthPrefixedModel
	}
	if model != "" && !catalogAllows(g, model) {
		return false
	}
	if req.RequestedModel != "" && !catalogAllows(g, req.RequestedModel) {
		return false
	}
	return true
}

var deniedModelBody = []byte(`{"error":{"message":"model not allowed for this API key","type":"permission_error","code":"model_not_allowed"}}`)

func filterModelList(body []byte, sourceFormat string, allow func(string) bool) []byte {
	if len(body) == 0 || allow == nil {
		return body
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return body
	}
	rowsKey, idKey := "data", "id"
	switch {
	case sourceFormat == "claude":
	case sourceFormat == "gemini":
		rowsKey, idKey = "models", "name"
	case string(doc["object"]) == `"list"`:
	case sourceFormat == "openai" && doc["models"] != nil:
		rowsKey, idKey = "models", "slug"
	default:
		return body
	}
	var rows []json.RawMessage
	if json.Unmarshal(doc[rowsKey], &rows) != nil {
		return body
	}
	kept := make([]json.RawMessage, 0, len(rows))
	firstID, lastID := "", ""
	for _, raw := range rows {
		var row map[string]json.RawMessage
		if json.Unmarshal(raw, &row) != nil {
			continue
		}
		var wireID string
		if json.Unmarshal(row[idKey], &wireID) != nil || wireID == "" {
			continue
		}
		id := wireID
		switch sourceFormat {
		case "claude":
			id = claudemodels.ResolveClaudeModelIDPrefix(wireID)
		case "gemini":
			id = strings.TrimPrefix(wireID, "models/")
		}
		if isLegacyFleetModel(id) || !allow(id) {
			continue
		}
		if len(kept) == 0 {
			firstID = wireID
		}
		lastID = wireID
		kept = append(kept, raw)
	}
	if len(kept) == len(rows) {
		return body
	}
	doc[rowsKey], _ = json.Marshal(kept)
	if sourceFormat == "claude" {
		doc["first_id"], _ = json.Marshal(firstID)
		doc["last_id"], _ = json.Marshal(lastID)
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return out
}

func publicFromGrant(g fleetKeyGrant, liveHashes map[string]struct{}) publicGrant {
	models := g.Models
	if models == nil {
		models = []string{}
	}
	_, live := liveHashes[g.KeyHash]
	count := len(models)
	if g.Mode == grantModeAll {
		count = -1
	}
	return publicGrant{
		ID:         g.ID,
		Name:       g.Name,
		Prefix:     g.Prefix,
		Mode:       g.Mode,
		Models:     models,
		Disabled:   g.Disabled,
		CreatedAt:  g.CreatedAt.UTC().Format(time.RFC3339),
		Live:       live,
		ModelCount: count,
	}
}

func hashSet(keys []string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		out[hashSecret(k)] = struct{}{}
	}
	return out
}
