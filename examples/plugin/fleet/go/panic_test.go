package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	pluginapi "github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func TestHandleMethodNilQuotaUsesDefaultSource(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	bin := t.TempDir()
	stub := "#!/bin/sh\n[ \"$1\" = --force ] || exit 1\nprintf '%s\\n' '{\"schema\":\"openusage.limits.v1\",\"providers\":{\"cli-fixture\":{\"plan\":\"test-plan\"}}}'\n"
	if err := os.WriteFile(filepath.Join(bin, "openusage"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	useQuotaSource(t, nil)

	env := callMethod(t, "management.handle", pluginapi.ManagementRequest{Method: http.MethodGet, Path: "/v0/management/fleet/state"})
	if !env.OK {
		t.Fatalf("nil quota source broke hub state: %+v", env)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.quotaCache.fetching || state.quotaCache.err != nil || state.quotaCache.snap["cli-fixture"].Plan != "test-plan" {
		t.Fatalf("default quota source was not fetched successfully: %+v", state.quotaCache)
	}
}

type panicQuota struct{}

func (panicQuota) fetch(context.Context) (map[string]providerQuota, error) {
	panic("quota source exploded")
}

func TestHandleMethodPanicReturnsErrorAndDoesNotWedgeQuota(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	useQuotaSource(t, panicQuota{})

	raw, _ := json.Marshal(pluginapi.ManagementRequest{Method: http.MethodGet, Path: "/v0/management/fleet/state"})
	if _, err := handleMethod("management.handle", raw); err == nil {
		t.Fatal("expected panic to surface as an error")
	}

	state.mu.Lock()
	fetching := state.quotaCache.fetching
	state.quota = fakeQuota{snap: map[string]providerQuota{"recovered": {Plan: "test-plan"}}}
	state.mu.Unlock()
	if fetching {
		t.Fatal("quota cache left in fetching state after panic")
	}
	if snap, err := quotaCached(); err != nil || snap["recovered"].Plan != "test-plan" {
		t.Fatalf("quota did not recover after panic: %v %v", snap, err)
	}
}
