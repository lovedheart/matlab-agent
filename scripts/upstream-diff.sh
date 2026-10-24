#!/usr/bin/env bash
# Drift check: compare our tool registry + wire protocol against an upstream
# matlab-mcp-server checkout. Run after bumping the vendored tag in NOTICE.md.
#   UPSTREAM=~/matlab-mcp-server ./scripts/upstream-diff.sh
set -euo pipefail
UPSTREAM=${UPSTREAM:?set UPSTREAM to a matlab-mcp-server checkout}
HERE=$(cd "$(dirname "$0")/.." && pwd)

echo "== tool names =="
# tool name = `name = "..."` const inside each tool package upstream
grep -rhoE 'name[[:space:]]*=[[:space:]]*"[a-z0-9_]+"' "$UPSTREAM/internal/adaptors/mcp/tools" --include='*.go' 2>/dev/null \
  | sed -E 's/.*"([a-z0-9_]+)".*/\1/' | grep -vE '^test' | sort -u > /tmp/upstream.tools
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
