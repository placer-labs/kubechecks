# Usage

## Installation

`kubechecks` currently only officially supports deployment to a Kubernetes Cluster via Helm.

### Requirements

1. Kubernetes Cluster
2. Github/Gitlab token (for authenticating to the repository)
3. ArgoCD

### Argo CD permissions

`kubechecks` talks to the Argo CD API with the token in `KUBECHECKS_ARGOCD_API_TOKEN`. That token's
account needs read access, including `get` on the applications it checks. Argo CD's built-in
`role:readonly` grants it:

```csv
# argocd-rbac-cm policy.csv
g, kubechecks, role:readonly
```

With `KUBECHECKS_ARGOCD_MANIFESTS_VIA_API` (on by default), single-source applications are rendered
through Argo CD's `ApplicationService.GetManifestsWithFiles`, the API behind
`argocd app manifests --local`. Argo CD checks `applications, get` on each application, builds the
repo-server request itself (cluster version and API resources, Helm repositories and credentials,
Kustomize settings, tracking method) and returns the manifests. If the token is denied, the check
fails with an error that names the missing permission.

Argo CD renders the application as it is stored, so `kubechecks` keeps building the repo-server
request itself (`KUBECHECKS_ARGOCD_REPOSITORY_ENDPOINT`) for multi-source applications, external
Helm charts, applications that are not in Argo CD or whose spec differs from Argo CD's copy (for
example ones generated from a changed ApplicationSet), when Argo CD has an installation id, and when
the output has a Secret, whose data the API masks. The
`kubechecks_get_manifests_path_total{path="api"|"repo_server"}` metric counts renders by path. Set
`KUBECHECKS_ARGOCD_MANIFESTS_VIA_API=false` to always use the repo-server.

### Helm Installation

To get started, add the `kubechecks` repository to Helm:

# Add kubechecks helm chart repo

```console
helm repo add kubechecks https://zapier.github.io/kubechecks/
```

Once installed, simply run:

```console
helm install kubechecks charts/kubechecks -n kubechecks --create-namespace
```

Refer to [configuration](#configuration) for details about the various options available for customising `kubechecks`. You **must** provide the required secrets in some capacity; refer to the chart for more details

## Commit status

Each check sets a commit status on the pull request: pending as soon as the check starts, then
its result. Once the check has posted its report comment, the status links to it.

The status is named `kubechecks`. An instance with `KUBECHECKS_IDENTIFIER` set names it
`kubechecks (<identifier>)` instead, so several instances checking the same repository (one per
cluster, say) each keep their own status rather than overwriting one another's. If branch
protection requires the status, require the name your instance uses: after setting or changing
an identifier, update the required check to match.

## Schema locations

`kubechecks` validates manifests against the schemas published for your Kubernetes version,
plus any locations set in `KUBECHECKS_SCHEMAS_LOCATION`. A custom resource with no schema in
either place is reported as `could not find schema for <kind>`.

`KUBECHECKS_SCHEMAS_LOCATION` is a comma-separated list, searched in the order given. How each
entry is interpreted depends on its form:

|Form|Example|Meaning|
|----|-------|-------|
|Absolute path|`/schemas`|A directory on the host running `kubechecks`|
|Git url|`git@github.com:org/schemas.git`|Cloned at startup and refreshed periodically|
|http(s) url|`https://example.com/schemas`|Fetched per resource|
|**Relative path**|`.github/schemas`|**A directory inside the repository being checked**|

A relative location is resolved against the checkout of the pull request under review, so
schemas committed alongside the manifests that use them are found — and a schema the branch
adds or changes is the one validated against. Kinds with no schema there fall through to the
remaining locations unchanged.

```yaml
env:
  - name: KUBECHECKS_SCHEMAS_LOCATION
    value: ".github/schemas"
```

### Naming

By default a location is a directory, and `kubechecks` looks in it for
`<k8s version>/<kind>-<group>-<version>.json` — all lowercase, where `<group>` is only the
first label of the API group. This is the layout of the published Kubernetes schemas.

Schemas kept in a repository are usually organised differently, so any location may instead
be a full kubeconform path template, used exactly as written.

The [CRDs-catalog](https://github.com/datreeio/CRDs-catalog) layout — one directory per API
group, holding `<kind>_<version>.json` — is what you get from the catalog itself and from
`openapi2jsonschema` run per group. It needs no renaming, just `{{ "{{" }} .Group {{ "}}" }}`:

```yaml
env:
  - name: KUBECHECKS_SCHEMAS_LOCATION
    # .github/schemas/external-secrets.io/externalsecret_v1.json
    value: ".github/schemas/{{ "{{" }} .Group {{ "}}" }}/{{ "{{" }} .ResourceKind {{ "}}" }}_{{ "{{" }} .ResourceAPIVersion {{ "}}" }}.json"
```

Drop the `{{ "{{" }} .Group {{ "}}" }}/` segment if your files are flat in one directory instead.

The variables are:

|Variable|For `external-secrets.io/v1 ExternalSecret`|
|--------|--------------------------------------------|
|`.ResourceKind`|`externalsecret` — always lowercased|
|`.ResourceAPIVersion`|`v1` — the version alone|
|`.Group`|`external-secrets.io` — the full API group|
|`.KindSuffix`|`-external-secrets-v1` — only the group's first label|
|`.NormalizedKubernetesVersion`|`1.30.0`|

Note that a templated location is used verbatim, so it only looks under a Kubernetes version
directory if you ask it to. If a kind is reported as having no schema, the report lists every
location that was searched, which is usually enough to spot a template that does not match how
the files are laid out.

A relative location that is not a directory in the commit being checked is logged and skipped,
rather than silently contributing nothing. These are ordinary JSON Schema files wherever they
come from; only how the location is resolved differs.

## Configuration

`kubechecks` can be configured to meet your specific set up through the use of enviornment variables defined in your provided `values.yaml`.

The full list of supported environment variables is described below:

|Env Var|Description|Default Value|
|-----------|-------------|------|
{{- range .Options }}
|`{{ .Env }}`|{{ .Usage }}|{{ if .Default }}`{{ .Default }}`{{ end }}|
{{- end }}
