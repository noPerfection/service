package service

/*
PnP sockets unit 1 — sockets still open after one service has started.

One independent, one proxy, and one extension, each in its own process.
No command dependencies, so nothing is spawned beside that service.
The public handler is the default async replier (ROUTER) on a free TCP port.
The manager stays on inproc, which is the default transport for all three.

The child process traces zmq_socket, zmq_bind, zmq_connect, and zmq_close.
The parent checks the sockets that are still open once Start has returned.
Short-lived probes (topology IsRunning, npac already-running) are closed
before that and are not part of the steady set.

Independent and extension keep 27 sockets. A proxy keeps 35: the same set,
plus the inproc setup bus, without the manager's client to the main control.

Run:
go test -count=1 -run TestSocketsPnPUnit1 -v .
*/

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const socketsTracerSource = `
#define _GNU_SOURCE
#include <dlfcn.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

typedef void *(*socket_fn)(void *, int);
typedef int (*close_fn)(void *);
typedef int (*bind_fn)(void *, const char *);
typedef int (*connect_fn)(void *, const char *);

#define SOCKETS_MAX 512

struct traced_socket {
	void *ptr;
	int type;
	int live;
	int seq;
	char bind_url[256];
	char connect_url[256];
};

static struct traced_socket traced[SOCKETS_MAX];
static int traced_count;
static int traced_seq;
static pthread_mutex_t traced_mu = PTHREAD_MUTEX_INITIALIZER;

static const char *socket_type_name(int type) {
	switch (type) {
	case 0: return "PAIR";
	case 1: return "PUB";
	case 2: return "SUB";
	case 3: return "REQ";
	case 4: return "REP";
	case 5: return "DEALER";
	case 6: return "ROUTER";
	case 7: return "PULL";
	case 8: return "PUSH";
	default: return "OTHER";
	}
}

static struct traced_socket *find_socket(void *ptr) {
	for (int i = 0; i < traced_count; i++) {
		if (traced[i].ptr == ptr) {
			return &traced[i];
		}
	}
	return NULL;
}

static void remember(struct traced_socket *sock, char *dest, const char *url) {
	if (url == NULL) {
		return;
	}
	snprintf(dest, 256, "%s", url);
	(void)sock;
}

void *zmq_socket(void *ctx, int type) {
	static socket_fn real_socket;
	if (real_socket == NULL) {
		real_socket = (socket_fn)dlsym(RTLD_NEXT, "zmq_socket");
	}
	void *ptr = real_socket(ctx, type);
	if (ptr == NULL) {
		return NULL;
	}
	pthread_mutex_lock(&traced_mu);
	struct traced_socket *sock = find_socket(ptr);
	if (sock == NULL) {
		if (traced_count < SOCKETS_MAX) {
			sock = &traced[traced_count++];
		}
	}
	if (sock != NULL) {
		memset(sock, 0, sizeof(*sock));
		sock->ptr = ptr;
		sock->type = type;
		sock->live = 1;
		sock->seq = ++traced_seq;
	}
	pthread_mutex_unlock(&traced_mu);
	return ptr;
}

int zmq_close(void *ptr) {
	static close_fn real_close;
	if (real_close == NULL) {
		real_close = (close_fn)dlsym(RTLD_NEXT, "zmq_close");
	}
	pthread_mutex_lock(&traced_mu);
	struct traced_socket *sock = find_socket(ptr);
	if (sock != NULL) {
		sock->live = 0;
	}
	pthread_mutex_unlock(&traced_mu);
	return real_close(ptr);
}

int zmq_bind(void *ptr, const char *url) {
	static bind_fn real_bind;
	if (real_bind == NULL) {
		real_bind = (bind_fn)dlsym(RTLD_NEXT, "zmq_bind");
	}
	int rc = real_bind(ptr, url);
	if (rc == 0) {
		pthread_mutex_lock(&traced_mu);
		struct traced_socket *sock = find_socket(ptr);
		if (sock != NULL) {
			remember(sock, sock->bind_url, url);
		}
		pthread_mutex_unlock(&traced_mu);
	}
	return rc;
}

int zmq_connect(void *ptr, const char *url) {
	static connect_fn real_connect;
	if (real_connect == NULL) {
		real_connect = (connect_fn)dlsym(RTLD_NEXT, "zmq_connect");
	}
	int rc = real_connect(ptr, url);
	if (rc == 0) {
		pthread_mutex_lock(&traced_mu);
		struct traced_socket *sock = find_socket(ptr);
		if (sock != NULL) {
			remember(sock, sock->connect_url, url);
		}
		pthread_mutex_unlock(&traced_mu);
	}
	return rc;
}

static int zmqtrace_dump(void) {
	const char *path = getenv("SOCKETS_PNP_DUMP");
	if (path == NULL || path[0] == '\0') {
		return -1;
	}
	char tmp[512];
	snprintf(tmp, sizeof tmp, "%s.tmp", path);
	FILE *out = fopen(tmp, "w");
	if (out == NULL) {
		return -1;
	}
	pthread_mutex_lock(&traced_mu);
	int live = 0;
	for (int i = 0; i < traced_count; i++) {
		if (!traced[i].live) {
			continue;
		}
		live++;
		fprintf(out, "%d\t%s\t%s\t%s\n",
			traced[i].seq,
			socket_type_name(traced[i].type),
			traced[i].bind_url,
			traced[i].connect_url);
	}
	pthread_mutex_unlock(&traced_mu);
	if (fclose(out) != 0) {
		return -1;
	}
	if (rename(tmp, path) != 0) {
		return -1;
	}
	return live;
}

static void *watch_dump(void *unused) {
	(void)unused;
	const char *flag = getenv("SOCKETS_PNP_FLAG");
	if (flag == NULL) {
		return NULL;
	}
	for (;;) {
		if (access(flag, F_OK) == 0) {
			zmqtrace_dump();
			return NULL;
		}
		usleep(20000);
	}
}

__attribute__((constructor)) static void zmqtrace_init(void) {
	pthread_t thread;
	if (pthread_create(&thread, NULL, watch_dump, NULL) == 0) {
		pthread_detach(thread);
	}
}
`

