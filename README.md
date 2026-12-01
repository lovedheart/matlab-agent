# mat — token-lean MATLAB agent CLI

A drop-in **command-line** alternative to the [MATLAB MCP Core Server](https://github.com/matlab/matlab-mcp-server), mimicking its tool surface 1:1, and fully compatible with the [Simulink Agentic Toolkit](https://github.com/matlab/simulink-agentic-toolkit) (all nine `model_*` tools) when installed. Same mechanism (launch MATLAB → Embedded Connector over self-signed TLS), but **no MCP**: an agent invokes `mat <tool>` as a shell command, so zero tool schemas sit resident in the prompt (≈2–5k tokens saved per session) and each result is a short, truncated line.

```
mat start_matlab_session                     # → s1 pid=12345 port=55001 dir=/home/me/proj
mat evaluate_matlab_code 'disp(sum(1:10))'    # → 55
mat evaluate_matlab_code --session s2 'x'     # target a specific session
mat check_matlab_code ./mymodel_util.m        # line-level issues
mat stop_matlab_session s1
```

## Tool surface (identical names to the MCP tools)

| Command | Upstream MCP tool |
|---|---|
| `mat evaluate_matlab_code [--project_path DIR] [--capture_output] CODE` | `evaluate_matlab_code` |
| `mat eval_in_matlab_session <sN> CODE` | `eval_in_matlab_session` |
| `mat check_matlab_code FILE.m` | `check_matlab_code` |
| `mat run_matlab_file FILE.m` | `run_matlab_file` |
| `mat run_matlab_test_file FILE.m` | `run_matlab_test_file` |
| `mat detect_matlab_toolboxes` | `detect_matlab_toolboxes` |
| `mat list_available_matlabs` | `list_available_matlabs` |
| `mat start_matlab_session [--matlab_root DIR] [--starting_dir DIR] [--show_desktop] [--timeout N]` | `start_matlab_session` |
| `mat stop_matlab_session <sN>` | `stop_matlab_session` |
| extras: `mat list_sessions`, `mat doctor [--prune]`, `mat tools`, `mat simulink_tools` | (CLI-only helpers) |

Every execution command takes `--session sN` (default: the sole running session; ambiguous → error listing choices). Exit codes: `0` ok · `1` MATLAB error (text on stderr) · `2` usage · `3` no/lost session. Global `--json` for machine output; long outputs truncated at 200 lines (`MATLAB_AGENT_MAX_LINES`).

## Simulink `model_*` tools (optional)

If the [Simulink Agentic Toolkit](https://github.com/matlab/simulink-agentic-toolkit) is installed for the MATLAB that `mat` launches, its nine `model_*` tools (`model_overview`, `model_read`, `model_edit`, `model_check`, `model_read_diagnostics`, `model_test`, `model_query_params`, `model_resolve_params`, `model_scan`) are served as `mat model_<tool> --model FILE --scope SCOPE --<param> …` in the same headless registry sessions. Flags are derived at runtime from upstream's `tools.json` extension contract — `mat simulink_tools` lists the available set (empty without the toolbox, where these commands then do not exist). Suggested loop: `model_read` → `model_edit` → `model_check` → `model_test`.

## Multi-session

Each MATLAB is launched **detached** (own session via `setsid`) and survives the CLI process. Registry: `~/.matlab-agent/sessions.json` (+ `sessions/sN/` with cert/logs), guarded by flock; `MATLAB_AGENT_HOME` relocates it. No watchdog process — liveness = PID + connector ping. No `shareMATLABSession()`: `mat` attaches only to MATLABs it launched itself.

## Build

```
make build     # → bin/mat   (Go ≥1.25; deps: pflag, uuid)
```

Pin MATLAB with `MATLAB_ROOT` (or newest under `/usr/local/MATLAB/R20xx`, `/Applications/MATLAB*`; PATH fallback). Sessions are headless (`-nodesktop`) unless `--show_desktop`.

## Architecture (drift-resistant)

```
cmd/mat                thin main
internal/entities      stable interfaces + tool Table()    ← core, never upstream-shaped
internal/connector     the ONLY wire-protocol adapter (protocol.go = upstream diff target)
internal/session       launcher (env/cert/detach/poll) + flock'd registry
internal/tools         one file per tool name (provenance comment → upstream file)
internal/matlab        installation discovery
internal/{output,cli}  truncation/JSON, pflag binding, exit codes
assets/matlabfiles     vendored +matlab_mcp/*.m from upstream (see NOTICE.md)
scripts/upstream-diff.sh   drift check vs an upstream checkout (make diff)
```

When upstream changes: `make diff` lists renamed/removed tools and drifted payload fields → re-vendor `.m` assets (tag pinned in NOTICE.md), adjust `protocol.go` and the affected `tools/*.go` row. Runtime has zero coupling to upstream Go code.

## Compatibility

Wire-compatible with matlab-mcp-server v0.15.0 (commit `d1ae560`); the MATLAB connector service API (`connector.ensureServiceOn`) is stable on R2021a+ (R2023a+ recommended). MATLAB MCP Server Toolbox add-on is **not** required.
