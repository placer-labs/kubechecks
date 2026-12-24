#!/usr/bin/env bash
# Brings up everything the e2e suite runs against, on a kind cluster:
#   - the fake GitHub (e2e/fakegh), also the git remote Argo CD syncs from;
#   - Argo CD, with a kubechecks API account;
#   - the Applications in e2e/manifests/applications.yaml, synced;
#   - kubechecks, from charts/kubechecks with an image built from this repo.
# Safe to re-run against an existing cluster: images are rebuilt and the
# releases upgraded. Writes the values the tests need to e2e/.state/env.
#
# Environment:
#   E2E_CLUSTER       kind cluster name (default kubechecks-e2e)
#   E2E_SKIP_BUILD    set to 1 to reuse the images already loaded
#   ARGOCD_VERSION    Argo CD release to install (default: the
#                     github.com/argoproj/argo-cd/v3 version in go.mod)
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
E2E=$ROOT/e2e
STATE=$E2E/.state
CLUSTER=${E2E_CLUSTER:-kubechecks-e2e}
CTX=kind-$CLUSTER
ARGOCD_VERSION=${ARGOCD_VERSION:-$(cd "$ROOT" && go list -m -f '{{.Version}}' github.com/argoproj/argo-cd/v3)}
FAKEGH_IMAGE=kubechecks-e2e/fakegh:dev
KUBECHECKS_IMAGE=kubechecks-e2e/kubechecks:dev

k() { kubectl --context "$CTX" "$@"; }
log() { printf '==> %s\n' "$*"; }
b64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }

mkdir -p "$STATE" "$E2E/.build"

if ! kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
	log "creating kind cluster $CLUSTER"
	kind create cluster --name "$CLUSTER" --config "$E2E/kind.yaml" --wait 120s
fi

if [[ "${E2E_SKIP_BUILD:-}" != 1 ]]; then
	case "$(docker info --format '{{.Architecture}}')" in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) echo "unsupported docker architecture" >&2; exit 1 ;;
	esac

	# Build with the Go in .tool-versions, as the Makefile does, and give the fake
	# GitHub image the Alpine release kubechecks' Dockerfile uses.
	go_version=$(awk '$1 == "golang" { print $2 }' "$ROOT/.tool-versions")
	alpine_version=$(sed -n 's/^ARG ALPINE_VERSION=//p' "$ROOT/Dockerfile")

	log "building fakegh ($arch)"
	(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -o "$E2E/.build/fakegh" ./e2e/fakegh)
	docker build --quiet -t "$FAKEGH_IMAGE" --build-arg ALPINE_VERSION="$alpine_version" -f "$E2E/fakegh/Dockerfile" "$E2E" >/dev/null

	log "building kubechecks image"
	docker build --quiet --target production -t "$KUBECHECKS_IMAGE" \
		--build-arg GOLANG_VERSION="$go_version" \
		--build-arg GIT_COMMIT="$(git -C "$ROOT" rev-parse --short HEAD)" --build-arg GIT_TAG=e2e \
		"$ROOT" >/dev/null

	log "loading images into kind"
	kind load docker-image --name "$CLUSTER" "$FAKEGH_IMAGE" "$KUBECHECKS_IMAGE"
fi

log "installing the fake GitHub"
k apply -f "$E2E/manifests/fakegh.yaml" >/dev/null
k -n e2e set env deployment/fakegh E2E_IMAGE_ID="$(docker image inspect -f '{{.Id}}' "$FAKEGH_IMAGE")" >/dev/null
k -n e2e rollout status deployment/fakegh --timeout=120s

log "installing Argo CD $ARGOCD_VERSION"
k create namespace argocd --dry-run=client -o yaml | k apply -f - >/dev/null
k -n argocd apply --server-side --force-conflicts \
	-f "https://raw.githubusercontent.com/argoproj/argo-cd/${ARGOCD_VERSION}/manifests/install.yaml" >/dev/null