type tracedSocket struct {
	seq     int
	typ     string
	bind    string
	connect string
	role    string
}

func TestSocketsPnPUnit1(t *testing.T) {
	if role := os.Getenv("SOCKETS_PNP_CHILD"); role != "" {
		startSocketsService(t, role)
		// Handler threads create their wake pipe just after Start returns.
		time.Sleep(400 * time.Millisecond)
		flag := os.Getenv("SOCKETS_PNP_FLAG")
		dump := os.Getenv("SOCKETS_PNP_DUMP")
		require.NoError(t, os.WriteFile(flag, []byte("1"), 0o644))
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if info, err := os.Stat(dump); err == nil && info.Size() > 0 {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("zmq socket tracer did not write a dump; LD_PRELOAD was not applied")
	}

	t.Log("=== PnP sockets unit 1: one independent, one proxy, one extension ===")
	t.Log("Each service is a fresh process with one main handler and its manager. No dependencies.")

	tracer := compileSocketsTracer(t)
	for _, role := range []string{"independent", "proxy", "extension"} {
		t.Run(role, func(t *testing.T) {
			sockets := launchSocketsService(t, tracer, role)
			logSocketInventory(t, role, sockets)
			require.Equal(t, expectedSocketRoles(role), countSocketRoles(sockets))
		})
	}
}

func compileSocketsTracer(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	source := filepath.Join(dir, "zmqtrace.c")
	binary := filepath.Join(dir, "zmqtrace.so")
	require.NoError(t, os.WriteFile(source, []byte(socketsTracerSource), 0o644))
	cmd := exec.Command("gcc", "-shared", "-fPIC", "-O2", "-o", binary, source, "-ldl", "-pthread")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "gcc zmq tracer: %s", out)
	return binary
}

