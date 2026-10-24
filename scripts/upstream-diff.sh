#!/usr/bin/env bash
# Drift check: compare our tool registry + wire protocol against an upstream
# matlab-mcp-server checkout. Run after bumping the vendored tag in NOTICE.md.
#   UPSTREAM=~/matlab-mcp-server ./scripts/upstream-diff.sh
set -euo pipefail
UPSTREAM=${UPSTREAM:?set UPSTREAM to a matlab-mcp-server checkout}
HERE=$(cd "$(dirname "$0")/.." && pwd)

echo "== tool names =="
grep -rhoE '"(evaluate_matlab_code|check_matlab_code|run_matlab_file|run_matlab_test_file|detect_matlab_toolboxes|list_available_matlabs|start_matlab_session|stop_matlab_session|eval_in_matlab_session|[a-z][a-z0-9_]{4,})"' \
  "$UPSTREAM/internal/adaptors/mcp/tools" --include=definition.go --include=tool.go 2>/dev/null \
  | tr -d '"' | grep -E '^[a-z][a-z0-9_]{4,}$' | sort -u > /tmp/upstream.tools
grep -rhoE 'Name:\s*"[a-z0-9_]+"' "$HERE/internal/tools" | grep -oE '"[a-z0-9_]+"' | tr -d '"' | sort -u > /tmp/local.tools
echo "-- in upstream, missing locally (add a tools/*.go + Table() row):"
comm -23 /tmp/upstream.tools /tmp/local.tools | grep -vE '_(tool|test)$|^test' || true
echo "-- local only (renamed/removed upstream?):"
comm -13 /tmp/upstream.tools /tmp/local.tools || true

echo "== wire payload fields =="
for f in mcode isError responseStr promptType messageFaults nargout mimetype; do
  if ! grep -rq "\"$f\"" "$UPSTREAM/internal/adaptors/matlabmanager/matlabsessionclient/embeddedconnector/" 2>/dev/null; then
    echo "  field '$f' no longer present upstream — re-diff internal/connector/protocol.go"
  fi
done

echo "== endpoint shape =="
grep -h 'messageservice' "$UPSTREAM/internal/adaptors/matlabmanager/matlabsessionclient/embeddedconnector/client.go" || true
grep -h 'messageservice' "$HERE/internal/connector/client.go"

echo "done — manual review of diffs above"
