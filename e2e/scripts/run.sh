#!/usr/bin/env bash
# `make e2e`: set up the kind cluster, run the suite, collect logs if it
# failed, and delete the cluster unless E2E_KEEP_CLUSTER=1.
set -uo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
CLUSTER=${E2E_CLUSTER:-kubechecks-e2e}

teardown() {
	if [[ "${E2E_KEEP_CLUSTER:-}" == 1 ]]; then
		echo "==> keeping kind cluster $CLUSTER (kind delete cluster --name $CLUSTER)"
	else
		kind delete cluster --name "$CLUSTER"
	fi
}
trap teardown EXIT

"$ROOT/e2e/scripts/setup.sh" || { "$ROOT/e2e/scripts/collect.sh"; exit 1; }

# TestManifestsAPIParity dials the Argo CD repo-server in-process, which, as
# for kubechecks in the cluster, needs gRPC's ALPN enforcement off.
cd "$ROOT" && GRPC_ENFORCE_ALPN_ENABLED=false go test -tags e2e -count=1 -timeout 20m -v ${E2E_TEST_FLAGS:-} ./e2e/...
rc=$?
[[ $rc == 0 ]] || "$ROOT/e2e/scripts/collect.sh"
exit $rc
