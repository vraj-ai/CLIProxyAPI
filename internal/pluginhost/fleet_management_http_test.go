package pluginhost

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func TestFleetManagementCallbackUsesOnlyTrustedLoopback(t *testing.T) {
	var outsideCalls atomic.Int32
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outsideCalls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer outside.Close()
	t.Setenv("HTTP_PROXY", outside.URL)
	t.Setenv("HTTPS_PROXY", outside.URL)
	t.Setenv("NO_PROXY", "")

	for _, protocol := range []string{"http", "https"} {
		t.Run(protocol, func(t *testing.T) {
			var requests atomic.Int32
			local := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Header.Get("Authorization") != "Bearer fixture" || r.Header.Get("X-Management-Key") != "fixture" {
					t.Error("management authentication headers missing")
				}
				for _, name := range []string{"Cookie", "Proxy-Authorization", "X-Forwarded-For"} {
					if r.Header.Get(name) != "" {
						t.Errorf("callback forwarded %s", name)
					}
				}
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v0/management/api-keys":
					_, _ = io.WriteString(w, `{"api-keys":[]}`)
				case r.Method == http.MethodGet && r.URL.Path == "/v0/management/served-models":
					http.Redirect(w, r, outside.URL, http.StatusTemporaryRedirect)
				case r.Method == http.MethodPut && r.URL.Path == "/v0/management/api-keys":
					body, err := io.ReadAll(r.Body)
					if err != nil || string(body) != `["fixture-key"]` || r.Header.Get("Content-Type") != "application/json" {
						t.Error("management PUT did not relay JSON")
					}
					http.Redirect(w, r, "/redirect-target", http.StatusTemporaryRedirect)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer local.Close()
			cfg := &config.Config{Host: "localhost", Port: local.Listener.Addr().(*net.TCPAddr).Port}
			cfg.ProxyURL = outside.URL
			if protocol == "https" {
				local.StartTLS()
				cfg.TLS.Enable = true
				cfg.TLS.Cert = filepath.Join(t.TempDir(), "certificate.pem")
				if err := os.WriteFile(cfg.TLS.Cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: local.Certificate().Raw}), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				local.Start()
			}
			host := New()
			host.ApplyConfig(context.Background(), cfg)
			caller := withHostCallbackPluginID(context.Background(), "fleet")
			call := func(ctx context.Context, method, path string, body []byte) ([]byte, error) {
				raw, err := json.Marshal(rpcHostHTTPRequest{
					Method: method, URL: path, Body: body,
					Headers: httpHeader{
						"Authorization":       {"Bearer fixture"},
						"X-Management-Key":    {"fixture"},
						"Cookie":              {"fixture"},
						"Proxy-Authorization": {"fixture"},
						"X-Forwarded-For":     {"192.0.2.1"},
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				return host.callFromPlugin(ctx, "host.http.do_fleet_management", raw)
			}
			for _, want := range []struct {
				method, path, body string
				status             int
			}{
				{http.MethodGet, "/v0/management/api-keys", "", http.StatusOK},
				{http.MethodGet, "/v0/management/served-models", "", http.StatusTemporaryRedirect},
				{http.MethodPut, "/v0/management/api-keys", `["fixture-key"]`, http.StatusTemporaryRedirect},
			} {
				raw, err := call(caller, want.method, want.path, []byte(want.body))
				var env struct {
					OK     bool
					Result pluginapi.HTTPResponse
				}
				if err != nil || json.Unmarshal(raw, &env) != nil || !env.OK || env.Result.StatusCode != want.status {
					t.Fatalf("%s %s: response = %s, error = %v", want.method, want.path, raw, err)
				}
			}
			if _, err := call(caller, http.MethodGet, outside.URL, nil); err == nil {
				t.Error("callback accepted an arbitrary URL")
			}
			if _, err := call(caller, http.MethodPut, "/v0/management/served-models", nil); err == nil {
				t.Error("callback accepted an unsupported method")
			}
			if _, err := call(context.Background(), http.MethodGet, "/v0/management/api-keys", nil); err == nil {
				t.Error("callback accepted an unaffiliated plugin")
			}
			if cfg.TLS.Enable {
				wrongCert := append([]byte(nil), local.Certificate().Raw...)
				wrongCert[len(wrongCert)-1] ^= 1
				if err := os.WriteFile(cfg.TLS.Cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: wrongCert}), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := call(caller, http.MethodGet, "/v0/management/api-keys", nil); err == nil {
					t.Error("callback accepted a mismatched listener certificate")
				}
			}
			if got := requests.Load(); got != 3 {
				t.Errorf("loopback requests = %d, want 3", got)
			}
		})
	}
	if got := outsideCalls.Load(); got != 0 {
		t.Errorf("proxy or redirect received %d requests", got)
	}
}

func TestFleetManagementEndpointRejectsNonLoopbackBind(t *testing.T) {
	for _, bind := range []string{"192.0.2.1", "other.invalid"} {
		if _, err := fleetManagementEndpoint(&config.Config{Host: bind, Port: 8317}, "/v0/management/api-keys"); err == nil {
			t.Errorf("callback accepted bind %q", bind)
		}
	}
}
