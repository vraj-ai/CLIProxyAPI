package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

type identityCaptureHost struct {
	beforeRequests []pluginapi.RequestInterceptRequest
	afterRequests  []pluginapi.RequestInterceptRequest
	responses      []pluginapi.ResponseInterceptRequest
}

func (h *identityCaptureHost) InterceptRequestBeforeAuth(_ context.Context, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	h.beforeRequests = append(h.beforeRequests, req)
	return pluginapi.RequestInterceptResponse{Headers: http.Header{"Authorization": {"Bearer rewritten-by-plugin"}}}
}

func (h *identityCaptureHost) InterceptRequestAfterAuth(_ context.Context, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	h.afterRequests = append(h.afterRequests, req)
	return pluginapi.RequestInterceptResponse{}
}

func (h *identityCaptureHost) InterceptResponse(_ context.Context, req pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
	h.responses = append(h.responses, req)
	return pluginapi.ResponseInterceptResponse{}
}

func (*identityCaptureHost) InterceptStreamChunk(context.Context, pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
	return pluginapi.StreamChunkInterceptResponse{}
}

func TestPluginInterceptorsReceiveAuthenticatedPrincipal(t *testing.T) {
	server := newTestServer(t)
	host := &identityCaptureHost{}
	server.handlers.SetPluginHost(host)
	server.handlers.AuthManager.RegisterExecutor(&codexSearchCaptureExecutor{})
	credential := &auth.Auth{ID: "plugin-principal-test", Provider: "codex", Status: auth.StatusActive}
	if _, err := server.handlers.AuthManager.Register(context.Background(), credential); err != nil {
		t.Fatal(err)
	}
	models := registry.GetGlobalRegistry()
	models.RegisterClient(credential.ID, credential.Provider, []*registry.ModelInfo{{ID: "principal-test-model"}})
	t.Cleanup(func() { models.UnregisterClient(credential.ID) })
	wantHash := fmt.Sprintf("%x", sha256.Sum256([]byte("test-key")))

	for _, tc := range []struct {
		name      string
		query     string
		keyHeader string
	}{
		{name: "alternate header", keyHeader: "X-Api-Key"},
		{name: "query parameter", query: "?key=test-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host.beforeRequests, host.afterRequests, host.responses = nil, nil, nil
			send := func(method, path, body string) {
				t.Helper()
				req := httptest.NewRequest(method, path+tc.query, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer invalid-candidate")
				req.Header.Set("X-Authenticated-Principal-Hash", "untrusted")
				if tc.keyHeader != "" {
					req.Header.Set(tc.keyHeader, "test-key")
				}
				recorder := httptest.NewRecorder()
				server.engine.ServeHTTP(recorder, req)
				if recorder.Code != http.StatusOK {
					t.Fatalf("%s status = %d, body = %s", path, recorder.Code, recorder.Body.String())
				}
			}
			send(http.MethodPost, "/v1/chat/completions", `{"model":"principal-test-model","messages":[{"role":"user","content":"hello"}]}`)
			if len(host.beforeRequests) != 1 || host.beforeRequests[0].AuthenticatedPrincipalHash != wantHash {
				t.Fatal("before interceptor did not receive the authenticated principal")
			}
			if len(host.afterRequests) != 1 || host.afterRequests[0].AuthenticatedPrincipalHash != wantHash {
				t.Fatal("after interceptor did not retain the authenticated principal")
			}
			if len(host.responses) != 1 || host.responses[0].ModelCatalog {
				t.Fatal("ordinary execution response was not distinguished from the catalog")
			}
			send(http.MethodGet, "/v1/models", "")
			if len(host.responses) != 2 || !host.responses[1].ModelCatalog || host.responses[1].AuthenticatedPrincipalHash != wantHash {
				t.Fatal("catalog interceptor did not receive the authenticated principal")
			}
		})
	}
}

func TestManagementServedModelsUsesManagementAuth(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "test-management-key")
	server := newTestServer(t)
	models := registry.GetGlobalRegistry()
	const clientID = "management-served-models-test"
	models.RegisterClient(clientID, "openai", []*registry.ModelInfo{{ID: "test-inventory-a"}, {ID: "test-inventory-b"}})
	t.Cleanup(func() { models.UnregisterClient(clientID) })

	for _, tc := range []struct {
		name string
		key  string
		want int
	}{
		{name: "no key", want: http.StatusUnauthorized},
		{name: "proxy key", key: "test-key", want: http.StatusUnauthorized},
		{name: "management key", key: "test-management-key", want: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v0/management/served-models", nil)
			if tc.key != "" {
				req.Header.Set("X-Management-Key", tc.key)
			}
			recorder := httptest.NewRecorder()
			server.engine.ServeHTTP(recorder, req)
			if recorder.Code != tc.want {
				t.Fatalf("status = %d, want %d; body = %s", recorder.Code, tc.want, recorder.Body.String())
			}
			if tc.want != http.StatusOK {
				return
			}
			var doc struct {
				Data []struct{ ID string }
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &doc); err != nil {
				t.Fatal(err)
			}
			got := map[string]bool{}
			for _, model := range doc.Data {
				got[model.ID] = true
			}
			if !reflect.DeepEqual(got, map[string]bool{"test-inventory-a": true, "test-inventory-b": true}) {
				t.Fatalf("inventory = %v", got)
			}
		})
	}
}
