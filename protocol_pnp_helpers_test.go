package service

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	protocolClient "github.com/noPerfection/protocol/client"
	protocolHandler "github.com/noPerfection/protocol/handler"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/handlers"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/zap"
	"github.com/noPerfection/topology"
	topologyConfig "github.com/noPerfection/topology/config"
	"github.com/stretchr/testify/require"
)

const (
	protocolHelloHMAC   = "protocol-pnp-hello"
	protocolManagerHMAC = "protocol-pnp-manager"
)

// Flags read by an IPC child re-exec of this test binary.
// Topology appends --id when it runs StartCommand.
var (
	protocolPnPRole    = flag.String("protocol-role", "", "internal protocol pnp child role")
	protocolPnPConfig  = flag.String("protocol-config", "", "internal protocol pnp topology file")
	protocolPnPService = flag.String("protocol-service", "", "internal protocol pnp service name")
	protocolPnPID      = flag.String("id", "", "topology process id")
)

const protocolPnPHandshake = 200 * time.Millisecond

func protocolShortEndpoint(protocol string) message.Endpoint {
	id := fmt.Sprintf("pnp%d", testEndpointSeq.Add(1))
	switch protocol {
	case "ipc":
		return message.NewEndpoint("tmp/"+id, 0)
	case "inproc":
		return message.NewEndpoint(id, 0)
	case "tcp":
		listenerPort := 8000 + testEndpointSeq.Add(1)
		return message.NewEndpoint("localhost", listenerPort)
	default:
		return message.NewEndpoint(id, 0)
	}
}

func protocolChildCommand(role, configPath, serviceName string) string {
	return fmt.Sprintf("%s -test.run=^TestProtocolPnPUnit1$ -test.count=1 -test.timeout=120s -protocol-role=%s -protocol-config=%s -protocol-service=%s",
		os.Args[0], role, configPath, serviceName)
}

func protocolChildFile(configPath, role, kind string) string {
	return filepath.Join(filepath.Dir(configPath), role+"."+kind)
}

func protocolWriteChildError(configPath, role, msg string) {
	_ = os.WriteFile(protocolChildFile(configPath, role, "err"), []byte(msg), 0o644)
}

