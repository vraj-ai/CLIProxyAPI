package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	pluginabi "github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	pluginapi "github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "fleet-keys")
	if err != nil {
		panic(err)
	}
	grantFilePath = func() string { return filepath.Join(dir, "fleet-keys.json") }
	listProxyKeys = func(http.Header) ([]string, error) { return nil, nil }
	putProxyKeys = func(http.Header, []string) error { return nil }
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func useGrantTestStore(t *testing.T) {
	t.Helper()
	oldPath := grantFilePath
	oldList, oldPut := listProxyKeys, putProxyKeys
	oldSecret, oldID := generateSecret, generateGrantID
	path := filepath.Join(t.TempDir(), "fleet-keys.json")
	grantFilePath = func() string { return path }
	t.Cleanup(func() {
		grantFilePath = oldPath
		listProxyKeys, putProxyKeys = oldList, oldPut
		generateSecret, generateGrantID = oldSecret, oldID
	})
}

func TestCatalogAllows(t *testing.T) {
	if !catalogAllows(nil, "openai/gpt-6-astra") {
		t.Fatal("nil grant must allow (legacy)")
	}
	all := &fleetKeyGrant{Mode: grantModeAll}
	if !catalogAllows(all, "xai/grok-4.6") {
		t.Fatal("all mode")
	}
	disabled := &fleetKeyGrant{Mode: grantModeAll, Disabled: true}
	if catalogAllows(disabled, "xai/grok-4.6") {
		t.Fatal("disabled must deny")
	}
	list := &fleetKeyGrant{Mode: grantModeList, Models: []string{"openai/gpt-6-astra", "xai/", "ocg/muse-spark-1.3-contributor"}}
	if !catalogAllows(list, "openai/gpt-6-astra") {
		t.Fatal("exact id")
	}
	if !catalogAllows(list, "xai/grok-4.6") {
		t.Fatal("prefix slash")
	}
	if catalogAllows(list, "or/deepseek-v4.1-flash") {
		t.Fatal("outside list")
	}
	star := &fleetKeyGrant{Mode: grantModeList, Models: []string{"ocg/*"}}
	if !catalogAllows(star, "ocg/muse-spark-1.3-contributor") {
		t.Fatal("star prefix")
	}
}

func TestKeyStoreRoundTripAndMode(t *testing.T) {
	useGrantTestStore(t)
	secret := "sk-flt-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	g, err := normalizeGrant(fleetKeyGrant{
		ID:      "k_test",
		Name:    "pi",
		Prefix:  displayPrefix(secret),
		KeyHash: hashSecret(secret),
		Mode:    grantModeAll,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := saveGrantStore(fleetKeyStore{Grants: []fleetKeyGrant{g}}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(grantFilePath())
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o", st.Mode().Perm())
	}
	got, err := grantForHash(hashSecret(secret))
	if err != nil || got == nil || got.Name != "pi" {
		t.Fatalf("lookup = %+v err=%v", got, err)
	}
	if _, err := normalizeGrant(fleetKeyGrant{Mode: grantModeList}); err == nil {
		t.Fatal("empty list must fail")
	}
}