# A kubechecks API account. The token is minted here, signed with a fresh
# server key, rather than kept in the repository.
secretkey=$(openssl rand -hex 32)
now=$(date +%s)
header=$(printf '{"alg":"HS256","typ":"JWT"}' | b64url)
payload=$(printf '{"iss":"argocd","sub":"kubechecks:apiKey","nbf":%d,"iat":%d,"jti":"e2e"}' "$now" "$now" | b64url)
signature=$(printf '%s.%s' "$header" "$payload" | openssl dgst -sha256 -hmac "$secretkey" -binary | b64url)
argocd_token="$header.$payload.$signature"

tokens="[{\\\"id\\\":\\\"e2e\\\",\\\"iat\\\":$now}]"
secret_patch="{\"stringData\":{\"server.secretkey\":\"$secretkey\",\"accounts.kubechecks.tokens\":\"$tokens\"}}"
k -n argocd patch secret argocd-secret --type merge -p "$secret_patch" >/dev/null
# kustomize.path.v5-e2e registers the image's own kustomize under a name, so
# e2e-kustomize can pin it: kubechecks must pass Argo CD's Kustomize versions
# to the repo-server or that app fails to render.
k -n argocd patch configmap argocd-cm --type merge -p '{"data":{"accounts.kubechecks":"apiKey","timeout.reconciliation":"30s","kustomize.path.v5-e2e":"/usr/local/bin/kustomize"}}' >/dev/null
k -n argocd patch configmap argocd-rbac-cm --type merge -p '{"data":{"policy.csv":"g, kubechecks, role:readonly\n"}}' >/dev/null
k -n argocd rollout restart deployment/argocd-server >/dev/null
for d in deployment/argocd-server deployment/argocd-repo-server deployment/argocd-redis statefulset/argocd-application-controller; do
	k -n argocd rollout status "$d" --timeout=300s
done

log "creating the Applications"
k apply -f "$E2E/manifests/applications.yaml" >/dev/null
for app in e2e-plain e2e-helm-multi e2e-kustomize; do
	k -n argocd wait "application/$app" --for=jsonpath='{.status.sync.status}'=Synced --timeout=300s
	k -n argocd wait "application/$app" --for=jsonpath='{.status.health.status}'=Healthy --timeout=120s
done

log "installing kubechecks"
vcs_token=$(openssl rand -hex 20)
webhook_secret=$(openssl rand -hex 20)
k create namespace kubechecks --dry-run=client -o yaml | k apply -f - >/dev/null
k -n kubechecks create configmap kubechecks-e2e-policies --from-file="$E2E/manifests/policies" --dry-run=client -o yaml | k apply -f - >/dev/null
helm upgrade --install kubechecks "$ROOT/charts/kubechecks" \
	--kube-context "$CTX" --namespace kubechecks \
	--values "$E2E/manifests/kubechecks-values.yaml" \
	--set-string "deployment.podAnnotations.e2e/image-id=$(docker image inspect -f '{{.Id}}' "$KUBECHECKS_IMAGE" | tr ':' '-')" \
	--set-string "secrets.env.KUBECHECKS_VCS_TOKEN=$vcs_token" \
	--set-string "secrets.env.KUBECHECKS_WEBHOOK_SECRET=$webhook_secret" \
	--set-string "secrets.env.KUBECHECKS_ARGOCD_API_TOKEN=$argocd_token" \
	--wait --timeout 5m >/dev/null
k apply -f "$E2E/manifests/kubechecks-nodeport.yaml" >/dev/null
k -n kubechecks rollout status deployment/kubechecks --timeout=300s

cat >"$STATE/env" <<EOF
E2E_CONTEXT=$CTX
E2E_FAKEGH_URL=http://127.0.0.1:30080
E2E_KUBECHECKS_URL=http://127.0.0.1:30081
E2E_WEBHOOK_SECRET=$webhook_secret
EOF

log "waiting for the NodePorts"
for url in http://127.0.0.1:30080/healthz http://127.0.0.1:30081/ready; do
	for i in $(seq 60); do
		curl -fsS -o /dev/null "$url" && break
		[[ $i == 60 ]] && { echo "$url never answered" >&2; exit 1; }
		sleep 2
	done
done
log "ready"
