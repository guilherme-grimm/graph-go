# CONTEXT.md

Domain context for graph-go. Read this before working in the codebase; it defines the vocabulary every issue, test, and proposal should use. Engineering skills consume it via `docs/agents/domain.md`.

For architectural decisions, see `docs/adr/`.

---

## What graph-go is

A CLI-first infrastructure mapper. It auto-discovers running infrastructure — from Docker containers and Kubernetes clusters — probes the databases and storage services behind them, and serves an interactive graph (nodes + edges) over a REST API and WebSocket with live health. Zero config when the Docker socket and/or in-cluster Kubernetes credentials are present; a YAML config file is an escape hatch for services unreachable via discovery.

Tagline: **"See your infrastructure. Zero Config."**

---

## Package map (bounded contexts)

| Package | Role |
|---|---|
| `cmd/app` | CLI entrypoint (cobra). Subcommands: `serve`, `scan`, `validate`, `mcp`, `demo`, `version`, `--health-check`. Logger construction + `defer Sync()`. |
| `internal/config` | YAML config load + validate. `Config`, `ConnectionEntry`, Docker/K8s toggles. Env overrides populate zero fields only. |
| `internal/logging` | The single zap construction site (`New(level, format)`). See ADR-0001. |
| `internal/discovery` | The `Discoverer` contract + `ServiceInfo`. Backends live in subpackages. |
| `internal/discovery/docker` | Docker discoverer: classifies containers, extracts credentials, watches Docker events, honors `graphgo.*` labels. |
| `internal/discovery/kubernetes` | K8s discoverer: informers with debounced events, maps cluster snapshot to topology nodes/edges. |
| `internal/adapters` | The `Adapter` interface, the `Catalog` (connection type → constructor), `Registry` (the aggregator), cache, singleflight, topology merge. |
| `internal/adapters/{postgres,mongodb,mysql,redis,elasticsearch,s3,http}` | One package per datastore. Listed in `catalog.Default()` (ADR-0002). |
| `internal/adapters/adaptertest` | The contract test suite every adapter must pass. |
| `internal/graph` | The graph model: `Graph`, `nodes.Node`, `edges.Edge`, `health.Status`. `render/` turns a `Graph` into Mermaid or Graphviz DOT for `scan --format`. |
| `internal/redact` | Masks credentials (URL passwords, `password=`-style pairs, bearer tokens, sensitive map keys) in node metadata and health metrics. Applied once in the `Registry`. |
| `internal/mcp` | MCP server for agents (ADR-0003): a warm `Registry` built in the background at launch (`StartBackend` → `server.StartRegistry`) behind three read-only tools — `get_topology` (filters, summary above 300 nodes, byte cap), `get_node`, `find_nodes`. |
| `internal/server` | HTTP server, routes, CORS, WebSocket, registry/bootstrap wiring. |
| `internal/webui` | Embedded frontend (React build) served as SPA fallback. |

---

## Glossary

Use these terms exactly. Don't drift to synonyms.

