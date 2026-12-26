package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	pluginapi "github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

var (
	listProxyKeys = readProxyKeys
	putProxyKeys  = writeProxyKeys
)

func readProxyKeys(h http.Header) ([]string, error) {
	resp, err := hostHTTP(pluginapi.HTTPRequest{
		Method:  http.MethodGet,
		URL:     proxyAPIKeysURL,
		Headers: h,
	})
	if err != nil || resp == nil {
		return nil, fmt.Errorf("proxy api-keys unreachable")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("proxy api-keys status %d", resp.StatusCode)
	}
	var wrap struct {
		Keys json.RawMessage `json:"api-keys"`
	}
	var keys []string
	if json.Unmarshal(resp.Body, &wrap) != nil || json.Unmarshal(wrap.Keys, &keys) != nil {
		return nil, fmt.Errorf("proxy api-keys decode")
	}
	return keys, nil
}

func writeProxyKeys(h http.Header, keys []string) error {
	body, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	resp, err := hostHTTP(pluginapi.HTTPRequest{
		Method:  http.MethodPut,
		URL:     proxyAPIKeysURL,
		Headers: h,
		Body:    body,
	})
	if err != nil || resp == nil {
		return fmt.Errorf("proxy api-keys write unreachable")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("proxy api-keys write status %d", resp.StatusCode)
	}
	return nil
}

func keysListHandler(req *pluginapi.ManagementRequest) ([]byte, error) {
	grantsMu.Lock()
	store, err := loadGrantStore()
	grantsMu.Unlock()
	if err != nil {
		return jsonResp(map[string]string{"error": "grant_store_unreadable"}, http.StatusInternalServerError)
	}
	proxyKeys, err := listProxyKeys(req.Headers)
	if err != nil {
		return jsonResp(map[string]any{
			"keys":                  publicGrants(store, nil),
			"legacy":                []legacyKeyView{},
			"live_status_available": false,
		}, http.StatusOK)
	}
	granted := map[string]struct{}{}
	for _, g := range store.Grants {
		granted[g.KeyHash] = struct{}{}
	}
	legacy := []legacyKeyView{}
	for i, k := range proxyKeys {
		h := hashSecret(strings.TrimSpace(k))
		if _, ok := granted[h]; ok {
			continue
		}
		legacy = append(legacy, legacyKeyView{Index: i, Prefix: displayPrefix(k)})
	}
	return jsonResp(map[string]any{
		"keys":                  publicGrants(store, hashSet(proxyKeys)),
		"legacy":                legacy,
		"live_status_available": true,
	}, http.StatusOK)
}

func keysCreateHandler(req *pluginapi.ManagementRequest) ([]byte, error) {
	var body struct {
		Name   string   `json:"name"`
		Mode   string   `json:"mode"`
		Models []string `json:"models"`
	}
	if len(req.Body) > 0 && json.Unmarshal(req.Body, &body) != nil {
		return jsonResp(map[string]string{"error": "invalid_body"}, http.StatusBadRequest)
	}
	secret, err := generateSecret()
	if err != nil {
		return jsonResp(map[string]string{"error": "secret_failed"}, http.StatusInternalServerError)
	}
	id, err := generateGrantID()
	if err != nil {
		return jsonResp(map[string]string{"error": "id_failed"}, http.StatusInternalServerError)
	}
	g, err := normalizeGrant(fleetKeyGrant{
		ID:        id,
		Name:      body.Name,
		Prefix:    displayPrefix(secret),
		KeyHash:   hashSecret(secret),
		Mode:      body.Mode,
		Models:    body.Models,
		CreatedAt: nowFunc().UTC(),
	})
	if err != nil {
		return jsonResp(map[string]string{"error": err.Error()}, http.StatusBadRequest)
	}
	if g.Name == "" {
		g.Name = "untitled"
	}
	grantsMu.Lock()
	defer grantsMu.Unlock()
	store, err := loadGrantStore()
	if err != nil {
		return jsonResp(map[string]string{"error": "grant_store_unreadable"}, http.StatusInternalServerError)
	}
	store.Grants = append(store.Grants, g)
	if err := saveGrantStore(store); err != nil {
		return jsonResp(map[string]string{"error": "grant_store_write"}, http.StatusInternalServerError)
	}
	proxyKeys, err := listProxyKeys(req.Headers)
	if err != nil {
		_ = deleteGrantLocked(g.ID)
		return jsonResp(map[string]string{"error": err.Error()}, http.StatusBadGateway)
	}
	next := append(append([]string{}, proxyKeys...), secret)
	if err := putProxyKeys(req.Headers, next); err != nil {
		_ = deleteGrantLocked(g.ID)
		return jsonResp(map[string]string{"error": err.Error()}, http.StatusBadGateway)
	}
	return jsonResp(map[string]any{
		"key":    publicFromGrant(g, hashSet(next)),
		"secret": secret,
	}, http.StatusOK)
}

