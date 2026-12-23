#!/usr/bin/env bash
# Gathers what is needed to debug a failed e2e run into $1 (default
# e2e/.state/artifacts): kubechecks and Argo CD logs, pod and Application
# state, and every call the fake GitHub recorded.
set -uo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
OUT=${1:-$ROOT/e2e/.state/artifacts}
CTX=kind-${E2E_CLUSTER:-kubechecks-e2e}
k() { kubectl --context "$CTX" "$@"; }

mkdir -p "$OUT"
curl -fsS http://127.0.0.1:30080/_e2e/state >"$OUT/fakegh-state.json" 2>"$OUT/fakegh-state.err" || true
k -n e2e logs deployment/fakegh >"$OUT/fakegh.log" 2>&1
k -n kubechecks logs -l app.kubernetes.io/name=kubechecks --tail=-1 --prefix >"$OUT/kubechecks.log" 2>&1
k -n kubechecks logs -l app.kubernetes.io/name=kubechecks --tail=-1 --prefix --previous >"$OUT/kubechecks-previous.log" 2>&1
for d in argocd-server argocd-repo-server; do
	k -n argocd logs "deployment/$d" --tail=2000 >"$OUT/$d.log" 2>&1
done
k -n argocd logs statefulset/argocd-application-controller --tail=2000 >"$OUT/argocd-application-controller.log" 2>&1
k get pods -A -o wide >"$OUT/pods.txt" 2>&1
k get events -A --sort-by=.lastTimestamp >"$OUT/events.txt" 2>&1
k -n argocd get applications -o yaml >"$OUT/applications.yaml" 2>&1
k -n kubechecks describe pods >"$OUT/kubechecks-pods.txt" 2>&1
echo "artifacts in $OUT"