- **Discoverer** — A backend that produces a `[]ServiceInfo` snapshot of what's running. Implementations: `docker`, `kubernetes`. Contract: `Discover`, `Watch`, `Close`. Lives in `internal/discovery/{name}/`.
- **Adapter** — A backend that probes a single datastore and returns nodes + edges. Implementations: `postgres`, `mongodb`, `mysql`, `redis`, `elasticsearch`, `s3`, `http`. Contract: `Connect`, `Discover`, `Health`, `Close`. Lives in `internal/adapters/{name}/`.
- **Registry** — The aggregator. Owns adapters + topology sets, runs `DiscoverAll`, caches the merged graph. `internal/adapters/registry.go`. Holds live adapter *instances* — distinct from the **Catalog**, which holds the constructors.
- **Catalog** — The set of adapter constructors the binary knows how to build, keyed by connection type. Immutable, built once at the composition root (`internal/adapters/catalog`). Compile-time only: never a user-facing list of which adapters to enable.
- **Connection type** — The canonical identifier for a kind of datastore (`postgres`, `redis`, `s3`, …). Produced by Docker classification or the YAML `type:` field, and the key the Catalog is keyed by. `docker.ServiceType` and `nodes.NodeType` are the same identifier in different clothes; unifying them into one Go type is deliberately deferred.
- **ServiceInfo** — The uniform output of a Discoverer. Two flavors: topology-producing (populates `Nodes`/`Edges` directly, e.g. K8s) and adapter-oriented (populates `Config` for adapter bridging, e.g. Docker).
- **Node** — A vertex in the graph. Has `Id`, `Type`, `Name`, `Parent`, `Metadata`, `Health`. `internal/graph/nodes/nodes.go`.
- **Edge** — A relationship between two nodes. `Id`, `Source`, `Target`, `Type`, `Label`. `internal/graph/edges/edges.go`.
- **Service node** — The top-level parent node the Registry synthesizes for each registered adapter. ID pattern: `service-<name>`. Children are re-parented under it with a `contains` edge.
- **Topology** — Pre-built nodes/edges contributed by a discoverer (not the adapter path). Injected via `Registry.SetTopology(source, nodes, edges)`. Merged into `DiscoverAll` output.
- **Health status** — One of `healthy`, `degraded`, `unhealthy`, `unknown`. `health.Status`. Adapter `Health()` returns a `HealthMetrics` map that must include a `status` key.
- **Cache** — 30s TTL, whole-graph, guarded by singleflight to prevent stampede. `InvalidateCache()` drops everything.
- **Contract tests** — `adaptertest.RunContractTests`: validates Connect/disconnect lifecycle, node/edge discovery (unique IDs, valid parent refs, correct types), and health metrics. Every adapter MUST pass.
- **Classification** — Docker discoverer maps an image string to a `ServiceType` via ordered rules (`classifier.go`). `graphgo.*` labels override classification.
- **`graphgo.*` labels** — Docker container labels: `ignore`, `type`, `dsn`, `node-type`, `name`. Escape hatch for misclassified or hidden containers.

---

## Core contracts

### Adapter (`internal/adapters/adapters.go`)

```go
type Adapter interface {
    Connect(config ConnectionConfig) error
    Discover() ([]nodes.Node, []edges.Edge, error)
    Health() (HealthMetrics, error)
    Close() error
}
```

- `ConnectionConfig` and `HealthMetrics` are both `map[string]any`.
- `Health()` must include a `"status"` key (`healthy`/`degraded`/`unhealthy`); the error return is reserved for "health cannot be determined at all" (e.g. not initialized), not for an unhealthy service.
- Listed in the **Catalog**: one entry in `catalog.Default()` maps the connection type to a constructor. No `init()` self-registration. (ADR-0002)
- The logger argument is always non-nil (falls back to no-op).

### Discoverer (`internal/discovery/discovery.go`)

```go
type Discoverer interface {
    Name() string
    Discover(ctx context.Context) ([]ServiceInfo, error)
    Watch(ctx context.Context, onChange func()) error
    Close() error
}
```

- Implementations must be safe for concurrent `Discover` + `Watch` callbacks.
- `Watch` returns when `ctx` is cancelled or an unrecoverable error occurs.

### Registry (`internal/adapters/registry.go`)

```go
type Registry interface {
    Register(name string, connType string, adapter Adapter, config ConnectionConfig) error // closes the adapter it replaces
    Unregister(name string) error // closes + removes; next DiscoverAll drops its nodes
    Get(name string) (Adapter, bool)
    Names() []string
    DiscoverAll() (*graph.Graph, error)
    HealthAll() []health.HealthMetrics
    InvalidateCache()
    SetTopology(source string, n []nodes.Node, e []edges.Edge)
    CloseAll() error
}
```

---

## Data model

### Node (`internal/graph/nodes/nodes.go`)

```go
type Node struct {
    Id       string
    Type     string         // NodeType consts exist but the field is string
    Name     string
    Parent   string         // empty = top-level
    Metadata map[string]any
    Health   string         // health.Status as string
}
```

Node types: `postgres`, `mongodb`, `redis`, `s3`, `mysql`, `elasticsearch`, `database`, `table`, `collection`, `bucket`, `storage`, `service`, `api`, `gateway`, `auth`, `queue`, `cache`, `index`, plus K8s: `namespace`, `deployment`, `statefulset`, `daemonset`, `pod`, `k8s_service`.

### Edge (`internal/graph/edges/edges.go`)

```go
type Edge struct {
    Id, Source, Target, Type, Label string
}
```

