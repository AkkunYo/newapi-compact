#!/usr/bin/env bash
set -eu
host_dir="$(cd "${1:?Usage: bash test/host.sh /path/to/new-api-v1.0.0-rc.52}" && pwd)"
plugin_dir="$(cd "$(dirname "$0")/.." && pwd)"
overlay="$(mktemp)"
trap 'rm -f "$overlay"' EXIT
jq -n --arg dest "$host_dir/relay/requestplugin/conversation_compactor_test.go" \
  --arg src "$plugin_dir/test/host_test.go" '{Replace: {($dest): $src}}' > "$overlay"
cd "$host_dir"
COMPACTOR_PLUGIN="$plugin_dir/plugin.js" go test -overlay "$overlay" ./relay/requestplugin -run '^TestCompactor' -count=1 -v