func TestCorruptGrantStore(t *testing.T) {
	useGrantTestStore(t)
	if err := os.WriteFile(grantFilePath(), []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadGrantStore(); err == nil {
		t.Fatal("corrupt store must error")
	}
	if grantAllowsRequest(hashSecret("sk-flt-deadbeefdeadbeefdeadbeefdeadbeef"), pluginapi.RequestInterceptRequest{Model: "openai/gpt-6-astra"}) {
		t.Fatal("corrupt store must fail closed for enforcement")
	}
}

func TestResponseInterceptLeavesEmbeddings(t *testing.T) {
	body := []byte(`{"object":"list","data":[{"embedding":[0.1],"index":0},{"embedding":[0.2],"index":1}]}`)
	out := runCatalogIntercept(t, pluginapi.ResponseInterceptRequest{SourceFormat: "openai", Body: body})
	if string(out.Body) != string(body) {
		t.Fatalf("embeddings mutated: %s", out.Body)
	}
}

func TestModelsFilter(t *testing.T) {
	body := []byte(`{"object":"list","data":[{"id":"openai/gpt-6-astra","object":"model","created":1},{"id":"xai/grok-4.6","object":"model"},{"id":"cpa router","object":"model"}]}`)
	g := &fleetKeyGrant{Mode: grantModeList, Models: []string{"openai/"}}
	out := filterModelList(body, "openai", func(id string) bool { return catalogAllows(g, id) })
	var doc map[string]any
	if json.Unmarshal(out, &doc) != nil {
		t.Fatal("filter produced invalid json")
	}
	data := doc["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("len=%d body=%s", len(data), out)
	}
	if data[0].(map[string]any)["id"] != "openai/gpt-6-astra" {
		t.Fatalf("kept %v", data[0])
	}
	if doc["object"] != "list" {
		t.Fatal("envelope dropped")
	}
}

func TestLegacySyntheticModelNeverAppearsOrPassesGrant(t *testing.T) {
	modelList := []byte(`{"object":"list","data":[{"id":"cpa router","object":"model"},{"id":"openai/gpt-6-astra","object":"model"}]}`)
	filtered := filterModelList(modelList, "openai", func(string) bool { return true })
	if strings.Contains(string(filtered), "cpa router") || !strings.Contains(string(filtered), "openai/gpt-6-astra") {
		t.Fatalf("legacy synthetic model filtering = %s", filtered)
	}
	if grantAllowsRequest("", pluginapi.RequestInterceptRequest{Model: "cpa router"}) ||
		grantAllowsRequest("", pluginapi.RequestInterceptRequest{RequestedModel: "cpa router"}) {
		t.Fatal("legacy synthetic model passed request grant checks")
	}
}

func TestInterceptDeniesOutOfGrant(t *testing.T) {
	useGrantTestStore(t)
	secret := "sk-flt-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	g, _ := normalizeGrant(fleetKeyGrant{
		ID: "k_deny", Name: "limited", Prefix: displayPrefix(secret),
		KeyHash: hashSecret(secret), Mode: grantModeList, Models: []string{"openai/gpt-6-astra"},
	})
	if err := saveGrantStore(fleetKeyStore{Grants: []fleetKeyGrant{g}}); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{pluginabi.MethodRequestInterceptBefore, pluginabi.MethodRequestInterceptAfter} {
		t.Run(method, func(t *testing.T) {
			req := pluginapi.RequestInterceptRequest{
				SourceFormat:               "openai",
				Model:                      "xai/grok-4.6",
				Headers:                    http.Header{"Authorization": {"Bearer unused-candidate"}},
				AuthenticatedPrincipalHash: hashSecret(secret),
				Body:                       []byte(`{"model":"xai/grok-4.6","messages":[]}`),
			}
			resp := runIntercept(t, method, req)
			if !resp.Terminate || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("terminate=%v status=%d", resp.Terminate, resp.StatusCode)
			}
			if !strings.Contains(string(resp.ResponseBody), "model_not_allowed") {
				t.Fatalf("body=%s", resp.ResponseBody)
			}
			if strings.Contains(string(resp.ResponseBody), secret) {
				t.Fatal("secret leaked in deny body")
			}
			req.Model = "openai/gpt-6-astra"
			req.Body = []byte(`{"model":"openai/gpt-6-astra","messages":[]}`)
			if runIntercept(t, method, req).Terminate {
				t.Fatal("allowed model terminated")
			}
		})
	}
}

