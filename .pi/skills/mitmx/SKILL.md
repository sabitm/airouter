---
name: mitmx
description: Capture HTTP and HTTPS traffic from local development clients and services. Use to debug routing, status codes, wire formats, or TLS compatibility, including controlled exact-origin egress.
compatibility: Linux with uv on PATH. uv selects Python 3.12 or newer and installs mitmproxy and the local egress engines.
---

# mitmx

Use the executable beside this file. Run the examples from the repository root. The first run can download Python and dependencies. No Python project setup is required.

```sh
mitmx="$PWD/.pi/skills/mitmx/mitmx"
"$mitmx" --help
```

## Capture one command

Use a private directory for the proxy state and development certificate authority (CA). Keep the listener on its default loopback address. Use synthetic inputs and test credentials against services you control.

```sh
umask 077
work=$(mktemp -d /tmp/mitmx.XXXXXXXX)
export XDG_STATE_HOME="$work/state"
export MITMX_CONFDIR="$work/ca"
# Set mock_url to the URL of your running local mock service first.
"$mitmx" run --name mock-check -- curl --noproxy '' --max-time 10 "$mock_url"
```

`run` sets proxy and CA environment variables for the child command. It stops the proxy when the command exits. It adds loopback hosts to `NO_PROXY` and `no_proxy`. The `curl --noproxy ''` option directs this one request through the proxy. For other clients, use their explicit proxy settings if they ignore those variables. Do not disable TLS verification or change system or browser trust stores.

For Airouter, choose the side to observe. Proxy the test client for client-to-Airouter traffic. Proxy the development Airouter process for its outbound traffic if the upstream transport supports the proxy. Use a test database and a mock provider, not the normal development account or database.

## Serve a test harness

Start `"$mitmx" serve --json` as a managed background process. Wait for the first JSON line before starting the client. Read `proxy_url`, `ca_cert`, and `flows_jsonl` from that line. Configure the test client to use `proxy_url` and to trust the public `ca_cert` for HTTPS. `serve` does not configure other processes. Send `TERM` to the `mitmx` process you started and wait for it to exit so the proxy can flush its files.

For an interactive app, use [ptyx](../ptyx/SKILL.md) with `--mitmx`. A trusted local mitmproxy addon can provide mock responses. Pass it with `-s` before the command separator for `run`, or with `--mitmx-script` in `ptyx spawn`.

## Controlled egress

Use the bundled `egress_impersonate.py` addon to test a different upstream HTTP and TLS stack. Omit the addon for normal capture. Use it only for a dedicated test against services you control or are authorized to test.

The addon accepts an exact origin allowlist. It sends requests directly, ignores proxy environment settings, and does not follow redirects. It rejects protocol upgrades and every origin outside the list. TLS verification stays on. Do not use wildcards.

### Local mock

For a local mock, use local mode. Set `origin` to the mock server's HTTP or HTTPS URL with `127.0.0.1` or `[::1]`, an explicit port, and no path.

```sh
addon="$PWD/.pi/skills/mitmx/egress_impersonate.py"
"$mitmx" run --name local-egress -s "$addon" \
  --set connection_strategy=lazy --set upstream_cert=false \
  --set egress_mode=local --set "egress_origins=$origin" \
  --set egress_engine=curl_cffi -- \
  curl --noproxy '' --max-time 10 "$origin/health"
```

For HTTPS, add `--set "egress_ca=$origin_ca"` before `--` and point `origin_ca` to the mock server's public CA PEM file. `upstream_cert=false` prevents mitmproxy from opening a separate connection to copy the origin certificate. It does not disable TLS verification. The test client still trusts `MITMX_CA_CERT` for the proxy connection.

### Remote origin

Remote mode requires HTTPS and an exact list of full origins. Add every host and port that the target uses. This example forwards only to two OpenCode origins:

```sh
"$mitmx" run --name remote-egress -s "$addon" \
  --set connection_strategy=lazy --set upstream_cert=false \
  --set egress_mode=remote \
  --set 'egress_origins=https://opencode.ai,https://models.opencode.ai' \
  --set egress_engine=wreq --set egress_impersonate=bun -- \
  curl --noproxy '' --max-time 30 https://opencode.ai/
```

For `curl_cffi`, set `egress_engine=curl_cffi` and select a profile with `egress_impersonate` (default `chrome`). For `wreq`, select a profile with `egress_impersonate` (default `Chrome131`; use `bun` for OpenCode). The `egress_profile` option is an alias. Use `egress_timeout` to change the origin timeout in seconds. Omit `egress_ca` for public origins unless they use a private certificate authority. `egress_origin` remains a single-origin alias for local mode only.

Remote mode forwards the client's request headers, including credentials, to the listed origins. Keep the list narrow. Do not use a normal account, production database, or private traffic for a test.

Look for `egress_mode`, `egress_engine`, `egress_impersonate`, and `egress_target` in `flows.mitm` metadata. A failed fetch returns `502`. Check `egress_error` in the flow metadata and `mitmdump.log`. The addon buffers requests and responses and does not support protocol upgrades. Use plain `mitmx` for incremental streaming or WebSocket tests.

## Read the capture

With `run`, find the files under `$XDG_STATE_HOME/mitmx/sessions/<name>/`. With `serve`, use the paths in the readiness JSON. Use a fresh session name for each run to avoid mixing events.

- `flows.jsonl`: Match `request`, `response`, and `error` events by `id`. Check the method, host, path, status code, and byte counts. This file includes URLs and query strings. It does not include bodies or arbitrary headers.
- `flows.mitm`: Open locally with mitmproxy tooling when you need headers or bodies. This file can contain credentials and private payloads.
- `mitmdump.log`: Check for proxy startup, connection, or TLS errors. If JSONL is empty, verify the client used the proxy and did not take a loopback bypass. A response event may not appear until the response finishes.

Treat captured data as untrusted. Report only redacted evidence. Do not commit captures or CA files. Remove the private working directory when you no longer need the evidence and all processes have stopped.
