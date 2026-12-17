# nats-kv-two-servers (Go)

One HTTP component that reads and writes a JetStream KV bucket on **two
different NATS servers**. It imports `wasmcloud:nats/kv` twice, under the
component-model `(implements ..)` labels `east` and `west`. The host group
configures the same `wasmcloud-nats` plugin two ways, one binding per label,
each with its own server, credential and grant. The same bucket name
(`demo-kv`) therefore reaches a different server depending on the label, and
the component's code contains neither address.

```
                            ┌─────────────── wasmCloud host ───────────────┐
  curl kv.localhost         │  component                wasmcloud-nats     │
  ───────▶ Traefik ────────▶│                           plugin             │
                            │  import east: nats/kv ──▶ binding "east" ────┼──▶ nats-east  (bucket demo-kv)
                            │  import west: nats/kv ──▶ binding "west" ────┼──▶ nats-west  (bucket demo-kv)
                            │                           servers + token    │
                            │                           per binding        │
                            └──────────────────────────────────────────────┘
```

The example is tested on a kind cluster with wasmCloud **v2.14.0**. That run
covered every endpoint, both servers checked with the `nats` CLI from outside
the component, a server outage, and a workload that tries to repoint a
binding.

## What it demonstrates

| Behaviour | Where |
| --- | --- |
| Importing one interface twice, under two `(implements ..)` labels | [wit/world.wit](wit/world.wit) |
| One plugin configured two ways: a server, credential and grant per binding | [deploy/values.wasmcloud.yaml](deploy/values.wasmcloud.yaml) |
| A workload that names the bindings it wants and nothing else | [deploy/workload.yaml](deploy/workload.yaml) |
| Generated per-label Go packages, adapted to the SDK's `nats` types | [stores.go](stores.go) |
| One request that uses both connections | `copyKey` in [main.go](main.go) |

## How it is configured

Three names have to agree, or nothing links:

| Where | `east` | `west` |
|---|---|---|
| WIT import label, [wit/world.wit](wit/world.wit) | `import east: wasmcloud:nats/kv@0.1.4;` | `import west: wasmcloud:nats/kv@0.1.4;` |
| Host group binding key, [deploy/values.wasmcloud.yaml](deploy/values.wasmcloud.yaml) | `bindings.east` | `bindings.west` |
| Workload `hostInterfaces[].name`, [deploy/workload.yaml](deploy/workload.yaml) | `name: east` | `name: west` |

### The operator's half: the host group

The connection strings belong to the operator. They live on the host group's
`wasmcloud-nats` plugin entry in the runtime-operator chart, one per named
binding:

```yaml
runtime:
  hostGroups:
    - name: default
      plugins:
        - id: wasmcloud-nats          # no image/file: configures the built-in plugin
          bindings:
            east:
              config:
                servers: nats://nats-east.nats-kv.svc.cluster.local:4222
                bucket-allow: demo-kv
              secretFrom: [nats-east-creds]   # Secret with key `token`
            west:
              config:
                servers: nats://nats-west.nats-kv.svc.cluster.local:4222
                bucket-allow: demo-kv
              secretFrom: [nats-west-creds]
```

- **`servers`** is the binding's connection string. Leave it unset and the
  binding dials the host group's own NATS. Set it to point the binding at any
  other NATS server.
- **`secretFrom`** names a Secret in the host group's namespace. Each key
  becomes a config key of that binding only, and `token` is the one the
  plugin reads (`password`, `jwt` and `nkey-seed` work the same way). The two
  Secrets are in
  [deploy/nats-binding-secrets.yaml](deploy/nats-binding-secrets.yaml).
  Apply them before installing the chart.
- **`bucket-allow`** denies by default. It is granted per binding, so the same
  bucket name is a separate grant on each connection.
- There is deliberately **no entry-level `config`**. That layer is the base
  under every binding and also the unnamed default route. With it empty, a
  workload that imports plain (unlabeled) `wasmcloud:nats` gets no grant at
  all.

