# Fleet Plugin

vraj's Fleet plugin: applies model-policy-controlled caveman + ponytail
instructions to requests, exposes Fleet management data, and issues client API
keys for the models this proxy serves. The compatible React management app is
the Fleet interface.

## Capabilities

- `request_interceptor` — adds caveman/ponytail text to the request's
  system context (OpenAI `messages`, Anthropic `system`, Responses
  `instructions` shapes all handled). Terminates completions whose model
  is outside the calling key's grant, and 404s unusable ocg muse-spark ids.
- `response_interceptor` — filters `/v1/models` to the calling key's grant
  and drops unusable compatibility ids.
- `management_api` — exposes key-gated Fleet state, savings, and key routes
  under `/v0/management/fleet`. Legacy resource URLs redirect to native Fleet
  views in `/management.html`. The management asset is served unchanged.
  Grants live in
  `~/.cli-proxy-api/fleet-keys.json` (mode 0600). The secret is returned
  only on create.

The plugin does not register a synthetic model, executor, or auth provider.
Provider model selection remains in the proxy's normal routing path.

A client whose own system prompt already carries the caveman/ponytail style
directive can embed the `fleet-style-owner` marker in the request's
system or developer instructions. The proxy then skips injecting its copy.
Pi's SYSTEM.md uses this marker.

Fleet feature policies let an exact model or the wildcard inherit or override
pxpipe, caveman, and ponytail. Headroom and RTK use global defaults. Headroom
is a client proxy, and RTK filters agent shell output.

The savings endpoint reports successful pxpipe conversions and the recorded text
size in UTF-16 code units. `measured` counts conversions with a recorded size.
Compatibility fields such as `saved_pct` carry zero when `savings_measured` is false.

## Config

Paths beginning with `~/` resolve to the proxy process user's home directory.

```yaml
plugins:
  enabled: true
  dir: "~/.cli-proxy-api/plugins"
  configs:
    fleet:
      enabled: true
      caveman: true     # terse-output instruction
      ponytail: true    # lazy-solution instruction
      client_tools:     # optional client layers; both default false
        headroom: false
        rtk: false
      # model_policies_path: ~/.cli-proxy-api/fleet-policies.json
      # models: ["or/", "ocg/"]  # optional prefix filter; empty = all
      # pxpipe_events: ~/.pxpipe/events.jsonl      # defaults shown
      # usage_gain: ~/.pi/agent/usage-gain.jsonl
```

On upgrade, check the host's working directory for a literal `~/` directory
if you configured `model_policies_path` with a leading tilde. Review the old
file and move it to the corresponding home path before upgrading. An existing
home file takes precedence. If only the literal file exists, Fleet
reads it but returns HTTP 409 for edits until you move it and reload configuration. Unreadable or malformed policy files
keep grant interception registered and block model execution with HTTP 503
until you repair the policy and reload configuration.

## Build (macOS)

Build the CLIProxyAPI host and Fleet plugin from the same Fleet fork checkout.
The plugin requires the authenticated principal field supplied by its matching
host. With an older host, Fleet returns HTTP 503 for intercepted model requests
and hides models from the catalog.

Run these commands from the CLIProxyAPI checkout root to prepare both files.

```bash
build_dir="$(mktemp -d "${TMPDIR:-/tmp}/fleet-proxy.XXXXXXXX")"
go build -o "$build_dir/cli-proxy-api" ./cmd/server
go -C examples/plugin/fleet/go build -buildmode=c-shared \
  -o "$build_dir/fleet.dylib" .
```

During an approved maintenance window, stop the proxy and install both files
before starting it again.

```bash
proxy_dir="$HOME/.cli-proxy-api"
plugin_dir="$proxy_dir/plugins/darwin/$(go env GOARCH)"
mkdir -p "$proxy_dir/bin" "$plugin_dir"
install -m 0755 "$build_dir/cli-proxy-api" "$proxy_dir/bin/cli-proxy-api"
install -m 0755 "$build_dir/fleet.dylib" "$plugin_dir/fleet.dylib"
```