func keysPatchHandler(req *pluginapi.ManagementRequest) ([]byte, error) {
	var body struct {
		ID       string   `json:"id"`
		Name     *string  `json:"name"`
		Mode     *string  `json:"mode"`
		Models   []string `json:"models"`
		Disabled *bool    `json:"disabled"`
	}
	if json.Unmarshal(req.Body, &body) != nil || strings.TrimSpace(body.ID) == "" {
		return jsonResp(map[string]string{"error": "invalid_body"}, http.StatusBadRequest)
	}
	grantsMu.Lock()
	defer grantsMu.Unlock()
	store, err := loadGrantStore()
	if err != nil {
		return jsonResp(map[string]string{"error": "grant_store_unreadable"}, http.StatusInternalServerError)
	}
	idx := -1
	for i := range store.Grants {
		if store.Grants[i].ID == body.ID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return jsonResp(map[string]string{"error": "not_found"}, http.StatusNotFound)
	}
	g := store.Grants[idx]
	if body.Name != nil {
		g.Name = *body.Name
	}
	if body.Mode != nil {
		g.Mode = *body.Mode
	}
	if body.Models != nil {
		g.Models = body.Models
	}
	if body.Disabled != nil {
		g.Disabled = *body.Disabled
	}
	g, err = normalizeGrant(g)
	if err != nil {
		return jsonResp(map[string]string{"error": err.Error()}, http.StatusBadRequest)
	}
	store.Grants[idx] = g
	if err := saveGrantStore(store); err != nil {
		return jsonResp(map[string]string{"error": "grant_store_write"}, http.StatusInternalServerError)
	}
	proxyKeys, err := listProxyKeys(req.Headers)
	if err != nil {
		return jsonResp(map[string]any{"error": "live_status_unavailable", "saved": true}, http.StatusBadGateway)
	}
	return jsonResp(map[string]any{"key": publicFromGrant(g, hashSet(proxyKeys))}, http.StatusOK)
}

func keysDeleteHandler(req *pluginapi.ManagementRequest) ([]byte, error) {
	id := strings.TrimSpace(req.Query.Get("id"))
	if id == "" {
		var body struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(req.Body, &body)
		id = strings.TrimSpace(body.ID)
	}
	if id == "" {
		return jsonResp(map[string]string{"error": "missing_id"}, http.StatusBadRequest)
	}
	grantsMu.Lock()
	defer grantsMu.Unlock()
	store, err := loadGrantStore()
	if err != nil {
		return jsonResp(map[string]string{"error": "grant_store_unreadable"}, http.StatusInternalServerError)
	}
	var target *fleetKeyGrant
	for i := range store.Grants {
		if store.Grants[i].ID == id {
			g := store.Grants[i]
			target = &g
			break
		}
	}
	if target == nil {
		return jsonResp(map[string]string{"error": "not_found"}, http.StatusNotFound)
	}
	proxyKeys, err := listProxyKeys(req.Headers)
	if err != nil {
		return jsonResp(map[string]string{"error": err.Error()}, http.StatusBadGateway)
	}
	next := make([]string, 0, len(proxyKeys))
	for _, k := range proxyKeys {
		if hashSecret(strings.TrimSpace(k)) == target.KeyHash {
			continue
		}
		next = append(next, k)
	}
	if err := putProxyKeys(req.Headers, next); err != nil {
		return jsonResp(map[string]string{"error": err.Error()}, http.StatusBadGateway)
	}
	if err := deleteGrantLocked(id); err != nil {
		return jsonResp(map[string]string{"error": "grant_store_write"}, http.StatusInternalServerError)
	}
	return jsonResp(map[string]any{"revoked": id}, http.StatusOK)
}