Only `routes_to` is a typed const (`TypeRoutesTo`). `contains`, `foreign_key`, and others are string literals used directly in adapters — promoted to consts incrementally as they become shared vocabulary.

### Health (`internal/graph/health/health.go`)

`Status`: `healthy`, `degraded`, `unhealthy`, `unknown`. `HealthMetrics`: `{ NodeID, Status, Metrics, Timestamp }`.

### Graph

`{ Nodes []Node, Edges []Edge }` — JSON-serialized over the API.

---

## Node hierarchy

```
Adapter-discovered:
  service-<name>            (Registry-synthesized service node)
      └─ database/bucket    (adapter top-level, re-parented)
          └─ table/collection/prefix/index

Kubernetes-discovered (topology):
  k8s-<ns>-namespace-<ns>
      └─ k8s-<ns>-<deployment|statefulset|daemonset>-<name>
          └─ k8s-<ns>-pod-<name>
      └─ k8s-<ns>-k8s_service-<name>  ──routes_to──▶  pod
```

## ID conventions

- Service node: `service-<name>` (name from config or Docker label).
- Docker connection address: chosen from where graph-go runs (`resolveAddress`, `internal/discovery/docker/address.go`). In order: the configured `docker.network`; inside a container, the target's IP on a network both share; a published host port (on the host via loopback, from a container via the gateway when bound on all interfaces); on a Linux host, the container IP; finally the Compose service name, which resolves only inside the project's network. graph-go detects its own container at startup (`/.dockerenv`, mountinfo, hostname) and skips it during discovery. If its own container isn't found on the daemon but `DOCKER_HOST` names a container on it (a socket proxy in the same Compose project), graph-go shares that container's network and the steps above apply. Otherwise it's treated as on a foreign daemon (a `docker:dind` box, a CI job using `DOCKER_HOST=tcp://docker:2375`), where gateways and shared networks don't apply. With a local daemon (unix socket, named pipe, loopback TCP), graph-go uses the container IP on a network whose subnet holds one of its own addresses. With a remote one, it uses a published port: on the `DOCKER_HOST` host when bound on all interfaces, on the bound IP otherwise (loopback bindings are skipped). Anything else falls back to the Compose service name (for a non-Compose container, its IP), as before, rather than dialing an address graph-go can't show is reachable. If the daemon can't be asked whether `DOCKER_HOST` is one of its containers, graph-go keeps the in-container defaults.
- Adapter node and edge IDs are built from what an adapter finds (`pg-<db>-<table>`), not from the server it found it on. When two adapters emit the same ID (two Postgres servers with a `shop` database), the registry qualifies it as `<id>@<adapter>` (`pg-shop@trader.db`) in each, and rewrites that adapter's `parent` refs and edge endpoints to match (`qualifyCollidingIDs`, `internal/adapters/ids.go`). Unique IDs stay bare; topology IDs (Kubernetes) are never rewritten. A YAML `depends_on` target that names an ID now qualified must use the qualified form.
- Docker adapter name: the Compose service name (`db`), else the container name. When two containers would get the same name, Compose services are qualified as `<project>.<service>` (`trader.db`); replicas still colliding after that use the container name (`trader-db-2`). Unique names stay bare, so YAML overrides keep matching them; to override a qualified service, use the qualified name.
- Kubernetes: `k8s-<namespace>-<kind>-<name>`; cluster-scoped resources (namespaces) use empty namespace.
- Adapter-internal IDs are adapter-specific. Redis: `redis` (the instance), `redis-<db>`, `redis-contains-<db>`; Elasticsearch: `es` (the cluster), `es-<index>`, `es-contains-<index>`. Neither carries the server's address, which for a container is an IP that changes on every recreate. Their roots are constant, so with two Redis (or ES) adapters the roots are always qualified (`redis@cache-a`), and children qualify whenever both emit them. Since Redis lists only dbs that hold keys, a db emptying or refilling on one server, or one adapter failing its discovery pass, can add or drop the other's qualifier. An HTTP adapter named `redis` or `es` collides with those roots the same way, so its `depends_on` targets must use the qualified form.

---

## Runtime flow