func launchSocketsService(t *testing.T, tracer, role string) []tracedSocket {
	t.Helper()
	dir := t.TempDir()
	dump := filepath.Join(dir, role+".sockets")
	flag := filepath.Join(dir, role+".flag")
	cmd := exec.Command(os.Args[0], "-test.run=^TestSocketsPnPUnit1$", "-test.count=1", "-test.timeout=60s")
	cmd.Env = append(os.Environ(),
		"SOCKETS_PNP_CHILD="+role,
		"SOCKETS_PNP_DUMP="+dump,
		"SOCKETS_PNP_FLAG="+flag,
		"LD_PRELOAD="+tracer,
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "start %s:\n%s", role, out)

	raw, err := os.ReadFile(dump)
	require.NoError(t, err)
	sockets, err := classifySockets(string(raw))
	require.NoError(t, err, "raw sockets:\n%s", raw)
	return sockets
}

func startSocketsService(t *testing.T, role string) {
	t.Helper()
	name := testEndpointID(t, "sockets-"+role)
	mainEndpoint := protocolEndpoint(t, "sockets-main", "tcp")
	managerEndpoint := protocolEndpoint(t, "sockets-manager", "inproc")
	configPath := testConfigPath(t)
	moduleURL := lifecycleHostModuleURL(t)

	switch role {
	case "independent":
		app, err := New(name)
		require.NoError(t, err)
		requireTopologyFilepath(t, app, configPath)
		require.NoError(t, app.SetServiceConfig(Config{
			Type:      IndependentType,
			Name:      name,
			ModuleUrl: moduleURL,
			Handlers: []Handler{
				IndependentHandler{
					Type:     ReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: mainEndpoint,
				},
				IndependentHandler{
					Type:     ReplierType,
					Category: ServiceManagerCategory,
					Endpoint: managerEndpoint,
				},
			},
		}))
		require.NoError(t, app.Route("hello", lifecycleHelloHandler, DefaultHandlerCategory))
		require.NoError(t, app.Start())
	case "proxy":
		app, err := NewProxy(name)
		require.NoError(t, err)
		requireTopologyFilepath(t, app, configPath)
		require.NoError(t, app.SetServiceConfig(Config{
			Type:      ProxyType,
			Name:      name,
			ModuleUrl: moduleURL,
			Handlers: []Handler{
				ProxyHandler{
					IndependentHandler: IndependentHandler{
						Type:     ReplierType,
						Category: DefaultHandlerCategory,
						Endpoint: mainEndpoint,
					},
					Routes: []string{"hello"},
				},
				IndependentHandler{
					Type:     ReplierType,
					Category: ServiceManagerCategory,
					Endpoint: managerEndpoint,
				},
			},
		}))
		require.NoError(t, app.Route("hello", pnpHelloWorldHandler, DefaultHandlerCategory))
		require.NoError(t, app.Start())
	case "extension":
		app, err := NewExt(name)
		require.NoError(t, err)
		requireTopologyFilepath(t, app, configPath)
		require.NoError(t, app.SetServiceConfig(Config{
			Type:      ExtensionType,
			Name:      name,
			ModuleUrl: moduleURL,
			Handlers: []Handler{
				ExtensionHandler{
					IndependentHandler: IndependentHandler{
						Type:     ReplierType,
						Category: DefaultHandlerCategory,
						Endpoint: mainEndpoint,
					},
				},
				IndependentHandler{
					Type:     ReplierType,
					Category: ServiceManagerCategory,
					Endpoint: managerEndpoint,
				},
			},
		}))
		require.NoError(t, app.Route("hello", lifecycleHelloHandler, DefaultHandlerCategory))
		require.NoError(t, app.Start())
	default:
		t.Fatalf("unknown sockets role %q", role)
	}
}

func classifySockets(raw string) ([]tracedSocket, error) {
	var sockets []tracedSocket
	var mainPort string
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 4 {
			return nil, fmt.Errorf("socket line %q", line)
		}
		seq, err := strconv.Atoi(fields[0])
		if err != nil {
			return nil, fmt.Errorf("socket seq %q", fields[0])
		}
		socket := tracedSocket{seq: seq, typ: fields[1], bind: fields[2], connect: fields[3]}
		if socket.typ == "ROUTER" && strings.HasPrefix(socket.bind, "tcp://*:") {
			mainPort = strings.TrimPrefix(socket.bind, "tcp://*:")
		}
		sockets = append(sockets, socket)
	}
	if mainPort == "" {
		return nil, fmt.Errorf("no TCP main handler in:\n%s", raw)
	}

	for i := range sockets {
		role, err := socketRole(sockets[i], mainPort)
		if err != nil {
			return nil, err
		}
		sockets[i].role = role
	}
	sort.Slice(sockets, func(i, j int) bool {
		if sockets[i].role != sockets[j].role {
			return sockets[i].role < sockets[j].role
		}
		return sockets[i].seq < sockets[j].seq
	})
	return sockets, nil
}