func keysAdoptHandler(req *pluginapi.ManagementRequest) ([]byte, error) {
	var body struct {
		Index  *int     `json:"index"`
		Name   string   `json:"name"`
		Mode   string   `json:"mode"`
		Models []string `json:"models"`
	}
	if json.Unmarshal(req.Body, &body) != nil || body.Index == nil {
		return jsonResp(map[string]string{"error": "invalid_body"}, http.StatusBadRequest)
	}
	grantsMu.Lock()
	defer grantsMu.Unlock()
	proxyKeys, err := listProxyKeys(req.Headers)
	if err != nil {
		return jsonResp(map[string]string{"error": err.Error()}, http.StatusBadGateway)
	}
	if *body.Index < 0 || *body.Index >= len(proxyKeys) {
		return jsonResp(map[string]string{"error": "index_out_of_range"}, http.StatusBadRequest)
	}
	secret := strings.TrimSpace(proxyKeys[*body.Index])
	if secret == "" {
		return jsonResp(map[string]string{"error": "empty_key"}, http.StatusBadRequest)
	}
	id, err := generateGrantID()
	if err != nil {
		return jsonResp(map[string]string{"error": "id_failed"}, http.StatusInternalServerError)
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = "adopted"
	}
	g, err := normalizeGrant(fleetKeyGrant{
		ID:        id,
		Name:      name,
		Prefix:    displayPrefix(secret),
		KeyHash:   hashSecret(secret),
		Mode:      body.Mode,
		Models:    body.Models,
		CreatedAt: nowFunc().UTC(),
	})
	if err != nil {
		return jsonResp(map[string]string{"error": err.Error()}, http.StatusBadRequest)
	}
	store, err := loadGrantStore()
	if err != nil {
		return jsonResp(map[string]string{"error": "grant_store_unreadable"}, http.StatusInternalServerError)
	}
	for _, existing := range store.Grants {
		if existing.KeyHash == g.KeyHash {
			return jsonResp(map[string]string{"error": "already_managed"}, http.StatusConflict)
		}
	}
	store.Grants = append(store.Grants, g)
	if err := saveGrantStore(store); err != nil {
		return jsonResp(map[string]string{"error": "grant_store_write"}, http.StatusInternalServerError)
	}
	return jsonResp(map[string]any{"key": publicFromGrant(g, hashSet(proxyKeys))}, http.StatusOK)
}

func deleteGrantLocked(id string) error {
	store, err := loadGrantStore()
	if err != nil {
		return err
	}
	next := store.Grants[:0]
	for _, g := range store.Grants {
		if g.ID != id {
			next = append(next, g)
		}
	}
	store.Grants = next
	return saveGrantStore(store)
}

func publicGrantsForHub(headers http.Header) []publicGrant {
	grantsMu.Lock()
	store, err := loadGrantStore()
	grantsMu.Unlock()
	if err != nil || len(store.Grants) == 0 {
		return []publicGrant{}
	}
	proxyKeys, err := listProxyKeys(headers)
	if err != nil {
		return publicGrants(store, nil)
	}
	return publicGrants(store, hashSet(proxyKeys))
}

func publicGrants(store fleetKeyStore, live map[string]struct{}) []publicGrant {
	out := make([]publicGrant, 0, len(store.Grants))
	for _, g := range store.Grants {
		grant := publicFromGrant(g, live)
		grant.liveUnknown = live == nil
		out = append(out, grant)
	}
	return out
}

func servedModels(headers http.Header) []string {
	resp, err := hostHTTP(pluginapi.HTTPRequest{
		Method:  http.MethodGet,
		URL:     proxyServedModelsURL,
		Headers: headers,
	})
	if err != nil || resp == nil || resp.StatusCode != http.StatusOK {
		return []string{}
	}
	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(resp.Body, &doc) != nil {
		return []string{}
	}
	out := make([]string, 0, len(doc.Data))
	for _, m := range doc.Data {
		if m.ID != "" && !isLegacyFleetModel(m.ID) && allowServedModel(m.ID, nil) {
			out = append(out, m.ID)
		}
	}
	return out
}