func TestGeminiGrantAuthorizesDiscoveredPrefixedModel(t *testing.T) {
	useGrantTestStore(t)
	const upstreamModel = "gemini-2.5-pro"
	const publicModel = "team-a/" + upstreamModel
	const otherRoute = "team-b/" + upstreamModel
	principalHash := hashSecret("test-prefixed-gemini-key")
	grant := fleetKeyGrant{ID: "k_gemini", KeyHash: principalHash, Mode: grantModeList, Models: []string{publicModel}}
	if err := saveGrantStore(fleetKeyStore{Grants: []fleetKeyGrant{grant}}); err != nil {
		t.Fatal(err)
	}
	listed := runCatalogIntercept(t, pluginapi.ResponseInterceptRequest{
		SourceFormat:               "gemini",
		ModelCatalog:               true,
		AuthenticatedPrincipalHash: principalHash,
		Body: []byte(`{"models":[{"name":"models/` + publicModel + `"},{"name":"models/` + upstreamModel +
			`"},{"name":"models/` + otherRoute + `"}]}`),
	})
	if want := `{"models":[{"name":"models/` + publicModel + `"}]}`; string(listed.Body) != want {
		t.Fatalf("catalog = %s, want %s", listed.Body, want)
	}

	for _, tc := range []struct {
		name, method, requested, model, authPrefixed string
		status                                       int
	}{
		{"public request", pluginabi.MethodRequestInterceptBefore, publicModel, publicModel, "", 0},
		{"prefix removed by credential", pluginabi.MethodRequestInterceptAfter, publicModel, upstreamModel, publicModel, 0},
		{"bare request", pluginabi.MethodRequestInterceptBefore, upstreamModel, upstreamModel, "", http.StatusForbidden},
		{"unapproved request to approved route", pluginabi.MethodRequestInterceptAfter, upstreamModel, upstreamModel, publicModel, http.StatusForbidden},
		{"identical model on another route", pluginabi.MethodRequestInterceptAfter, publicModel, upstreamModel, otherRoute, http.StatusForbidden},
		{"unverified prefix match", pluginabi.MethodRequestInterceptAfter, publicModel, upstreamModel, "", http.StatusForbidden},
		{"alias to a different model", pluginabi.MethodRequestInterceptAfter, publicModel, "gemini-2.5-flash", "", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := runIntercept(t, tc.method, pluginapi.RequestInterceptRequest{
				SourceFormat:               "gemini",
				Model:                      tc.model,
				RequestedModel:             tc.requested,
				AuthPrefixedModel:          tc.authPrefixed,
				AuthenticatedPrincipalHash: principalHash,
			})
			if resp.Terminate != (tc.status != 0) || resp.StatusCode != tc.status {
				t.Fatalf("terminate = %v, status = %d, want %d", resp.Terminate, resp.StatusCode, tc.status)
			}
		})
	}
}

func TestInterceptRejectsOldHostAndPreservesAnonymousExecution(t *testing.T) {
	useGrantTestStore(t)
	const secret = "test-scoped-key"
	grant := fleetKeyGrant{ID: "k_scoped", KeyHash: hashSecret(secret), Mode: grantModeList, Models: []string{"allowed"}}
	if err := saveGrantStore(fleetKeyStore{Grants: []fleetKeyGrant{grant}}); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{pluginabi.MethodRequestInterceptBefore, pluginabi.MethodRequestInterceptAfter} {
		t.Run(method, func(t *testing.T) {
			legacy := map[string]any{
				"SourceFormat": "openai",
				"Model":        "excluded",
				"Headers":      http.Header{"Authorization": {"Bearer " + secret}},
			}
			env := callMethod(t, method, legacy)
			var denied pluginapi.RequestInterceptResponse
			if !env.OK || json.Unmarshal(env.Result, &denied) != nil {
				t.Fatalf("invalid interceptor response: %+v", env)
			}
			if !denied.Terminate || denied.StatusCode != http.StatusServiceUnavailable ||
				!strings.Contains(string(denied.ResponseBody), "fleet_host_upgrade_required") {
				t.Fatalf("old host response = %d %s, terminate=%v", denied.StatusCode, denied.ResponseBody, denied.Terminate)
			}

			anonymous := pluginapi.RequestInterceptRequest{
				SourceFormat: "openai",
				Model:        "excluded",
				Headers:      http.Header{"Authorization": {"Bearer " + secret}},
			}
			if resp := runIntercept(t, method, anonymous); resp.Terminate {
				t.Fatalf("paired host's anonymous request terminated: %d %s", resp.StatusCode, resp.ResponseBody)
			}
		})
	}
}

