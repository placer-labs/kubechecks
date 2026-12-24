#!/usr/bin/env bash
# Runs govulncheck and fails if this code calls a vulnerable function, except
# for the vulnerabilities listed below, which have no fixed version yet.
set -euo pipefail

version=v1.11.0

# Scan the standard library the image ships with (.tool-versions, the
# Dockerfile's GOLANG_VERSION), not the go.mod minimum that GOTOOLCHAIN=auto
# would pick. Fixes in Go patch releases are otherwise reported as open.
GOTOOLCHAIN="go$(awk '$1 == "golang" { print $2 }' "$(dirname "$0")/../.tool-versions")"
export GOTOOLCHAIN

# Both are in k8s.io/kubernetes and have no fixed version. Drop an ID once a
# release fixes it, so the bump is not missed.
allowed=(
  GO-2025-3521
  GO-2025-3547
)

out=$(mktemp)
trap 'rm -f "$out"' EXIT

# In JSON mode govulncheck exits 0 even when it finds something, so the
# findings are checked below.
go run "golang.org/x/vuln/cmd/govulncheck@${version}" -format json ./... > "$out"

# A finding whose trace starts at a function means the code calls it; others
# are only in an imported package or a required module.
called=$(jq -r 'select(.finding.trace[0].function? != null) | .finding.osv' "$out" | sort -u)

failed=0
for id in $called; do
  if printf '%s\n' "${allowed[@]}" | grep -qxF "$id"; then
    echo "allowed (no fix yet): $id"
    continue
  fi
  summary=$(jq -r --arg id "$id" 'select(.osv.id? == $id) | .osv.summary' "$out")
  echo "::error::$id: $summary (https://pkg.go.dev/vuln/$id)"
  failed=1
done

if [ "$failed" = 0 ]; then
  echo "govulncheck: no vulnerabilities called, apart from the allowed ones"
fi
exit "$failed"
