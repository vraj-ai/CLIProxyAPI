package pluginhost

import (
	"bytes"
	"context"
	"crypto/tls"

	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"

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
	h.mu.Lock()
	listener := h.fleetListener
	h.mu.Unlock()
	if listener.endpoint.Host == "" {
		return nil, fmt.Errorf("Fleet management listener has no trusted loopback address")
	}
	endpoint := listener.endpoint
	endpoint.Path = req.URL
	httpReq, err := http.NewRequestWithContext(operation.ctx, req.Method, endpoint.String(), bytes.NewReader(req.Body))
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
	if listener.leaf != nil {
		// Pin the actual listener certificate, which may have no loopback IP SAN.
		transport.TLSClientConfig = &tls.Config{
			InsecureSkipVerify: true,
			VerifyConnection: func(state tls.ConnectionState) error {
				if len(state.PeerCertificates) == 0 || !bytes.Equal(state.PeerCertificates[0].Raw, listener.leaf) {
					return fmt.Errorf("Fleet management listener certificate does not match")
				}
				return nil
			},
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

type fleetListener struct {
	endpoint url.URL
	leaf     []byte
}

// SetFleetListener binds management calls to the running server. A config
// reload may change the next bind address or certificate without rebinding.
func (h *Host) SetFleetListener(addr net.Addr, leaf []byte) {
	var listener fleetListener
	if tcp, ok := addr.(*net.TCPAddr); ok && tcp.Port > 0 && tcp.Port <= 65535 {
		ip := tcp.AddrPort().Addr().Unmap()
		if ip.IsUnspecified() {
			if ip.Is6() {
				ip = netip.IPv6Loopback()
			} else {
				ip = netip.AddrFrom4([4]byte{127, 0, 0, 1})
			}
		}
		if ip.IsLoopback() {
			listener.endpoint = url.URL{Scheme: "http", Host: netip.AddrPortFrom(ip, uint16(tcp.Port)).String()}
			if leaf != nil {
				listener.endpoint.Scheme = "https"
				listener.leaf = bytes.Clone(leaf)
			}
		}
	}
	h.mu.Lock()
	h.fleetListener = listener
	h.mu.Unlock()
}
