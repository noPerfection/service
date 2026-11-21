# Testing

> Check the [README's](./README.md) installation page first.

Run the module tests from this repository root:

```bash
go test ./...
```

### Proxy plug-and-play

| File | Focus |
| ---- | ----- |
| [`proxy_test.go`](./proxy_test.go) | Proxy **topology** wiring (hardcoded config, endpoints, default service records). |
| [`proxy_pnp_helpers_test.go`](./proxy_pnp_helpers_test.go) | Shared **plug-and-play (`pp`)** helpers (routes, handlers, client helpers). |
| [`proxy_pnp_unit1_test.go`](./proxy_pnp_unit1_test.go) | PnP **unit 1**: proxy lifecycle without outbounds. |
| [`proxy_pnp_unit2_test.go`](./proxy_pnp_unit2_test.go) | PnP **unit 2**: managed proxy; imitated host manager handshake (whitelist + secure-outbounds), host main as handler only. |
| [`proxy_pnp_unit3_test.go`](./proxy_pnp_unit3_test.go) | PnP **unit 3**: **front proxy** in a chain (tutorial 004 `cmd/proxy` role); independent + proxy2 are topology + handlers only. |
| [`proxy_pnp_unit5_test.go`](./proxy_pnp_unit5_test.go) | PnP **unit 5**: same as unit 2, real started **Independent** downstream (`TestPnPProxyUnit5` proxy-first; `TestPnPProxyUnit5IndependentStart` independent-first). |
| [`proxy_pnp_unit6_test.go`](./proxy_pnp_unit6_test.go) | PnP **unit 6**: same scenario, real started **Extension** downstream. |
| [`proxy_pnp_unit7_test.go`](./proxy_pnp_unit7_test.go) | PnP **unit 7**: same scenario, rear **Proxy** downstream (`CommandDeps` on front). |

### Extension plug-and-play

Extensions are a **list** of co-available services (not a proxy chain). `ProxyFacade` / `GetProxyFacade` resolve one proxy hop; `ExtensionFacades` / `GetExtensionFacades` return every extension in the dep list.

| File | Focus |
| ---- | ----- |
| [`ext_pnp_helpers_test.go`](./ext_pnp_helpers_test.go) | Shared fixtures (NewExt, Independent with `Extensions`, dial helpers). |
| [`ext_pnp_unit1_test.go`](./ext_pnp_unit1_test.go) | Ext **unit 1**: Extension alone; host manager handshake imitated; outside denied. |
| [`ext_pnp_unit2_test.go`](./ext_pnp_unit2_test.go) | Ext **unit 2**: real Independent — variant proxy baseline; variant extension via `handleFunc` + NPAC. |
| [`ext_pnp_unit3_test.go`](./ext_pnp_unit3_test.go) | Ext **unit 3**: command dep `hello` → `[ext1, ext2]`; both available (list, not chain). |
| [`ext_pnp_unit4_test.go`](./ext_pnp_unit4_test.go) | Ext **unit 4**: handler-dep vs command-dep availability matrix. |
| [`ext_pnp_unit5_test.go`](./ext_pnp_unit5_test.go) | Ext **unit 5**: two handler-dep + two command-dep extensions; three Independent commands. |

```bash
go test -count=1 -run TestPnPExtUnit -v .
```

#### `TestPnPProxyUnit1`

One isolated proxy with two routed commands on the main handler:

- **`hello`** — handled locally (`pnpHelloWorldHandler` → reply `message: hello world`).
- **`forward`** — calls `Forward()` (`pnpHelloProxyHandler`); needs configured outbounds.

The test steps:

1. Build the proxy and register both routes, but do **not** call `Start()`. A client sends `hello` and must get a **timeout** (nothing is listening yet).
2. Call `Start()`. The client sends `hello` again and must get **`hello world`** (local route, no downstream service).
3. The client sends **`forward`**. The reply must **fail** with an error that mentions **`no outbounds`** (no forward target registered on the proxified handler).

Run only this case:

```bash
go test -count=1 -run TestPnPProxyUnit1 -v .
```

#### `TestPnPProxyUnit2`

Host (independent) and proxy share a topology JSON: the host’s main handler declares a **command dep** on the proxy for `forward`. Only the **proxy** is started with `Start()`. The host is **not** an `Independent` service in this test — topology records + standalone handlers imitate the host manager handshake on the proxy TCP manager:

1. Signed **`whitelist-caller`** on the proxy manager (HMAC secret for manager commands).
2. **`secure-outbounds`** on the proxy manager (registers the proxy `forward` route → host main, same end state as production `register-handler-outbounds`).

Steps (see subtests in `proxy_pnp_unit2_test.go`):

1. **`step_1`** — host not active → **`no outbounds`**, then imitated manager handshake on the proxy.
2. **`step_2`** — host **main** up → **`from-host`**, then crash (rotate HMAC) → forward **not whitelisted** / access denied.
3. **`step_4`** — re-handshake on proxy (new HMAC on outbound) → **`from-host`** again (subtest runs before step_3 so the host handler can stay up).
4. **`step_3`** — stop host **main** → **`forward`** **request-timeout**.

```bash
go test -count=1 -run TestPnPProxyUnit2 -v .
```

Run unit 1 and unit 2 in separate `-run` filters if you hit a stale inproc topology handler when executing both in one `go test .` pass (same process).

#### `TestPnPProxyUnit3`

Three services in topology (independent, front proxy, proxy2) like tutorial **004-multiple-proxies** (`showcase/tutorial/004-multiple-proxies`, front proxy = `cmd/proxy`). Only the **front** proxy runs with `Start()`. Independent manager: **whitelist-caller** on the front manager only (no front→host outbound in this chain). Proxy2 manager (PnP shortcut onto the front manager): **whitelist-caller** + **secure-outbounds** for front→proxy2; proxy2 **main** is a handler that returns success without forwarding to the host.

Subtests:

1. **`step_1`** — `forward` fails (**no outbounds**), then chain handshake on the front manager.
2. **`step_2`** — zap + proxy2 main **Start**, inbound HMAC synced → **`from-proxy2-chain`**.
3. **`step_3`** — crash scenarios (subtests):
   - **`proxy2_crash`** — stop proxy2 main → forward **timeout**; proxy2 manager `secure-outbounds` + step_2 bring-up → forward OK.
   - **`front_proxy_crash`** — front `Stop`/`Start` → **no outbounds**; chain handshake → **timeout** (proxy2 not synced); proxy2 `secure-outbounds` + zap/whitelist → forward OK.

```bash
go test -count=1 -run TestPnPProxyUnit3 -v .
```

### Topology plug-and-play

Topology PnP checks that the topology lets services connect and disconnect while they are running. Each unit adds one more service or link. A service is only reachable after its record is in the topology and it has started. Removing it, or never adding it, drops the link.

| File | Focus |
| ---- | ----- |
| [`topology_pnp_unit1_test.go`](./topology_pnp_unit1_test.go) | Topology PnP **unit 1**: one independent service, one command dep, target not added. |

#### `TestPnPTopologyUnit1`

One **Independent** service. Its main handler declares a **command dep** on `hello-world` that names a proxy. That proxy is not added to the topology.

`allowServiceManager` skips the missing proxy and returns its full topology link. The manager prints how many dependencies are missing. Protocol-order checks and npac registration skip that proxy, so `Start()` succeeds. The missing proxy stays unresolved until it is added and the handshake revives it. Nothing else is in the topology yet.

```bash
go test -count=1 -run TestPnPTopologyUnit1 -v .
```
