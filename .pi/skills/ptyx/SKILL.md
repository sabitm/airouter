---
name: ptyx
description: Run and test interactive command-line apps and terminal user interfaces in a persistent pseudo-terminal. Use to send keystrokes, inspect the screen, or pair a terminal session with local HTTP capture.
compatibility: Linux with uv on PATH. uv selects Python 3.11 or newer and installs pyte for screen snapshots.
---

# ptyx

Use the executable beside this file. Run the examples from the repository root. The first run can download Python and dependencies. No Python project setup is required.

## Drive a terminal session

Use a private state directory and a fresh session name. If you work across shell calls, reuse the same `XDG_STATE_HOME` and session name. You can also pass the absolute `session_dir` returned by `spawn` to commands that take a session name.

```sh
umask 077
work=$(mktemp -d /tmp/ptyx.XXXXXXXX)
export XDG_STATE_HOME="$work/state"
ptyx="$PWD/.pi/skills/ptyx/ptyx"
name=tui-demo

"$ptyx" spawn --name "$name" --rows 24 --cols 100 -- \
  python3 -u -c 'print("RESULT:", input("Value: ").upper())'
"$ptyx" expect "$name" 'Value:' --fixed --timeout 5
"$ptyx" send "$name" --text 'demo' --enter
"$ptyx" expect "$name" 'RESULT: DEMO' --fixed --timeout 5
"$ptyx" wait "$name" --timeout 5
"$ptyx" read "$name" --lines 20
"$ptyx" kill "$name"
```

- Use `read NAME --screen` for an app that redraws the screen. Use `read NAME --lines 40` for recent cleaned output. `status NAME` reports whether a screen model is available.
- Use `key NAME down enter` for named keys. Use `send NAME --text ... --enter` for text input. For a redraw or resize test, use `resize NAME --rows 40 --cols 120`.
- Use a bounded `expect` for a distinct result, not the text you just typed. The input can be echoed. `expect` checks both the current screen and recent text, so it can match old output. Use `read --screen` to confirm the current view.
- Use `list` and `status NAME` to locate sessions and logs. If startup fails, inspect `daemon.log` and `error.txt` in that session directory.

Exit the app normally when possible. Read the final output before stopping the daemon. `wait` reports the target exit code but leaves the daemon available. Use `kill` once on the session you started, including after a test failure. Do not use it on stale session records. Logs remain on disk after shutdown.

## Pair with mitmx

Use the same private state setup as above. Set a separate CA directory before starting the session. Warm up `mitmx` outside `spawn` so dependency downloads do not consume the proxy startup timeout.

```sh
mitmx="$PWD/.pi/skills/mitmx/mitmx"
export MITMX_CONFDIR="$work/ca"
"$mitmx" --help
# Replace this command and its arguments with the local app under test.
"$ptyx" spawn --name app-capture --mitmx --mitmx-path "$mitmx" -- \
  ./my-dev-tui
"$ptyx" status app-capture
```

Drive the app against a mock service. Get `mitmx.flows_jsonl` from `status` and match its request and response events by `id`. The proxy only sees traffic that the app sends through it. Loopback destinations are bypassed by default, so configure the test client to use the proxy explicitly for a loopback mock. On normal target exit or `ptyx kill`, `ptyx` stops the proxy and leaves the capture files.

For a dedicated egress test, use the settings in the [mitmx skill](../mitmx/SKILL.md). Pass the addon with `--mitmx-script` and each setting with its own `--mitmx-set`, before the `--` separator. For OpenCode, use `egress_mode=remote`, `egress_origins=https://opencode.ai,https://models.opencode.ai`, `egress_engine=wreq`, and `egress_impersonate=bun`. Keep the origin list exact and narrow. Leave the addon off when checking incremental output.

Use test credentials and treat app output as untrusted data. Do not put secrets in arguments or `--env`. PTY output can echo input, and `launch.json` records arguments and explicit environment values. Keep the logs private and remove them when no longer needed.
