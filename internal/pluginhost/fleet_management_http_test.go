package pluginhost

import (
	"context"
	"encoding/json"

	"io"
	"net"
	"net/http"
	"net/http/httptest"

	"sync/atomic"
	"testing"
	"time"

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
			var leaf []byte
			if protocol == "https" {
				local.StartTLS()
				leaf = local.Certificate().Raw
			} else {
				local.Start()
			}
			host := New()
			host.SetFleetListener(local.Listener.Addr(), leaf)
			// Reloading these values does not replace the running listener.
			cfg.Port = outside.Listener.Addr().(*net.TCPAddr).Port
			cfg.TLS.Enable = protocol != "https"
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
			if leaf != nil {
				wrongCert := append([]byte(nil), local.Certificate().Raw...)
				wrongCert[len(wrongCert)-1] ^= 1
				host.SetFleetListener(local.Listener.Addr(), wrongCert)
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
	host := New()
	host.SetFleetListener(&net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 8317}, nil)
	if host.fleetListener.endpoint.Host != "" {
		t.Fatal("callback accepted non-loopback listener")
	}
}

func TestFleetManagementReadStopsWhenCallerDisconnects(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer local.Close()
	defer close(release)
	host := New()
	host.SetFleetListener(local.Listener.Addr(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	id, closeCallback := host.openCallbackContextForPlugin(ctx, "fleet")
	defer closeCallback()
	raw, _ := json.Marshal(rpcHostHTTPRequest{HostCallbackID: id, Method: http.MethodGet, URL: "/v0/management/api-keys"})
	done := make(chan error, 1)
	go func() {
		_, err := host.callFleetManagement(withHostCallbackPluginID(context.Background(), "fleet"), raw)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("loopback read never started")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("incomplete response returned success")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("disconnected client left the callback reading")
	}
}
