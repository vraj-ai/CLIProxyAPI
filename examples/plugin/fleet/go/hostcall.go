package main

// hostcall.go: synchronous host API bridge. The host stores its callback via
// fleet_host_store at init; callHost crosses back into it for capabilities
// like host.http.do so the plugin never needs its own network policy.

/*
#include "hostapi.h"
*/
import "C"

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unsafe"

	pluginabi "github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	pluginapi "github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

var callHost = func(method string, payload []byte) ([]byte, error) {
	if C.fleet_host_ref() == nil {
		return nil, fmt.Errorf("host api unavailable")
	}
	cMethod := C.CString(method)
	defer C.free(unsafe.Pointer(cMethod))
	var reqPtr *C.uint8_t
	if len(payload) > 0 {
		reqPtr = (*C.uint8_t)(C.CBytes(payload))
		defer C.free(unsafe.Pointer(reqPtr))
	}
	var resp C.cliproxy_buffer
	if rc := C.fleet_host_call(cMethod, reqPtr, C.size_t(len(payload)), &resp); rc != 0 {
		return nil, fmt.Errorf("host call %s failed: rc=%d", method, int(rc))
	}
	if resp.ptr == nil || resp.len == 0 {
		return nil, nil
	}
	out := C.GoBytes(unsafe.Pointer(resp.ptr), C.int(resp.len))
	C.fleet_host_free(resp.ptr, resp.len)
	return out, nil
}

// hostHTTPRequest is the host.http.do wire shape — the host decodes lowercase
// keys, not the pluginapi.HTTPRequest Go field names.
type hostHTTPRequest struct {
	HostCallbackID string      `json:"host_callback_id,omitempty"`
	Method         string      `json:"method"`
	URL            string      `json:"url"`
	Headers        http.Header `json:"headers,omitempty"`
	Body           []byte      `json:"body,omitempty"`
}

const (
	// Private request metadata, never forwarded as an HTTP header.
	callbackMetadata       = ":fleet-callback-id"
	proxyManagementBaseURL = "http://127.0.0.1:8317"
	proxyAPIKeysURL        = proxyManagementBaseURL + "/v0/management/api-keys"
	proxyServedModelsURL   = proxyManagementBaseURL + "/v0/management/served-models"
)

var hostHTTP = func(req pluginapi.HTTPRequest) (*pluginapi.HTTPResponse, error) {
	var callbackID string
	method := pluginabi.MethodHostHTTPDo
	switch req.URL {
	case proxyAPIKeysURL, proxyServedModelsURL:
		// The host constructs the listener URL and uses its dedicated loopback transport.
		method = "host.http.do_fleet_management"
		if req.Method == http.MethodGet {
			callbackID = req.Headers.Get(callbackMetadata)
		}
		req.URL = strings.TrimPrefix(req.URL, proxyManagementBaseURL)
		req.Headers = http.Header{
			"Authorization":    req.Headers.Values("Authorization"),
			"X-Management-Key": req.Headers.Values("X-Management-Key"),
		}
	default:
		for name := range req.Headers {
			if strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "X-Management-Key") {
				return nil, fmt.Errorf("credentials require the Fleet management callback")
			}
		}
	}
	raw, err := json.Marshal(hostHTTPRequest{
		HostCallbackID: callbackID,
		Method:         req.Method, URL: req.URL, Headers: req.Headers, Body: req.Body,
	})
	if err != nil {
		return nil, err
	}
	out, err := callHost(method, raw)
	if err != nil {
		return nil, err
	}
	var env envelope
	if len(out) == 0 || json.Unmarshal(out, &env) != nil {
		return nil, fmt.Errorf("host http.do returned undecodable response")
	}
	if !env.OK {
		if env.Error != nil {
			return nil, fmt.Errorf("host http.do: %s", env.Error.Message)
		}
		return nil, fmt.Errorf("host http.do failed")
	}
	var resp pluginapi.HTTPResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		return nil, fmt.Errorf("host http.do result decode: %w", err)
	}
	return &resp, nil
}

func hostHTTPTimeout(req pluginapi.HTTPRequest, d time.Duration) (*pluginapi.HTTPResponse, error) {
	type result struct {
		resp *pluginapi.HTTPResponse
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		r, e := hostHTTP(req)
		ch <- result{r, e}
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case got := <-ch:
		return got.resp, got.err
	case <-t.C:
		return nil, fmt.Errorf("host http timeout")
	}
}