func protocolReadChildError(configPath, role string) string {
	b, err := os.ReadFile(protocolChildFile(configPath, role, "err"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func protocolWaitFile(path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for %s", path)
}

func protocolReadPID(path string) (int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}

func protocolProcessGone(pid int) bool {
	if pid <= 0 {
		return true
	}
	err := syscall.Kill(pid, 0)
	return err != nil
}

func protocolKillPID(pid int) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

func protocolSocketPath(endpoint message.Endpoint) string {
	if !endpoint.IsIpc() {
		return ""
	}
	return "/" + endpoint.Id
}

func protocolRemoveSocket(endpoint message.Endpoint) {
	if path := protocolSocketPath(endpoint); path != "" {
		_ = os.Remove(path)
	}
}

func protocolHello(t *testing.T, endpoint message.Endpoint, timeout time.Duration) (string, error) {
	t.Helper()
	client := pnpProxyClient(t, endpoint, timeout)
	defer client.Close()
	reply, err := pnpRequest(t, client, pnpCmdHello)
	if err != nil {
		return "", err
	}
	if !reply.IsOK() {
		return "", fmt.Errorf("%s", reply.ErrorMessage())
	}
	msg, err := reply.ReplyParameters().StringValue("message")
	if err != nil {
		return "", err
	}
	return msg, nil
}

func protocolRequireHello(t *testing.T, endpoint message.Endpoint, want string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	var last error
	for {
		msg, err := protocolHello(t, endpoint, 400*time.Millisecond)
		if err == nil {
			require.Equal(t, want, msg)
			return
		}
		last = err
		if time.Now().After(deadline) {
			require.NoError(t, last)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// protocolPrepareCaller lets the fixture's curve key call the independent's hello
// route and its manager start/stop commands after handshake secures them.
func protocolPrepareCaller(t *testing.T, ind *Independent, main message.Endpoint, callerSec string) {
	t.Helper()
	callerPub, err := message.DerivePublicKey(callerSec)
	require.NoError(t, err)
	zap.AuthCurveAdd("*", callerPub)

	control := protocolControl(t, main)
	defer control.Close()
	require.NoError(t, control.RequireWhitelist(pnpCmdHello, protocolHelloHMAC))
	require.NoError(t, ind.manager.Whitelist(manager.StopService, protocolManagerHMAC))
	require.NoError(t, ind.manager.Whitelist(manager.StartService, protocolManagerHMAC))
}

func protocolRequireHelloSecure(t *testing.T, endpoint message.Endpoint, callerSec, want string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	var last error
	for {
		msg, err := protocolHelloSecure(t, endpoint, callerSec)
		if err == nil {
			require.Equal(t, want, msg)
			return
		}
		last = err
		if time.Now().After(deadline) {
			require.NoError(t, last)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func protocolHelloSecure(t *testing.T, endpoint message.Endpoint, callerSec string) (string, error) {
	t.Helper()
	control := protocolControl(t, endpoint)
	serverPub, err := control.RequireSecure()
	control.Close()
	if err != nil {
		return "", err
	}
	client := pnpProxyClient(t, endpoint, 400*time.Millisecond)
	defer client.Close()
	client.Allow(serverPub)
	client.Secure(callerSec)
	if err := client.Whitelist(pnpCmdHello, protocolHelloHMAC); err != nil {
		return "", err
	}
	reply, err := pnpRequest(t, client, pnpCmdHello)
	if err != nil {
		return "", err
	}
	if !reply.IsOK() {
		return "", fmt.Errorf("%s", reply.ErrorMessage())
	}
	return reply.ReplyParameters().StringValue("message")
}

func protocolControl(t *testing.T, endpoint message.Endpoint) *protocolClient.Control {
	t.Helper()
	controlEP := protocolHandler.NewInternalControlEndpoint(endpoint)
	control, err := protocolClient.NewControl(controlEP.Id, controlEP.Port)
	require.NoError(t, err)
	control.Timeout(time.Second)
	control.Attempt(1)
	return control
}

func protocolRequireTimeout(t *testing.T, endpoint message.Endpoint) {
	t.Helper()
	_, err := protocolHello(t, endpoint, 300*time.Millisecond)
	requirePnPRequestTimeout(t, err)
}

type protocolPnPNames struct {
	independent string
	proxy       string
	extension   string
}

func protocolNewNames() protocolPnPNames {
	n := testEndpointSeq.Add(1)
	return protocolPnPNames{
		independent: fmt.Sprintf("ind%d", n),
		proxy:       fmt.Sprintf("proxy%d", n),
		extension:   fmt.Sprintf("ext%d", n),
	}
}

func protocolServiceLink(name string) string {
	return fmt.Sprintf("pkg:$?var=services[name:%s]", name)
}

func protocolBaseConfig(kind topologyConfig.Type, name, moduleURL, startCommand string, mainEP, mgrEP message.Endpoint, callerPub string) Config {
	params := datatype.New()
	if callerPub != "" && kind == IndependentType {
		params.Set("allowed", map[string]any{
			ServiceManagerCategory: map[string]any{
				protocolServiceLink("protocol-client"): callerPub,
			},
		})
	}
	cfg := Config{
		Type:         kind,
		Name:         name,
		ModuleUrl:    moduleURL,
		StartCommand: startCommand,
		Parameters:   params,
		Handlers: []Handler{
			IndependentHandler{
				Type:     SyncReplierType,
				Category: DefaultHandlerCategory,
				Endpoint: mainEP,
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: mgrEP,
			},
		},
	}
	if kind == ProxyType {
		cfg.Handlers[0] = ProxyHandler{
			IndependentHandler: IndependentHandler{
				Type:     SyncReplierType,
				Category: DefaultHandlerCategory,
				Endpoint: mainEP,
			},
		}
	}
	if kind == ExtensionType {
		cfg.Handlers[0] = ExtensionHandler{
			IndependentHandler: IndependentHandler{
				Type:     SyncReplierType,
				Category: DefaultHandlerCategory,
				Endpoint: mainEP,
			},
		}
	}
	return cfg
}

func protocolWithCommandDeps(cfg Config, proxyName, extName string) Config {
	main := cfg.Handlers[0].(IndependentHandler)
	main.CommandDeps = []Dependency{{
		Name:       pnpCmdHello,
		Proxies:    []string{protocolServiceLink(proxyName)},
		Extensions: []string{protocolServiceLink(extName)},
	}}
	cfg.Handlers[0] = main
	return cfg
}

func protocolMarkTransport(cfg Config, parameter string) Config {
	if cfg.Parameters == nil {
		cfg.Parameters = datatype.New()
	}
	cfg.Parameters.Set(parameter, []string{DefaultHandlerCategory})
	return cfg
}

func runProtocolPnPChild(t *testing.T) {
	role := *protocolPnPRole
	configPath := *protocolPnPConfig
	name := *protocolPnPService
	if configPath == "" || name == "" {
		t.Fatal("protocol child missing config or service")
	}
	pidPath := protocolChildFile(configPath, role, "pid")
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		protocolWriteChildError(configPath, role, err.Error())
		t.Fatal(err)
	}

	fail := func(err error) {
		protocolWriteChildError(configPath, role, err.Error())
		t.Fatal(err)
	}

	switch role {
	case "proxy":
		proxy, err := NewProxy(name)
		if err != nil {
			fail(err)
		}
		requireTopologyFilepath(t, proxy, configPath)
		if err := proxy.Route(pnpCmdHello, func(req handlers.ProxyRequest) handlers.ProxyReply {
			return handlers.ProxyReply{Reply: *req.Ok(datatype.New().Set("message", "from-proxy")).(*message.Reply)}
		}, DefaultHandlerCategory); err != nil {
			fail(err)
		}
		proxy.SetHandshakeInterval(protocolPnPHandshake)
		if err := proxy.Start(); err != nil {
			fail(err)
		}
		_ = os.WriteFile(protocolChildFile(configPath, role, "ready"), []byte("ok"), 0o644)
		proxy.Wait()
	case "extension":
		ext, err := NewExt(name)
		if err != nil {
			fail(err)
		}
		requireTopologyFilepath(t, ext, configPath)
		if err := ext.Route(pnpCmdHello, func(req message.RequestInterface) message.ReplyInterface {
			return req.Ok(datatype.New().Set("message", "from-extension"))
		}, DefaultHandlerCategory); err != nil {
			fail(err)
		}
		ext.SetHandshakeInterval(protocolPnPHandshake)
		if err := ext.Start(); err != nil {
			fail(err)
		}
		_ = os.WriteFile(protocolChildFile(configPath, role, "ready"), []byte("ok"), 0o644)
		ext.Wait()
	default:
		fail(fmt.Errorf("unknown protocol role %q", role))
	}
}

func protocolManagerRequest(t *testing.T, endpoint message.Endpoint, serverPub, clientSec, command, serviceName string) {
	t.Helper()
	client := pnpHostManagerClient(t, endpoint, serverPub, clientSec, protocolManagerHMAC, command)
	defer client.Close()
	reply, err := client.Request(&message.Request{
		Command:    command,
		Parameters: datatype.New().Set("service", serviceName),
	})
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())
}

func protocolSetTransportFlag(t *testing.T, name, parameter, startCommand string) {
	t.Helper()
	client, err := topology.NewClient()
	require.NoError(t, err)
	defer client.Close()
	record, err := client.Service(name)
	require.NoError(t, err)
	if startCommand != "" {
		record.StartCommand = startCommand
	}
	if record.Parameters == nil {
		record.Parameters = datatype.New()
	}
	record.Parameters.Set(parameter, []string{DefaultHandlerCategory})
	require.NoError(t, client.SetService(record))
}
