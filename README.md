# inventory-agent

A small, read-only Kubernetes collector for GlueOps captains. Each run (a
CronJob every 15 minutes, rendered by the `glueops-platform` chart) collects
four datasets and POSTs them as one gzipped JSON snapshot to an ingest
endpoint, logs one structured summary line, and exits 0 no matter what.

| Dataset         | Source                                                        | Contents                                                                 |
|-----------------|---------------------------------------------------------------|--------------------------------------------------------------------------|
| `cluster`       | `GET /version`, `list nodes`, `get` ConfigMap `default/gluekube-versions` | Kubernetes version/platform; per node `status.nodeInfo` version fields; optional `gluekube` object |
| `helm_releases` | Helm release Secrets in `HELM_NAMESPACE` (label `owner=helm`) | Nine metadata fields per release, latest revision only                   |
| `pod_images`    | `list namespaces`, then `list pods` in each one matching `NAMESPACE_PATTERN` | One row per init/app container: owner, derived workload, image, digest   |
| `argocd`        | `get` the root Application (`ARGOCD_ROOT_APPLICATION`), `list` ApplicationSets and Applications in `ARGOCD_NAMESPACE` | The ApplicationSets and Applications the root deploys: sources (repo, chart/path, `targetRevision`), sync/health status, synced revisions |

`image_digest` is the registry manifest digest taken from the `@sha256:...`
suffix of the runtime's `imageID`. A bare `sha256:...` `imageID` (containerd
with no repo digest) is the image config digest, so `image_digest` is `null`
while `image_id` keeps the raw value. Pending pods without statuses have both
`null`.

Pod namespaces are discovered, not configured: each run lists the cluster's
Namespaces (one cluster-scoped `list`), keeps the names matching
`NAMESPACE_PATTERN`, and lists pods only there. Nothing maintains a namespace
list, a namespace that does not exist yet (or any more) is simply absent from
`namespaces_requested`, and the pattern is an anchored allowlist, so tenant
namespaces can never be swept in by accident.

The `argocd` section follows what the root Application (`captain-manifests`)
manages, from its `status.resources`: every ApplicationSet it deploys, every
Application those sets generated (by controller `ownerReference`), and any
Application it deploys directly. Platform Applications deployed by the
`glueops-platform` chart are not reported. Each source is reduced to
`repo_url` (with any userinfo stripped), `chart`, `path`, `target_revision`
and `ref`; a set reports its generator kinds and its template's sources,
which may still hold template expressions. Helm `values`, `valuesObject`,
`parameters`, `valueFiles`, plugin env, generator contents and condition
messages are never decoded. A missing root Application (or no Argo CD at
all) is `ok` with `root_found: false` and empty lists.

The optional `cluster.gluekube` object carries `gluekube_version` (a string) and
`control_plane_node_versions` / `worker_node_versions` (arrays of strings),
copied from the ConfigMap GlueKube maintains in `default`, where the two lists
are stored as JSON arrays (`'["v1.34.12","v1.35.9"]'`). It is best effort: when the
ConfigMap is absent, empty, or cannot be read (403, 5xx), the object is
omitted and the `cluster` section stays `ok`; keys that are missing, blank,
malformed (not a JSON array of strings) or empty are omitted individually. An entry or `gluekube_version` longer than 128 characters is dropped, and each list keeps at most 32 entries; a dropped or cut value is logged by key name and reason (`invalid_value`, `truncated`) only. Other keys in the ConfigMap are never read.

It never collects values, manifests, hooks, descriptions, env vars, args,
volumes or any other pod spec field. The payload types are closed Go structs
(`internal/schema`) mirrored by [`schema/payload.schema.json`](schema/payload.schema.json)
with `additionalProperties: false` at every level; tests keep both in sync.

## Configuration

All configuration is via environment variables.