func socketRole(socket tracedSocket, mainPort string) (string, error) {
	endpoint := socket.bind
	if endpoint == "" {
		endpoint = socket.connect
	}
	switch {
	case socket.typ == "REP" && socket.bind == "inproc://npac":
		return "npac-registry", nil
	case socket.typ == "REP" && socket.bind == "inproc://zeromq.zap.01":
		return "zap-authenticator", nil
	case socket.typ == "REQ" && socket.connect == "inproc://zeromq.zap.01":
		return "zap-quit-client", nil
	case socket.typ == "ROUTER" && socket.bind == "inproc://service_topology":
		return "topology-handler", nil
	case socket.typ == "ROUTER" && socket.bind == "inproc://service_topology0_control":
		return "topology-control", nil
	case socket.typ == "PULL" && strings.HasPrefix(socket.bind, "inproc://handler-wake-"):
		return "wake-pull", nil
	case socket.typ == "PUSH" && strings.HasPrefix(socket.connect, "inproc://handler-wake-"):
		return "wake-push", nil
	case socket.typ == "DEALER" && socket.connect == "inproc://service_topology":
		return "topology-client", nil
	case socket.typ == "PAIR" && strings.HasPrefix(socket.connect, "inproc://client-monitor-"):
		return "debug-monitor", nil
	case socket.typ == "ROUTER" && socket.bind == "tcp://*:"+mainPort:
		return "main-handler", nil
	case socket.typ == "ROUTER" && socket.bind == "inproc://localhost"+mainPort+"_control":
		return "main-control", nil
	case socket.typ == "REQ" && socket.connect == "inproc://npac":
		return "npac-client", nil
	case socket.typ == "REQ" && socket.connect == "inproc://localhost"+mainPort+"_control":
		return "main-control-client", nil
	case socket.typ == "PAIR" && strings.Contains(socket.bind, "_proxy_setup") && !strings.HasSuffix(socket.bind, "_control"):
		return "proxy-setup", nil
	case socket.typ == "ROUTER" && strings.Contains(socket.bind, "_proxy_setup") && strings.HasSuffix(socket.bind, "_control"):
		return "proxy-setup-control", nil
	case socket.typ == "PAIR" && strings.Contains(socket.connect, "_proxy_setup") && !strings.Contains(socket.connect, "client-monitor"):
		return "proxy-setup-client", nil
	case socket.typ == "ROUTER" && strings.HasPrefix(socket.bind, "inproc://") && !strings.HasSuffix(socket.bind, "_control"):
		return "manager-handler", nil
	case socket.typ == "ROUTER" && strings.HasPrefix(socket.bind, "inproc://") && strings.HasSuffix(socket.bind, "_control"):
		return "manager-control", nil
	default:
		return "", fmt.Errorf("unclassified %s bind=%q connect=%q", socket.typ, socket.bind, socket.connect)
	}
}

func countSocketRoles(sockets []tracedSocket) map[string]int {
	counts := map[string]int{}
	for _, socket := range sockets {
		counts[socket.role]++
	}
	return counts
}

func expectedSocketRoles(role string) map[string]int {
	// Independent and extension: 27 sockets. The proxy adds its setup bus and keeps 35.
	counts := map[string]int{
		"npac-registry":       1,
		"zap-authenticator":   1,
		"zap-quit-client":     1,
		"topology-handler":    1,
		"topology-control":    1,
		"wake-pull":           4,
		"wake-push":           4,
		"topology-client":     2,
		"debug-monitor":       5,
		"main-handler":        1,
		"main-control":        1,
		"main-control-client": 1,
		"manager-handler":     1,
		"manager-control":     1,
		"npac-client":         2,
	}
	if role == "proxy" {
		// Setup bus has its own handler, control, client, npac client, and two wake pipes.
		// Command lookup goes through that bus, so the main-control client is not kept.
		counts["wake-pull"] = 6
		counts["wake-push"] = 6
		counts["debug-monitor"] = 6
		counts["npac-client"] = 3
		delete(counts, "main-control-client")
		counts["proxy-setup"] = 1
		counts["proxy-setup-control"] = 1
		counts["proxy-setup-client"] = 1
	}
	return counts
}

