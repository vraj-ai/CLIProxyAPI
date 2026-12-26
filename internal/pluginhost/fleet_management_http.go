package pluginhost

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func (h *Host) callFleetManagement(ctx context.Context, raw []byte) ([]byte, error) {
	if hostCallbackPluginIDFromContext(ctx) != "fleet" {
		return nil, fmt.Errorf("Fleet management callback requires the fleet plugin")
	}
	req, callbackID, operationID, err := decodeHostHTTPRequestWithOperationID(raw)
	if err != nil {
		return nil, err
	}
	switch {
	case req.URL == "/v0/management/api-keys" && (req.Method == http.MethodGet || req.Method == http.MethodPut):
	case req.URL == "/v0/management/served-models" && req.Method == http.MethodGet:
	default:
		return nil, fmt.Errorf("unsupported Fleet management method or path")
	}
	operation, err := h.acquireHostHTTPOperation(ctx, callbackID, operationID)
	if err != nil {
		return nil, err
	}
	defer operation.finish()
	ctx = operation.ctx
	if req.Method == http.MethodGet {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
	}

	cfg := h.currentRuntimeConfig()
	endpoint, err := fleetManagementEndpoint(cfg, req.URL)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, req.Method, endpoint.String(), bytes.NewReader(req.Body))
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"Authorization", "X-Management-Key"} {
		if value := http.Header(req.Headers).Get(name); value != "" {
			httpReq.Header.Set(name, value)
		}
	}
	if req.Method == http.MethodPut {
		httpReq.Header.Set("Content-Type", "application/json")
	}

	// A dedicated transport avoids proxy settings, caller dialers and upstream request logging.
	transport := &http.Transport{DisableKeepAlives: true}
	if cfg.TLS.Enable {
		transport.TLSClientConfig, err = fleetManagementTLS(cfg.TLS.Cert)
		if err != nil {
			return nil, err
		}
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(pluginapi.HTTPResponse{StatusCode: resp.StatusCode, Body: body})
}

func fleetManagementEndpoint(cfg *config.Config, path string) (url.URL, error) {
	if cfg == nil || cfg.Port < 1 || cfg.Port > 65535 {
		return url.URL{}, fmt.Errorf("Fleet management listener is unavailable")
	}
	bind := strings.TrimPrefix(strings.TrimSuffix(cfg.Host, "]"), "[")
	addr := netip.AddrFrom4([4]byte{127, 0, 0, 1})
	if bind != "" && !strings.EqualFold(bind, "localhost") {
		ip, err := netip.ParseAddr(bind)
		if err != nil || (!ip.Unmap().IsLoopback() && !ip.IsUnspecified()) {
			return url.URL{}, fmt.Errorf("Fleet management listener has no trusted loopback address")
		}
		switch {
		case ip.Unmap().IsLoopback():
			addr = ip.Unmap()
		case ip.Is6():
			addr = netip.IPv6Loopback()
		}
	}
	scheme := "http"
	if cfg.TLS.Enable {
		scheme = "https"
	}
	return url.URL{Scheme: scheme, Host: net.JoinHostPort(addr.String(), strconv.Itoa(cfg.Port)), Path: path}, nil
}

func fleetManagementTLS(path string) (*tls.Config, error) {
	certPEM, err := os.ReadFile(strings.TrimSpace(path))
	if err != nil {
		return nil, fmt.Errorf("read Fleet management listener certificate: %w", err)
	}
	for len(certPEM) > 0 {
		var block *pem.Block
		block, certPEM = pem.Decode(certPEM)
		if block == nil {
			break
		}
		if block.Type == "CERTIFICATE" {
			// The configured leaf identifies this listener even without a loopback IP SAN.
			return &tls.Config{
				InsecureSkipVerify: true,
				VerifyConnection: func(state tls.ConnectionState) error {
					if len(state.PeerCertificates) == 0 || !bytes.Equal(state.PeerCertificates[0].Raw, block.Bytes) {
						return fmt.Errorf("Fleet management listener certificate does not match configuration")
					}
					return nil
				},
			}, nil
		}
	}
	return nil, fmt.Errorf("Fleet management listener certificate is missing")
}