| Variable                         | Default                    | Description                                                                                   |
|----------------------------------|----------------------------|-----------------------------------------------------------------------------------------------|
| `CAPTAIN_DOMAIN`                 | (required)                 | Cluster identity and join key. Rejected if it contains `placeholder`.                        |
| `INGEST_URL`                     | `https://inventory-agent.observability.glueopshosted.com/` | Receiver URL. Must be `https://`. Unset: the default (one receiver for every environment). Set: override, e.g. for local testing. Set but empty: log `no_endpoint_configured`, exit 0. |
| `NAMESPACE_PATTERN`              | `kube-system\|glueops-core(-.*)?` | Go regexp selecting the namespaces whose pods are listed. The agent anchors it (`^(?:`...`)$`), so it must match the whole name: `glueops-core` matches `glueops-core` only, never `aglueops-corez` or `glueops-core-x`. Invalid regexp or set-but-empty is `invalid_config`. |
| `HELM_NAMESPACE`                 | `glueops-core`             | Namespace whose Helm release Secrets are read. Set-but-empty is `invalid_config`.            |
| `ARGOCD_NAMESPACE`               | `glueops-core`             | Namespace of Argo CD's Applications and ApplicationSets. Set-but-empty is `invalid_config`.   |
| `ARGOCD_ROOT_APPLICATION`        | `captain-manifests`        | Application whose managed ApplicationSets and Applications are reported. Set-but-empty is `invalid_config`. |
| `DEV_MODE`                       | `false`                    | Allows `http://` for `INGEST_URL` (local/k3d only).                                          |
| `LOG_LEVEL`                      | `info`                     | `debug`, `info`, `warn` or `error`.                                                          |
| `MAX_POD_ROWS`                   | `5000`                     | Row cap for `pod_images`; beyond it the section is cut and `truncated: true`.                |
| `SEND_GZIP`                      | `true`                     | `false` sends plain JSON with no `Content-Encoding` (for a trial receiver that cannot gunzip). |
| `MAX_GZIP_BYTES`                 | `2097152`                  | Size cap for the body as sent (gzipped, or plain JSON when `SEND_GZIP=false`); `pod_images` rows are dropped until it fits. |
| `HTTP_TIMEOUT`                   | `10s`                      | Per-attempt timeout for the POST.                                                            |
| `RETRIES`                        | `2`                        | Extra attempts after the first POST (network errors, 429 and 5xx only).                      |
| `START_JITTER`                   | `0s`                       | Upper bound of a random delay (`0s` to `14m`) taken before collecting, so captains on the same schedule do not all POST at once. Taken before the 4-minute run timeout starts, so the CronJob's `activeDeadlineSeconds` must cover `START_JITTER` + 4m. Skipped when there is no endpoint. |
| `KUBECONFIG`                     | `~/.kube/config`           | Used only when not running in-cluster.                                                       |

The ServiceAccount needs `list` on Namespaces (cluster-scoped), `get`/`list`
on Pods in every namespace the pattern can match, `get`/`list` on Secrets in
`HELM_NAMESPACE`, `get`/`list` on Nodes, `get` on the ConfigMap `gluekube-versions` in `default` (optional), and `get`/`list` on
`applications` and `applicationsets` (`argoproj.io`) in `ARGOCD_NAMESPACE`.

There is no authentication in v1. `send.Options.BearerToken` is the reserved
slot for a later token; nothing sets it today and a test asserts no
`Authorization` header is sent.

## Payload

One envelope per run. Run-level fields (`captain_domain`, `cluster_uid`,
`run_id`, `collected_at`, `collector_version`) sit at the top; each dataset
under `datasets` carries its own `schema_version`, `status` (`ok`|`error`),
optional `error` code (`rbac_denied`, `api_unavailable`, `decode_failed`,
`internal_error`) and `data`, which is `null` on error and `[]` when there is
simply nothing there. One dataset failing never drops the others. All
timestamps are RFC 3339 UTC with millisecond precision
(`2026-10-01T05:00:00.123Z`).

In `pod_images`, `namespaces_requested` is the sorted list of namespaces that
existed and matched `NAMESPACE_PATTERN` at collection time, and
`namespaces_denied` the subset whose pods the agent was refused (403). A
partial refusal keeps the section `ok`; being refused everywhere, or failing
to list namespaces at all, makes it `error`.

The full schema is [`schema/payload.schema.json`](schema/payload.schema.json).
A sample envelope lives in `internal/schema/schema_test.go` (`SampleEnvelope`).

Headers sent: `Content-Type: application/json`, `Content-Encoding: gzip`
(omitted when `SEND_GZIP=false`), `User-Agent: inventory-agent/<version>`.

## Logging

JSON lines on stdout. Failures carry a fixed `reason` code
(`send_failed`, `no_endpoint_configured`, `invalid_ingest_url`,
`invalid_config`, `payload_truncated`, `cluster_uid_unavailable`,
`kube_client_unavailable`, `internal_error`, plus the section codes above).
Every run ends with exactly one `run summary` line carrying `run_id`,
`status`, `bytes_sent`, `http_status`, `attempts` and the per-section status.

## Running locally

Against the current kubeconfig context, with a throwaway local receiver:

```sh
# terminal 1: a receiver that just prints what it gets
python3 -c 'import http.server,gzip,sys
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body=self.rfile.read(int(self.headers["Content-Length"]))
        print(gzip.decompress(body).decode()); self.send_response(200); self.end_headers()
http.server.HTTPServer(("127.0.0.1",8080),H).serve_forever()'

# terminal 2
export CAPTAIN_DOMAIN=nonprod.local.onglueops.com
export INGEST_URL=http://127.0.0.1:8080/ingest
export DEV_MODE=true
# optional: NAMESPACE_PATTERN='kube-system|glueops-core(-.*)?' is the default
go run .
```

The run exits 0 even without a cluster or receiver; check the summary line.

## Building

```sh
go build -trimpath -ldflags="-s -w -X main.version=v0.1.0" -o inventory-agent .
docker build --build-arg VERSION=v0.1.0 -t inventory-agent:dev .
```

Tests need no cluster (they use the client-go fake clientset):

```sh
gofmt -l . && go vet ./... && go test ./...
```

Releases are cut by release-please; a `v*` tag publishes the image to GHCR.