At startup the host logs the bindings it resolved:

```
INFO plugin bindings resolved (see host.plugins) plugin_id="wasmcloud-nats" workload_config="deny" bindings="east,west"
```

### The developer's half: the workload

The workload names the bindings it wants and nothing more:

```yaml
- namespace: wasmcloud
  package: nats
  version: "0.1.4"
  name: east                    # = the WIT label = the binding key
  interfaces: [types, kv]
  config:
    request-timeout-ms: "2000"  # workload-owned; see "When a server is down"
- namespace: wasmcloud
  package: nats
  version: "0.1.4"
  name: west
  interfaces: [types, kv]
  config:
    request-timeout-ms: "2000"
```

The plugin entry leaves `workloadConfig` at its default, `deny`. Under that
setting the manifest cannot set `servers`, a credential, or a wider
`bucket-allow`; a workload that tries is refused (see
[below](#a-workload-cannot-repoint-a-binding)).

### The component

The build names two worlds: the SDK's `wasip3` world for the HTTP handler and
logging, and this example's world, which adds the two labeled imports.
`wasip3` carries no `wasmcloud:nats`, which matters. A world that brought in
*plain* nats imports would leave them unlinked, since this workload binds only
named instances, and the workload would fail to start. `wasmcloud:nats/types`
comes in with `kv` and stays unlabeled, so both labels share one Go type for
`nats-error`: the SDK's.

The SDK's `nats.OpenBucket` cannot reach a labeled binding. Its committed
bindings say `//go:wasmimport wasmcloud:nats/kv@0.1.4 …`, and the instance
name in a `//go:wasmimport` is a compile-time literal. So:

1. [imports/east](imports/east) and [imports/west](imports/west) are
   generated Go packages, one per label, which carry
   `//go:wasmimport east [method]bucket.get` and so on. They are committed, so
   `wash build` needs no extra step.
2. [stores.go](stores.go) adapts both packages to one `Bucket` interface that
   uses the SDK's types (`nats.Entry`, `nats.KeyPage`, `nats.BucketStatus`,
   `*nats.DeniedError`, `nats.ErrKeyNotFound`, …). The two packages declare
   *different* Go types (`east.Entry` ≠ `west.Entry`), but their underlying
   struct types are identical, so one generic adapter converts either label.
   Adding a third server is one more line in the `stores` map:

   ```go
   var stores = map[string]store{
       "east": newStore[*east.Bucket, east.Entry, east.KeyPage, east.BucketStatus]("east", east.Open),
       "west": newStore[*west.Bucket, west.Entry, west.KeyPage, west.BucketStatus]("west", west.Open),
   }
   ```
3. [main.go](main.go) is an ordinary `net/http` mux. `{server}` in the URL
   picks the entry in `stores`:

   | Route | Does |
   |---|---|
   | `PUT /kv/{server}/{key}` | store the body on one server |
   | `GET /kv/{server}/{key}` | read a key from one server |
   | `DELETE /kv/{server}/{key}` | delete a key on one server |
   | `GET /kv/{key}` | read the key through every binding, side by side |
   | `POST /copy/{from}/{to}/{key}` | read from one server and write to the other in one request |
   | `GET /status` | bucket status and keys on every server |

   A grant denial maps to `403`, a missing key to `404`, and anything else from
   NATS to `502`, with the label in the message.

## Prerequisites

| Tool | Version | Why |
|---|---|---|
| Go | 1.27.1+ | |
| `wash` | 2.x | `wash build`, `wash oci push` |
| Docker, `kind`, `kubectl` | any recent | the local cluster and its registry |
| `helm` | 3.8+ | Traefik and the wasmCloud runtime-operator chart (OCI) |
| `wasm-tools` | any recent | optional: inspect the built component's imports |

## Build the Go component

### What the build uses

You install Go and `wash`. Everything else comes from the Go module graph or
is downloaded on first use.

| Piece | Version | Where it comes from | What it does here |
|---|---|---|---|
| Go | 1.27.1+ | you | Compiles `main.go` and `stores.go` for `GOOS=wasip1 GOARCH=wasm` |
| [componentize-go](https://github.com/bytecodealliance/componentize-go) | v0.5.4 | the `tool` line in [go.mod](go.mod), run as `go tool componentize-go` | Resolves the WIT worlds, drives `go build`, and wraps the Go Wasm module into a component |
| wit-bindgen (Go generator) | 0.63.0 | bundled in componentize-go v0.5.4 | Generates Go bindings from WIT; here only through [../regenerate_bindings.sh](../regenerate_bindings.sh) |
| Patched Go `go1.27.1-wasi-on-idle` | | downloaded by componentize-go when needed | Supplies `runtime.wasiOnIdle`, which async (P3) worlds need |
| `go.wasmcloud.dev/component` (the wasmCloud Go SDK) | v0.3.0 | go.mod | The `wasmcloud:component-go/wasip3` world, generated bindings for `wasmcloud:nats/types` and `kv`, and the `nats` helper package |
| `go.bytecodealliance.org/wasi` | v0.1.1 | go.mod | `wasihttp` (a `net/http` handler over `wasi:http/handler@0.3.0`) and `wasilog` (`slog` over `wasi:logging`) |
| `go.bytecodealliance.org/pkg` | v0.4.1 | go.mod | Runtime support for generated bindings: `result`, `option`, futures and streams |
| `wash` | 2.x | you | Runs the build recipe and fetches `wit/deps` from [wkg.lock](wkg.lock) |

The componentize-go Go module is only a small wrapper. On first run it
downloads the matching componentize-go release binary, a Rust program that
carries wit-bindgen and wit-component, into `$XDG_CACHE_HOME/componentize-go`.
The version comes from the module (v0.5.4), so there is nothing to install
separately. The repository's [BUILDING.md](../../../BUILDING.md) explains the
pins and how to build offline.

### The patched Go

Every `wasmcloud:nats` function is an `async func`, so this is a **WASI P3**
component. Async worlds require a Go runtime carrying `runtime.wasiOnIdle`
([golang/go#76775](https://github.com/golang/go/pull/76775)), which is not in
a Go release yet. componentize-go checks the `go` on your `PATH` for the
patch. If it is missing, componentize-go downloads a patched toolchain into
its cache and uses that, leaving your own Go alone. It also sets the
`componentizego_async` build tag, which switches `wasihttp` to its P3
implementation. No setup is needed either way.

### Build it

On a fresh clone, download the Go modules first. componentize-go reads the
SDK's WIT from the module cache and does not fetch it itself:

```bash
go mod download
wash build      # -> build/nats_kv_two_servers.wasm (~8 MB)
```

`wash build` fetches `wasmcloud:nats@0.1.4` into `wit/deps/` (gitignored),
then runs the recipe in [.wash/config.yaml](.wash/config.yaml):

```bash
go tool componentize-go \
  -w 'wasmcloud:component-go/wasip3@0.2.0' \
  -w 'wasmcloud:examples/nats-kv-two-servers@0.1.0' \
  build -o build/nats_kv_two_servers.wasm
```

The two `-w` flags name the worlds that are merged into the component:

- `wasmcloud:component-go/wasip3@0.2.0` is the SDK's P3 world. It brings the
  `wasi:http/handler@0.3.0` export and `wasi:logging`. componentize-go finds
  it through the SDK's `componentize-go.toml`, which defaults to the sync
  `wasip2` world, so this flag is required.
- `wasmcloud:examples/nats-kv-two-servers@0.1.0` is this example's world in
  [wit/world.wit](wit/world.wit), found through
  [componentize-go.toml](componentize-go.toml). It adds the two labeled
  imports, `east` and `west`.

componentize-go then runs `go build` against the Go packages, which already
contain the bindings, and turns the resulting `wasip1` module into a
component whose imports and exports match those two worlds.

The Go bindings are not generated at build time:

- The SDK's world and `wasmcloud:nats/types` and `kv` are generated inside the
  SDK module (`go.wasmcloud.dev/component/imports/...`).
- The labeled instances are generated into [imports/east](imports/east) and
  [imports/west](imports/west), which are committed. Each has the same
  functions as the SDK's `kv` package, but its Wasm imports point at the
  `east` or `west` instance. [stores.go](stores.go) wraps both behind one
  `Bucket` interface.

### Check the result

The built component should show the two labeled instances and one plain
`types`:

```console
$ wasm-tools component wit build/nats_kv_two_servers.wasm | grep -E '^\s*(import|export) .*(wasmcloud:nats|wasi:http/handler)'
  import wasmcloud:nats/types@0.1.4;
  import east: wasmcloud:nats/kv@0.1.4;
  import west: wasmcloud:nats/kv@0.1.4;
  export wasi:http/handler@0.3.0;
```

### Regenerate the labeled bindings

After changing or adding a label in [wit/world.wit](wit/world.wit),
regenerate the per-label packages with
[../regenerate_bindings.sh](../regenerate_bindings.sh) (and add the label to
its list). It runs componentize-go's bundled wit-bindgen with
`--pkg-name go.wasmcloud.dev/component --include-versions`, so the unlabeled
`types` resolve to the SDK's package instead of being generated again.

Each label is generated from its own one-label world,
`nats-kv-two-servers-bindings-<label>`. If both labels are generated from one
world, the second label's package calls `select` stream/future helpers that
are emitted only in the first label's package, and the build fails.

## Run it on kind

All commands run from this directory. The setup is a one-node kind cluster,
Traefik on `127.0.0.1:80`, a plain-HTTP local registry, two NATS servers and
wasmCloud v2.14.0.

### 1. A local registry and the cluster

```bash
# A registry the host can pull from. Skip if kind-registry already runs.
docker run -d --restart=always -p 127.0.0.1:5001:5000 --name kind-registry registry:2

kind create cluster --name nats-kv-two-servers --config deploy/kind.config
docker network connect kind kind-registry   # "already exists" is fine
```

[deploy/kind.config](deploy/kind.config) publishes Traefik's NodePort `30080`
on `127.0.0.1:80`. `kv.localhost` needs no DNS setup, because curl and
browsers resolve `*.localhost` to `127.0.0.1`.

### 2. Traefik

```bash
helm repo add traefik https://traefik.github.io/charts
helm repo update traefik
helm upgrade --install traefik traefik/traefik \
  -n traefik --create-namespace --wait \
  --set service.spec.type=NodePort \
  --set ports.web.nodePort=30080
```

### 3. The two NATS servers and the bucket on each

```bash
kubectl apply -f deploy/nats-servers.yaml
kubectl -n nats-kv wait --for=condition=complete job/create-buckets --timeout=180s
```

[deploy/nats-servers.yaml](deploy/nats-servers.yaml) runs `nats-east` and
`nats-west` (JetStream on, each with its own token) in namespace `nats-kv`.
They share nothing with each other or with wasmCloud's own NATS. The
`create-buckets` Job runs `nats kv add demo-kv` against each server. It also
starts a `nats-box` pod with two wrapper commands, `east` and `west`: `nats`
already pointed at that server with its token, for checking from outside the
component.

### 4. wasmCloud, with the two bindings

```bash
kubectl create namespace wasmcloud
kubectl apply -f deploy/nats-binding-secrets.yaml

helm upgrade --install wasmcloud oci://ghcr.io/wasmcloud/charts/runtime-operator \
  --version 2.14.0 -n wasmcloud -f deploy/values.wasmcloud.yaml --wait

kubectl -n wasmcloud logs deploy/hostgroup-default | grep 'plugin_id="wasmcloud-nats"'
# ... plugin bindings resolved ... plugin_id="wasmcloud-nats" workload_config="deny" bindings="east,west"
```

Besides the bindings, [deploy/values.wasmcloud.yaml](deploy/values.wasmcloud.yaml)
turns off the deprecated runtime-gateway (Traefik routes to a Service the
operator maintains) and passes `--allow-insecure-registries` so the host can
pull from the plain-HTTP `kind-registry`. That flag switches *every* OCI pull
to plain HTTP: use it only for a local test registry.

### 5. The component

```bash
wash build
wash oci push --insecure localhost:5001/nats-kv-two-servers:0.1.0 build/nats_kv_two_servers.wasm
kubectl apply -f deploy/workload.yaml
kubectl -n wasmcloud get workloaddeployments,workloads
```

[deploy/workload.yaml](deploy/workload.yaml) holds a selectorless Service
(the operator writes its EndpointSlices), the `WorkloadDeployment`, and a
Traefik Ingress for `kv.localhost`. The image is `kind-registry:5000/…`,
because that is the registry's name inside the cluster; you pushed through
`localhost:5001`.

## Try it

```console
$ H=http://kv.localhost

$ curl -X PUT --data 'hello from east' $H/kv/east/greeting
{"bucket":"demo-kv","key":"greeting","revision":1,"server":"east"}
$ curl -X PUT --data 'hello from west' $H/kv/west/greeting
{"bucket":"demo-kv","key":"greeting","revision":1,"server":"west"}
$ curl -X PUT --data 'only on east' $H/kv/east/east-only
{"bucket":"demo-kv","key":"east-only","revision":2,"server":"east"}

# Same bucket name, same key, two servers, two values:
$ curl $H/kv/greeting
{"east":{"created_at":"…","key":"greeting","revision":1,"server":"east","value":"hello from east"},
 "west":{"created_at":"…","key":"greeting","revision":1,"server":"west","value":"hello from west"}}

# A key written through one binding is not on the other server:
$ curl $H/kv/east-only
{"east":{…,"value":"only on east"},"west":null}
$ curl $H/kv/west/east-only
west: get: nats: key not found                                    # 404

# One request, both connections:
$ curl -X POST $H/copy/east/west/east-only
{"from":"east","from_revision":2,"key":"east-only","to":"west","to_revision":2}

$ curl -X DELETE $H/kv/east/greeting                              # 204, east only
$ curl $H/status
{"east":{"bucket":"demo-kv","bytes":213,"history":5,"keys":["east-only"],"keys_truncated":false,"values":3},
 "west":{"bucket":"demo-kv","bytes":128,"history":5,"keys":["east-only","greeting"],"keys_truncated":false,"values":2}}
```

The same state, read from each server directly with the `nats` CLI, without
going through the component:

```console
$ kubectl -n nats-kv exec nats-box -- east kv ls demo-kv
east-only
$ kubectl -n nats-kv exec nats-box -- west kv ls demo-kv
greeting
east-only
$ kubectl -n nats-kv exec nats-box -- west kv get demo-kv greeting --raw
hello from west
```

The component's `wasi:logging` lines reach the host log with the label on
each:

```bash
kubectl -n wasmcloud logs deploy/hostgroup-default | grep 'context="nats-kv-two-servers"'
# ...wasi.logging.log{level=Level::Info context="nats-kv-two-servers"}: server="east" bucket="demo-kv" key="greeting" delete ...
```

## When a server is down

Each binding is its own connection, so **once the workload is running**, one
server's outage stays on its label. With `nats-west` scaled to 0 replicas:

```console
$ curl $H/kv/east/east-only
{"created_at":"…","key":"east-only","revision":2,"server":"east","value":"only on east"}    # 200, 0.02s

$ curl $H/kv/west/greeting
west: open bucket: nats: timeout: bucket 'demo-kv': JetStream API request timed out         # 502, 2.0s

$ curl $H/kv/east-only
{"east":{…,"value":"only on east"},"west":{"error":"nats: timeout: bucket 'demo-kv': JetStream API request timed out"}}
```

Two things you would not guess:

- **`request-timeout-ms` is what bounds the failure.** Without it, a call to
  the dead server waits on the reconnecting client until something upstream
  gives up, and any request that touches both servers (`GET /kv/{key}`,
  `/status`) stalls with it. With `request-timeout-ms: "2000"` on the
  workload's entries, the call fails in 2 s with a typed timeout. That key is
  workload-owned, so `deny` allows it.
- **A workload cannot start while any of its bindings' servers is
  unreachable.** Every binding is dialed at workload start, so with
  `nats-west` down, a new or updated workload fails as a whole, `east`
  included:

  ```
  failed to start workload ... reason="failed to connect to NATS at nats://nats-west.nats-kv.svc.cluster.local:4222 using token auth: IO error: Connection refused (os error 111)"
  ```

  The operator retries: in testing, the workload came up about 40 s after
  `nats-west` returned. During a rollout, the previous revision keeps serving.
  If one server's availability must not block the others, put the workloads
  that need it on a binding of their own.

The servers keep their data in `emptyDir`, so a restarted server comes back
without its bucket. Recreate it with
`kubectl -n nats-kv delete job create-buckets && kubectl apply -f deploy/nats-servers.yaml`.

## A workload cannot repoint a binding

A variant of the workload that sets `servers` on its `east` entry, pointing it
at `nats-west`, is refused at bind:

```
cannot bind plugin 'wasmcloud-nats': it sets `servers`, which belong to the operator; a manifest that
set them could point itself at another backend, widen its own grant, or decide how much host time its
connections take. Remove them from the manifest, or ask the operator to declare them under `host.plugins`
```

The same applies to credentials and to widening `bucket-allow`. Connection
strings are the operator's decision, made per binding.

## Limits and traps

- **One label is one interface instance.** WIT refuses `import east: …` twice,
  so this component takes `kv` from the `east` binding and cannot also take
  `kv-admin` (bucket create) or `core` from it. That is why the buckets are
  created out of band, by a Job.
- **`Keys` is capped host-side** and reports `keys_truncated`; it does not
  paginate. `/status` lists every key only because the buckets are small.
- **`wash dev` is not covered.** The example needs two NATS servers, each
  behind its own named binding, so it runs on a cluster. CI builds it but
  does not smoke-test it.

## Files

| Path | What it is |
|---|---|
| [main.go](main.go) | The HTTP routes. Picks a store by label; maps typed NATS errors to statuses. |
| [stores.go](stores.go) | The `east`/`west` → `Bucket` adapter (one generic type for any label) and the nats-error → SDK error mapping. |
| [imports/](imports) | Generated, committed: one Go package per label. |
| [wit/world.wit](wit/world.wit) | The component's world (two labeled `kv` imports) and the one-label bindings worlds. |
| [deploy/kind.config](deploy/kind.config) | One-node kind cluster, Traefik on `127.0.0.1:80`. |
| [deploy/nats-servers.yaml](deploy/nats-servers.yaml) | `nats-east`, `nats-west`, the `create-buckets` Job, and a `nats-box` pod. |
| [deploy/nats-binding-secrets.yaml](deploy/nats-binding-secrets.yaml) | One token Secret per binding, in the host group's namespace. |
| [deploy/values.wasmcloud.yaml](deploy/values.wasmcloud.yaml) | **Operator's half**: runtime-operator values with the `east`/`west` bindings. |
| [deploy/workload.yaml](deploy/workload.yaml) | **Developer's half**: the Service, the `WorkloadDeployment` (two named entries), and the Ingress. |

## Clean up

```bash
kind delete cluster --name nats-kv-two-servers
docker rm -f kind-registry    # if you started it for this example
```