func logSocketInventory(t *testing.T, role string, sockets []tracedSocket) {
	t.Helper()
	t.Logf("%s keeps %d sockets after Start:", role, len(sockets))
	for i, socket := range sockets {
		where := socket.bind
		if where == "" {
			where = socket.connect
		}
		t.Logf("%d. %s %s — %s", i+1, socket.typ, where, socketExplanation(socket.role))
	}
}

func socketExplanation(role string) string {
	switch role {
	case "npac-registry":
		return "npac registry (inproc REP). Handlers register here so a caller can resolve a mushroom URL to a control endpoint and a CURVE key. Only this process can connect."
	case "zap-authenticator":
		return "ZAP authenticator (inproc REP on inproc://zeromq.zap.01). CURVE server sockets in this process ask it whether a client key is allowed."
	case "zap-quit-client":
		return "ZAP quit client (inproc REQ). Left connected so Stop can send QUIT to the authenticator. Same endpoint as the authenticator."
	case "topology-handler":
		return "Topology handler (inproc ROUTER). Serves the topology document: services, handlers, links, snapshot, and reload. Created by the first service that starts in the process."
	case "topology-control":
		return "Topology control (inproc ROUTER). Admin socket for the topology handler: status, start, close, commands, and whitelist."
	case "wake-pull":
		return "Wake pipe, pull side (inproc). A control thread, the topology handler, or the proxy setup bus blocks in poll; this socket receives the byte that interrupts it on close. Not an API."
	case "wake-push":
		return "Wake pipe, push side (inproc). Paired with the pull socket. Close sends one byte here. Not an API."
	case "topology-client":
		return "Topology client (inproc DEALER). One belongs to the service, one to its manager. Both stay connected after Start and keep a debug monitor."
	case "debug-monitor":
		return "Client debug monitor (inproc PAIR). protocol/client attaches one before Connect and reads connect, disconnect, and CURVE handshake events. libzmq also keeps its own PAIR on this name; that side is not opened through zmq_socket, so it is not in this count."
	case "main-handler":
		return "Main handler (TCP ROUTER, bound on every interface as tcp://*:port). Category \"main\". This is the socket other processes can connect to. A fresh service does not put CURVE or a whitelist on it."
	case "main-control":
		return "Main handler control (inproc ROUTER). Admin socket: status, routes, whitelist, CURVE, and request-as-context. Only this process can connect."
	case "main-control-client":
		return "Main control client (inproc REQ). The manager keeps it connected and reads the main handler's commands through it during handshake setup. It has a debug monitor. A proxy asks its setup bus instead, so it does not keep this client."
	case "manager-handler":
		return "Service manager (inproc ROUTER, CURVE server). Start, stop, and probe this service. Whitelist is required on the management commands. inproc is the default, so other processes cannot connect until this endpoint is moved to TCP or IPC."
	case "manager-control":
		return "Manager control (inproc ROUTER). Admin socket for the service manager. Only this process can connect."
	case "npac-client":
		return "npac client (inproc REQ). The handler keeps it to register with npac and to push or pop call context. One per handler that embeds autocontext. Stays connected and keeps a debug monitor."
	case "proxy-setup":
		return "Proxy setup bus (inproc PAIR). Private control bus for set-handler, start, stop, require-secure, and register-outbounds. Not the public API."
	case "proxy-setup-control":
		return "Proxy setup control (inproc ROUTER). Admin socket for the setup bus. Only this process can connect."
	case "proxy-setup-client":
		return "Proxy setup client (inproc PAIR). The proxy manager keeps this connected to the setup bus for the life of the manager. It has a debug monitor."
	default:
		return role
	}
}
