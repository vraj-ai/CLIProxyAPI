package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func TestFleetInventoryUsesDedicatedManagementCallback(t *testing.T) {
	original := callHost
	t.Cleanup(func() { callHost = original })

	var calls []hostHTTPRequest
	callHost = func(method string, payload []byte) ([]byte, error) {
		if method != "host.http.do_fleet_management" {
			t.Errorf("callback method = %q", method)
		}
		var req hostHTTPRequest
		if err := json.Unmarshal(payload, &req); err != nil {
			t.Error(err)
		}
		calls = append(calls, req)
		return nil, fmt.Errorf("callback unavailable")
	}

	headers := http.Header{
		"Authorization":    {"Bearer fixture"},
		"X-Management-Key": {"fixture"},
		"Cookie":           {"session=fixture"},
	}
	if _, err := readProxyKeys(headers); err == nil {
		t.Fatal("lookup reported success without callback support")
	}
	if err := writeProxyKeys(headers, []string{"fixture-key"}); err == nil {
		t.Fatal("write reported success without callback support")
	}
	if got := servedModels(headers); len(got) != 0 {
		t.Fatalf("served models = %v", got)
	}
	if _, err := hostHTTP(pluginapi.HTTPRequest{
		Method: http.MethodGet, URL: "http://other.invalid/", Headers: http.Header{"x-management-key": {"fixture"}},
	}); err == nil {
		t.Fatal("outbound callback accepted a management header")
	}
	if len(calls) != 3 {
		t.Fatalf("callback count = %d, want exactly one per operation", len(calls))
	}
	for i, want := range []struct{ method, path string }{
		{http.MethodGet, "/v0/management/api-keys"},
		{http.MethodPut, "/v0/management/api-keys"},
		{http.MethodGet, "/v0/management/served-models"},
	} {
		got := calls[i]
		if got.Method != want.method || got.URL != want.path {
			t.Errorf("callback %d = %s %s", i, got.Method, got.URL)
		}
		if len(got.Headers) != 2 || got.Headers.Get("Authorization") != "Bearer fixture" || got.Headers.Get("X-Management-Key") != "fixture" {
			t.Errorf("callback %d did not send exactly the management headers", i)
		}
	}
}

func TestFleetInventoryKeepsSavedGrantsWhenMembershipIsUnknown(t *testing.T) {
	useGrantTestStore(t)
	listProxyKeys = readProxyKeys
	original := hostHTTP
	t.Cleanup(func() { hostHTTP = original })
	grant := fleetKeyGrant{ID: "k_saved", Name: "saved grant", KeyHash: hashSecret("fixture-key"), Mode: grantModeAll}
	if err := saveGrantStore(fleetKeyStore{Grants: []fleetKeyGrant{grant}}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, body, wantLive string
		status               int
	}{
		{name: "unavailable", status: http.StatusBadGateway, wantLive: "null"},
		{name: "missing inventory", status: http.StatusOK, body: `{}`, wantLive: "null"},
		{name: "empty inventory", status: http.StatusOK, body: `{"api-keys":null}`, wantLive: "false"},
		{name: "present", status: http.StatusOK, body: `{"api-keys":["fixture-key"]}`, wantLive: "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hostHTTP = func(pluginapi.HTTPRequest) (*pluginapi.HTTPResponse, error) {
				return &pluginapi.HTTPResponse{StatusCode: tc.status, Body: []byte(tc.body)}, nil
			}
			resp := dispatchKeys(t, http.MethodGet, "/v0/management/fleet/keys", nil, nil)
			type grantView struct {
				ID, Name string
				Live     json.RawMessage
			}
			var doc struct {
				Keys                []grantView
				Legacy              []legacyKeyView
				LiveStatusAvailable bool `json:"live_status_available"`
			}
			if resp.StatusCode != http.StatusOK || json.Unmarshal(resp.Body, &doc) != nil {
				t.Fatalf("inventory = %d %s", resp.StatusCode, resp.Body)
			}
			if doc.Legacy == nil || doc.LiveStatusAvailable != (tc.wantLive != "null") ||
				len(doc.Keys) != 1 || doc.Keys[0].ID != grant.ID || doc.Keys[0].Name != grant.Name || string(doc.Keys[0].Live) != tc.wantLive {
				t.Fatalf("inventory = %s", resp.Body)
			}
			hubJSON, err := json.Marshal(publicGrantsForHub(nil))
			var hub []grantView
			if err != nil || json.Unmarshal(hubJSON, &hub) != nil || len(hub) != 1 || hub[0].ID != grant.ID || string(hub[0].Live) != tc.wantLive {
				t.Fatalf("hub grants = %s, error = %v", hubJSON, err)
			}
		})
	}
}

func TestInventoryReadForwardsOnlyHostCallbackID(t *testing.T) {
	useGrantTestStore(t)
	listProxyKeys = readProxyKeys
	original := callHost
	t.Cleanup(func() { callHost = original })
	called := false
	callHost = func(method string, payload []byte) ([]byte, error) {
		called = true
		var req hostHTTPRequest
		if json.Unmarshal(payload, &req) != nil || req.HostCallbackID != "outer" || req.Headers.Get(callbackMetadata) != "" {
			t.Fatal("management GET lost or exposed the callback ID")
		}
		return nil, fmt.Errorf("fixture")
	}
	_, err := handleMethod("management.handle", []byte(`{"Method":"GET","Path":"/v0/management/fleet/keys","host_callback_id":"outer","Headers":{":fleet-callback-id":["untrusted"]}}`))
	if err != nil || !called {
		t.Fatalf("dispatch failed: %v", err)
	}
}
