# noPerfection

**noPerfection** is the **[zeromq](https://zeromq.org/) based framework** for writing distributed systems. Written in golang and framework comes as a library: no file structure rules, no architecture rules.

In `noPerfection` library, the app is consists of the services. Developers who wants to create an app needs to use [noPerfection/service](https://github.com/noPerfection/service) library.

> This documentation explains the rules for the library

## Services
Services are collection of the user functions that are invoked using `zeromq` sockets.
It's the core of the noPerfection.

Assume all following functions imports the `noPerfection/service`:

```go
import "github.com/noPerfection/service"
```

### Declaring a service

- `app, err := service.New()` creates a new instance of the Independent service.
- `proxy, err := service.NewProxy()` creates a new instance of the Proxy service.
- `ext, err := service.NewExtension()` creates a new instance of the extension service.

### Service lifecycle

Services to start listening for the services can be controlled using the `Start/Stop` methods.

```go
app.Start()
app.Stop()
app.Start()
```

Second method to stop or start method is to use the service's manager by sending StartService and StopService commands.

The start/stop will stop and start all service methods including the manager. Where is the manager will stop the handler itself, but service will remain available.

---
#### Watch

```go
app.Watch()
```
After the app.Start() will block until a service is not stoped or exited.