1. CLI (`cmd/app`) builds config + logger, calls `server.NewServer`.
2. `NewServer` → `BuildRegistry` (in `bootstrap.go`): constructs adapters from config connections + Docker-discovered services, registers each, builds discoverers, starts a `Watch()` goroutine per discoverer.
3. `Watch` callback (`buildOnChange`): topology-producing discoverers re-read their snapshot and `SetTopology`; adapter-oriented discoverers re-sync through `serviceSync` (`internal/server/sync.go`), which merges YAML overrides, skips services whose type+config are unchanged, (re)registers the rest in parallel, and unregisters services from that source that disappeared (stale-node pruning). YAML-only connections are never pruned.
4. `DiscoverAll`: cache check (RLock) → singleflight → double-check → snapshot adapters (RLock, release before I/O) → sequential `adapter.Discover()` per adapter → synthesize service nodes + re-parent children → merge topology → cache + return shallow copy.
5. HTTP routes: `GET /api/graph` (full graph), `GET /api/node/{id}`, `GET /api/health` (adapter health), `WS /websocket` (live updates), `GET /health` (liveness), SPA fallback for the embedded UI.
6. WebSocket: emits `health_batch` (every 5s, only nodes whose health changed since the last tick for that connection, plus a full snapshot on the second tick and after a `graph_update`; nothing when nothing changed) and `graph_update` (when the node-ID set changes; payload empty → client re-fetches `/api/graph`). Messages wrapped as `{ "type", "payload" }`; no timestamp field.
7. Graceful shutdown: signal → stop HTTP server → `cleanup()` (closes discoverers + `CloseAll` adapters).

---

## Invariants

- An adapter whose `Connect` fails is never registered: it is logged and skipped, and has no node. An adapter that registered but whose `Discover` fails becomes an `unhealthy` service node with its error in `Metadata["error"]`. Neither fails the whole `DiscoverAll`.
- Credentials never leave the process: `Registry.DiscoverAll` and `HealthAll` pass all node metadata and health metrics through `internal/redact` before caching, so the UI, `scan` and MCP all get masked data.
- `stdout` is reserved for machine-readable data (`scan` JSON or diagram output); all logging goes to `stderr`. (ADR-0001)
- The logger is threaded via constructor, never read from a global. (ADR-0001)
- Env overrides only populate zero-valued config fields; explicit YAML always wins.
- `shallowCopyGraph` copies the `Graph` struct but `Nodes`/`Edges` slices share backing arrays with the cached graph — callers must not mutate returned slices in place. (Current callers serialize to JSON immediately.)
- HTTP adapters manage their own top-level service node (no registry-synthesized parent); all other adapter types get one.
- Every adapter must pass `adaptertest.RunContractTests` and have integration tests with real testcontainers (build tag `integration`). No mocks for datastore adapters.

---

## Key decisions

- **ADR-0001** — zap `SugaredLogger` over stdlib `log/slog`. Logger constructed once in `internal/logging`, threaded via constructor, no globals.
- **ADR-0003** — MCP server: a warm stdio process behind three read-only tools (`get_topology`, `get_node`, `find_nodes`), same node/edge shapes as `scan`, a summary above 300 nodes, a byte cap on the whole result, and credentials masked at the registry.
- **Explicit adapter registration** — no `init()` side effects, no blank imports. `internal/adapters/catalog` names every adapter in one readable list; `cmd/app` builds the Catalog and passes it in. `internal/server` imports only the `Adapter` interface, never a concrete adapter, so any composition root (MCP, flow sampling) can assemble its own set.
- **Two discoverer flavors** — topology-producing (K8s, emits nodes/edges directly) vs adapter-oriented (Docker, emits `Config` for the adapter bridge). Keeps the `Discoverer` contract uniform while letting each backend contribute at the right level.
- **Sequential adapter discovery** — `DiscoverAll` probes adapters one at a time. Acceptable at current adapter counts; the latency floor for many remote datastores.

---

## Adding to the system

- **New adapter**: `internal/adapters/{name}/` → implement `Adapter` → integration test with `adaptertest.RunContractTests` → add one entry to `catalog.Default()` → node type in `nodes.go` → frontend type + icon.
- **New discoverer**: `internal/discovery/{name}/` → implement `Discoverer` → `build{Name}Discovery()` in `server.go` → integration tests with real infrastructure (no mocks).
