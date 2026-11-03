# noPerfection

**noPerfection** is the **first [zeromq](https://zeromq.org/) based framework** for writing distributed systems. Written in golang.

I wrote it for myself to quickly write backends, deamons, desktop apps without worrying in the technical debts. Super glad to share it for others. Released under **public domain**.

> For now it has no production code yet except alpha version. For the roadmap and details visit the website [ara.foundation](https://ara.foundation/)

It supports all major zeromq sockets: `PUB/SUB`, `REQ/REP`, `ROUTER/DEALER`, `PAIR` and `PUSH/PULL`. Additionally, it introduces few higher level concepts to organize sockets into a scalable, self-modifiable and secure module tree.

### Roadmap

- ✅ Supports major zeromq sockets, plus TCP, IPC and Inproc protocols.
- ✅ Tutorial and samples [https://github.com/noPerfection/showcase/tutorial](https://github.com/noPerfection/showcase/tutorial)
- ✅ Security enabled and handled internally using [Elliptic Curves](https://en.wikipedia.org/wiki/Curve25519) (socket-to-socket) and [HMAC](https://en.wikipedia.org/wiki/HMAC) (per-route).
- 🠞 **2 production ready use cases**
- 🠞 API Reference
- 🠞 Documentation and guideline
- 🠞 Package Manager **CascadeFund**
- 🠞 Protocol spec, available draft is at [NO_PERFECTION.md](./NO_PERFECTION.md).
- 🠞 Official website


## Hello World

First follow the [installation](./README.md#installation) instructions, then create a new golang project.

1. Open a command prompt and cd to your home directory.

On Linux or Mac:

```bash
cd
```

On Windows:

```bash
cd %HOMEPATH%
```

1. Create a hello directory for your go source code.

```bash
mkdir hello-world
cd hello-world
```

1. Initialize go to start tracking dependencies and download noPerfection module.

```bash
go mod init example/hello
go get github.com/noPerfection/service
```

1. The hello-world service.

Copy-paste the following source code at `cmd/service/main.go`

```go
package main

import (
	"fmt"

	"github.com/noPerfection/service"
)

func main() {
	app, _ := service.New()

	app.Route("hello", onHello)

	app.Start()
	defer app.Close()

	fmt.Println("hello service is running")
	app.Wait()
}

func onHello(req service.RequestInterface) service.ReplyInterface {
	name, _ := req.RouteParameters().StringValue("name")

	return req.Ok(map[string]interface{}{"message": "hello " + name})
}
```

1. The client that sends a message to the service.

Copy-paste the following source code at`cmd/client/main.go`

```go
package main

import (
	"fmt"
	"github.com/noPerfection/service"
)

func main() {
	c, _ := service.NewClient()
	defer c.Close()

	req := service.RequestMsg("hello", map[string]any{"name": "Jonny Dough"})
	reply, _ := c.Request(req)

	msg, _ := reply.ReplyParameters().StringValue("message")
	fmt.Println(msg)
}
```

1. Test

In the first command prompt start the service.

```bash
go run ./cmd/service
```

On a new terminal run the client.

```bash
go run ./cmd/client/main.go
```



# noPerfection features

1. **It's the first framework based on [zeromq](https://zeromq.org/)**.
2. **It's a framework as a library**: no predefined file structure, directory layout up to you.
3. **Structurized microservice mesh**: instead it organizes runtime structure as socket pipelines with service concept.
4. **Security built-in and hardcoded**: for socket pipeline noPerfection uses two factor security: CURVE keys and HMAC. 
5. **scale-on-demand**: start noPerfection app as an MVP. Convert into a concurrent thread any sub-module by adding a socket. To turn a thread into a separate OS process or cloud cluster, simply change the service's configuration.
6. **Manages dependency itself**: the main service starts and relaunches dependency tree itself.
7. **language, environment agnostic**: rewrite any module in [zeromq bindings list](http://wiki.zeromq.org/bindings:_start) available languages. microservices also doesn't know where the service is? same process, same computer or remote, since it abstracts environment and manages it itself. 
8. **modular**: message format, language support, socket or service types, and environments interaction are replaceable.

---

> ### **The long term goal of noPerfection is to make self-modifiable apps which live on the internet and serves people's request from your computer**. 

The tutorial walkthrough covering noPerfection features are available on [noPerfection tutorial](https://github.com/noPerfection/showcase/tutorial). For more details visit [Ara Foundation](https://ara.foundation/).

# Testing

Run the module tests from this repository root:

```bash
go test ./...
```

### Proxy tests

| File | Focus |
| ---- | ----- |
| [`proxy_test.go`](./proxy_test.go) | Proxy **topology** wiring (hardcoded config, endpoints, default service records). |
| [`proxy_pnp_helpers_test.go`](./proxy_pnp_helpers_test.go) | Shared **plug-and-play (`pp`)** helpers (routes, handlers, client helpers). |
| [`proxy_pnp_unit1_test.go`](./proxy_pnp_unit1_test.go) | PnP **unit 1**: proxy lifecycle without outbounds. |
| [`proxy_pnp_unit2_test.go`](./proxy_pnp_unit2_test.go) | PnP **unit 2**: managed proxy; imitated host manager handshake (whitelist + secure-outbounds), host main as handler only. |
| [`proxy_pnp_unit3_test.go`](./proxy_pnp_unit3_test.go) | PnP **unit 3**: **front proxy** in a chain (tutorial 004 `cmd/proxy` role); independent + proxy2 are topology + handlers only. |

#### `TestPnPProxyUnit1LifecycleWithoutOutbounds`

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

#### `TestPnPProxyUnit2ManagedForwardViaWhitelistAndSecureOutbounds`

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

#### `TestPnPProxyUnit3FrontProxyChain`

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

# Installation

### Zeromq's C library & Libsodium

noPerfection uses the `pebbe/zmq4`, a go wrapper around `libzmq` C library. For the CURVE it uses the `libsodium`.

On **Windows**, better to use [vcpkg](https://vcpkg.io/en/):

```bash
vcpkg install zeromq[sodium]
```

For more details [vcpkg.link/zeromq](https://vcpkg.link/ports/zeromq).

---

On **Linux** or **OSX**, the zeromq has the official installation steps on [zeromq.org/download/](https://zeromq.org/download/).

---



#### Libsodium MacOS

```bash
brew install libsodium
```



#### Libsodium Linux Fedora

```bash
sudo dnf install libsodium-devel gcc
```



#### Libsodium Linux Ubuntu/Debian/Mint

```bash
sudo apt update
sudo apt install libsodium-dev build-essential
```



#### Libsodium Linux Arch

```bash
sudo pacman -Syu libsodium base-devel
```



#### Libsodium Linux SUSE

```bash
sudo zypper in libsodium-devel devel_basis
```

---