func runCatalogIntercept(t *testing.T, req pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	out, err := handleMethod(pluginabi.MethodResponseInterceptAfter, raw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	if json.Unmarshal(out, &env) != nil || !env.OK {
		t.Fatalf("%s", out)
	}
	var resp pluginapi.ResponseInterceptResponse
	if json.Unmarshal(env.Result, &resp) != nil {
		t.Fatal("result")
	}
	return resp
}

func TestModelsResponseInterceptFilters(t *testing.T) {
	useGrantTestStore(t)
	principalHash := hashSecret("sk-flt-ffffffffffffffffffffffffffffffff")
	g := fleetKeyGrant{ID: "k_models", KeyHash: principalHash, Mode: grantModeList, Models: []string{"allowed"}}
	if err := saveGrantStore(fleetKeyStore{Grants: []fleetKeyGrant{g}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		format string
		body   string
		want   string
	}{
		{
			name: "OpenAI", format: "openai",
			body: `{"object":"list","data":[{"id":"allowed","created":9007199254740993},{"id":"excluded"}]}`,
			want: `{"data":[{"id":"allowed","created":9007199254740993}],"object":"list"}`,
		},
		{
			name: "Claude", format: "claude",
			body: `{"data":[{"id":"claude-fable-5-dd-dedulcxe"},{"id":"claude-fable-5-dd-dewolla"}],"has_more":false,"first_id":"claude-fable-5-dd-dedulcxe","last_id":"claude-fable-5-dd-dewolla"}`,
			want: `{"data":[{"id":"claude-fable-5-dd-dewolla"}],"first_id":"claude-fable-5-dd-dewolla","has_more":false,"last_id":"claude-fable-5-dd-dewolla"}`,
		},
		{
			name: "Gemini", format: "gemini",
			body: `{"models":[{"name":"models/excluded"},{"name":"models/allowed","displayName":"Allowed"}]}`,
			want: `{"models":[{"name":"models/allowed","displayName":"Allowed"}]}`,
		},
		{
			name: "Codex", format: "openai",
			body: `{"models":[{"slug":"excluded"},{"slug":"allowed","display_name":"Allowed"}]}`,
			want: `{"models":[{"slug":"allowed","display_name":"Allowed"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := runCatalogIntercept(t, pluginapi.ResponseInterceptRequest{
				SourceFormat:               tc.format,
				ModelCatalog:               true,
				AuthenticatedPrincipalHash: principalHash,
				RequestHeaders:             http.Header{"Authorization": {"Bearer unused-candidate"}},
				Body:                       []byte(tc.body),
			})
			if string(resp.Body) != tc.want {
				t.Fatalf("filtered catalog = %s, want %s", resp.Body, tc.want)
			}
		})
	}
}

func TestModelCatalogSuppressesOldHostAndPreservesAnonymousListing(t *testing.T) {
	useGrantTestStore(t)
	for _, tc := range []struct {
		name   string
		format string
		body   string
		want   string
	}{
		{"OpenAI", "openai", `{"object":"list","data":[{"id":"restricted"}]}`, `{"data":[],"object":"list"}`},
		{"Claude", "claude", `{"data":[{"id":"restricted"}],"has_more":false,"first_id":"restricted","last_id":"restricted"}`, `{"data":[],"first_id":"","has_more":false,"last_id":""}`},
		{"Gemini", "gemini", `{"models":[{"name":"models/restricted"}]}`, `{"models":[]}`},
		{"Codex", "openai", `{"models":[{"slug":"restricted"}]}`, `{"models":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy := map[string]any{"SourceFormat": tc.format, "Body": []byte(tc.body)}
			env := callMethod(t, pluginabi.MethodResponseInterceptAfter, legacy)
			var resp pluginapi.ResponseInterceptResponse
			if !env.OK || json.Unmarshal(env.Result, &resp) != nil {
				t.Fatalf("invalid interceptor response: %+v", env)
			}
			if string(resp.Body) != tc.want {
				t.Fatalf("old host exposed catalog %s, want %s", resp.Body, tc.want)
			}
			resp = runCatalogIntercept(t, pluginapi.ResponseInterceptRequest{
				SourceFormat: tc.format, ModelCatalog: true, Body: []byte(tc.body),
			})
			if string(resp.Body) != tc.body {
				t.Fatalf("paired host's anonymous catalog changed: %s", resp.Body)
			}
		})
	}
}

func TestInterceptLegacyUnrestricted(t *testing.T) {
	useGrantTestStore(t)
	resp := runIntercept(t, pluginabi.MethodRequestInterceptBefore, pluginapi.RequestInterceptRequest{
		SourceFormat:               "openai",
		Model:                      "xai/grok-4.6",
		AuthenticatedPrincipalHash: hashSecret("sk-legacy-not-a-grant"),
		Body:                       []byte(`{"model":"xai/grok-4.6","messages":[{"role":"user","content":"hi"}]}`),
	})
	if resp.Terminate {
		t.Fatal("legacy key must stay unrestricted")
	}
}

func dispatchKeys(t *testing.T, method, path string, query map[string][]string, body any) pluginapi.ManagementResponse {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	out, err := managementDispatch(&pluginapi.ManagementRequest{
		Method:  method,
		Path:    path,
		Headers: http.Header{"Authorization": []string{"Bearer mgmt"}},
		Query:   query,
		Body:    raw,
	})
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	if json.Unmarshal(out, &env) != nil || !env.OK {
		t.Fatalf("envelope %s", out)
	}
	var resp pluginapi.ManagementResponse
	if json.Unmarshal(env.Result, &resp) != nil {
		t.Fatal("result")
	}
	return resp
}

func TestFleetKeyCreateListRestrictRevoke(t *testing.T) {
	useGrantTestStore(t)
	const secret = "sk-flt-cccccccccccccccccccccccccccccccc"
	var proxy []string
	listProxyKeys = func(http.Header) ([]string, error) { return append([]string{}, proxy...), nil }
	putProxyKeys = func(_ http.Header, keys []string) error {
		proxy = append([]string{}, keys...)
		return nil
	}
	generateSecret = func() (string, error) { return secret, nil }
	generateGrantID = func() (string, error) { return "k_fixed", nil }

	created := dispatchKeys(t, http.MethodPost, "/v0/management/fleet/keys", nil, map[string]any{
		"name": "pi", "mode": "all",
	})
	if created.StatusCode != 200 {
		t.Fatalf("create status %d %s", created.StatusCode, created.Body)
	}
	var createDoc map[string]any
	if json.Unmarshal(created.Body, &createDoc) != nil {
		t.Fatal(created.Body)
	}
	if createDoc["secret"] != secret {
		t.Fatalf("secret once = %v", createDoc["secret"])
	}
	if !reflect.DeepEqual(proxy, []string{secret}) {
		t.Fatal("creation did not register the returned key")
	}

	listed := dispatchKeys(t, http.MethodGet, "/v0/management/fleet/keys", nil, nil)
	if strings.Contains(string(listed.Body), secret) {
		t.Fatal("GET leaked secret")
	}
	var listDoc struct{ Keys []publicGrant }
	if listed.StatusCode != http.StatusOK || json.Unmarshal(listed.Body, &listDoc) != nil {
		t.Fatalf("list %d %s", listed.StatusCode, listed.Body)
	}
	if len(listDoc.Keys) != 1 || listDoc.Keys[0].ID != "k_fixed" || listDoc.Keys[0].Prefix != "sk-flt-c…cccc" || !listDoc.Keys[0].Live {
		t.Fatalf("list key = %+v", listDoc.Keys)
	}

	patched := dispatchKeys(t, http.MethodPatch, "/v0/management/fleet/keys", nil, map[string]any{
		"id": "k_fixed", "mode": "list", "models": []string{"openai/gpt-6-astra"},
	})
	if patched.StatusCode != 200 {
		t.Fatalf("patch %d %s", patched.StatusCode, patched.Body)
	}
	principalHash := hashSecret(secret)
	if !grantAllowsRequest(principalHash, pluginapi.RequestInterceptRequest{Model: "openai/gpt-6-astra"}) ||
		grantAllowsRequest(principalHash, pluginapi.RequestInterceptRequest{Model: "xai/grok-4.6"}) {
		t.Fatal("patch did not persist the effective model restriction")
	}

	revoked := dispatchKeys(t, http.MethodDelete, "/v0/management/fleet/keys", map[string][]string{"id": {"k_fixed"}}, nil)
	if revoked.StatusCode != 200 {
		t.Fatalf("revoke %d %s", revoked.StatusCode, revoked.Body)
	}
	if len(proxy) != 0 {
		t.Fatal("revocation did not remove the proxy key")
	}
	store, err := loadGrantStore()
	if err != nil || len(store.Grants) != 0 {
		t.Fatalf("revocation left %d grants on disk, err=%v", len(store.Grants), err)
	}
}

func TestFleetKeyAdopt(t *testing.T) {
	useGrantTestStore(t)
	legacy := "sk-legacy-dddddddddddddddddddddddddddddddd"
	proxy := []string{legacy, "sk-legacy-another-fixture"}
	listCalls := 0
	listProxyKeys = func(http.Header) ([]string, error) {
		listCalls++
		return append([]string{}, proxy...), nil
	}
	putProxyKeys = func(_ http.Header, keys []string) error {
		proxy = append([]string{}, keys...)
		return nil
	}
	for _, body := range []map[string]any{{"name": "missing index"}, {"index": nil}} {
		rejected := dispatchKeys(t, http.MethodPost, "/v0/management/fleet/keys/adopt", nil, body)
		if rejected.StatusCode != http.StatusBadRequest || !strings.Contains(string(rejected.Body), "invalid_body") {
			t.Fatalf("adoption without an index = %d %s", rejected.StatusCode, rejected.Body)
		}
	}
	if listCalls != 0 {
		t.Fatal("adoption without an index reached the proxy key list")
	}
	adopted := dispatchKeys(t, http.MethodPost, "/v0/management/fleet/keys/adopt", nil, map[string]any{
		"index": 0, "name": "harness", "mode": "all",
	})
	if adopted.StatusCode != 200 {
		t.Fatalf("adopt %d %s", adopted.StatusCode, adopted.Body)
	}
	if len(proxy) != 2 || proxy[0] != legacy || proxy[1] != "sk-legacy-another-fixture" {
		t.Fatal("adoption changed the proxy key list")
	}
	listed := dispatchKeys(t, http.MethodGet, "/v0/management/fleet/keys", nil, nil)
	if strings.Contains(string(listed.Body), legacy) {
		t.Fatal("adopt list leaked secret")
	}
	var listDoc struct {
		Keys   []publicGrant
		Legacy []legacyKeyView
	}
	if listed.StatusCode != http.StatusOK || json.Unmarshal(listed.Body, &listDoc) != nil {
		t.Fatalf("list %d %s", listed.StatusCode, listed.Body)
	}
	if len(listDoc.Keys) != 1 || listDoc.Keys[0].Name != "harness" || !listDoc.Keys[0].Live ||
		len(listDoc.Legacy) != 1 || listDoc.Legacy[0].Index != 1 {
		t.Fatalf("adoption did not target index zero: %s", listed.Body)
	}
}

func TestFleetKeyCreateRollsBackGrantOnProxyFailure(t *testing.T) {
	useGrantTestStore(t)
	const secret = "sk-flt-eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	writeCalls := 0
	listProxyKeys = func(http.Header) ([]string, error) { return nil, nil }
	putProxyKeys = func(_ http.Header, keys []string) error {
		writeCalls++
		if !reflect.DeepEqual(keys, []string{secret}) {
			t.Fatal("proxy write received the wrong key list")
		}
		store, err := loadGrantStore()
		if err != nil || len(store.Grants) != 1 || store.Grants[0].ID != "k_rollback" {
			t.Fatal("grant was not stored before the proxy write")
		}
		return os.ErrPermission
	}
	generateSecret = func() (string, error) { return secret, nil }
	generateGrantID = func() (string, error) { return "k_rollback", nil }
	resp := dispatchKeys(t, http.MethodPost, "/v0/management/fleet/keys", nil, map[string]any{"name": "x", "mode": "all"})
	if resp.StatusCode != http.StatusBadGateway || writeCalls != 1 {
		t.Fatalf("create status = %d, proxy writes = %d", resp.StatusCode, writeCalls)
	}
	store, err := loadGrantStore()
	if err != nil {
		t.Fatal(err)
	}
	if len(store.Grants) != 0 {
		t.Fatalf("rollback left %d grants", len(store.Grants))
	}
}

func TestFleetKeyPatchReportsUnavailableLiveStatus(t *testing.T) {
	useGrantTestStore(t)
	g := fleetKeyGrant{ID: "k_patch", Name: "old name", KeyHash: hashSecret("test-live-key"), Mode: grantModeAll}
	if err := saveGrantStore(fleetKeyStore{Grants: []fleetKeyGrant{g}}); err != nil {
		t.Fatal(err)
	}
	listProxyKeys = func(http.Header) ([]string, error) { return nil, os.ErrPermission }
	resp := dispatchKeys(t, http.MethodPatch, "/v0/management/fleet/keys", nil, map[string]any{
		"id": g.ID, "name": "new name",
	})
	var doc struct {
		Error string
		Saved bool
		Key   *publicGrant
	}
	if err := json.Unmarshal(resp.Body, &doc); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadGateway || doc.Error != "live_status_unavailable" || !doc.Saved || doc.Key != nil {
		t.Fatalf("PATCH returned %d %s", resp.StatusCode, resp.Body)
	}
	saved, err := grantForHash(g.KeyHash)
	if err != nil || saved == nil || saved.Name != "new name" {
		t.Fatal("PATCH lost the saved rename")
	}
}

func TestFleetKeyStateUsesProxyMembership(t *testing.T) {
	useGrantTestStore(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PXPIPE_MODELS", "")
	useQuotaSource(t, fakeQuota{snap: map[string]providerQuota{}})
	oldHostHTTP := hostHTTP
	hostHTTP = func(pluginapi.HTTPRequest) (*pluginapi.HTTPResponse, error) {
		return &pluginapi.HTTPResponse{StatusCode: http.StatusServiceUnavailable}, nil
	}
	t.Cleanup(func() { hostHTTP = oldHostHTTP })
	if err := saveGrantStore(fleetKeyStore{Grants: []fleetKeyGrant{
		{ID: "k_live", KeyHash: hashSecret("test-live-key"), Mode: grantModeAll},
		{ID: "k_inactive", KeyHash: hashSecret("test-inactive-key"), Mode: grantModeAll},
	}}); err != nil {
		t.Fatal(err)
	}
	listProxyKeys = func(headers http.Header) ([]string, error) {
		if headers.Get("Authorization") != "Bearer mgmt" {
			t.Fatal("key lookup did not receive management authorization")
		}
		return []string{"test-live-key"}, nil
	}
	var listed []publicGrant
	for _, resource := range []string{"keys", "state"} {
		resp := dispatchKeys(t, http.MethodGet, "/v0/management/fleet/"+resource, nil, nil)
		var doc struct{ Keys []publicGrant }
		if resp.StatusCode != http.StatusOK || json.Unmarshal(resp.Body, &doc) != nil {
			t.Fatalf("%s status = %d, body = %s", resource, resp.StatusCode, resp.Body)
		}
		if len(doc.Keys) != 2 || doc.Keys[0].ID != "k_live" || !doc.Keys[0].Live || doc.Keys[1].ID != "k_inactive" || doc.Keys[1].Live {
			t.Fatalf("%s keys = %+v", resource, doc.Keys)
		}
		if resource == "keys" {
			listed = doc.Keys
		} else if !reflect.DeepEqual(listed, doc.Keys) {
			t.Fatal("state and key listing disagree")
		}
	}
}
