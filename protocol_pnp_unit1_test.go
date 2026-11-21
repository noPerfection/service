package service

/*
PnP protocol unit 1 — IPC instead of TCP.

The independent, proxy, and extension use IPC endpoints. Starting the independent
launches the proxy and extension. Handshake restarts a killed proxy. Stopping the
proxy through the independent manager only pauses its main handler. A TCP topology
can be switched onto IPC with the ipc-handlers flag; the endpoints stay TCP and
only the independent is started the second time.

Run:
go test -count=1 -run TestProtocolPnPUnit1 -v .
*/

import (
	"fmt"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/handlers"
	"github.com/noPerfection/service/manager"
	topologyConfig "github.com/noPerfection/topology/config"
	"github.com/stretchr/testify/require"
)

func TestProtocolPnPUnit1(t *testing.T) {
	if *protocolPnPRole != "" {
		runProtocolPnPChild(t)
		return
	}

	t.Run("step_1_ipc_launches_proxy", func(t *testing.T) {
		fx := newProtocolIPCFixture(t)
		requireProtocolStart(t, fx.ind, fx.configPath)
		protocolRequireHello(t, fx.proxyMain, "from-proxy")
	})

	t.Run("step_2_restart_killed_proxy_then_stop_tree", func(t *testing.T) {
		fx := newProtocolIPCFixture(t)
		requireProtocolStart(t, fx.ind, fx.configPath)
		protocolPrepareCaller(t, fx.ind, fx.indMain, fx.callerSec)
		protocolRequireHelloSecure(t, fx.indMain, fx.callerSec, "from-service")
		protocolRequireHello(t, fx.proxyMain, "from-proxy")

		proxyPID := protocolRequirePID(t, fx.configPath, "proxy")
		extPID := protocolRequirePID(t, fx.configPath, "extension")
		protocolKillPID(proxyPID)

		protocolRequireHelloSecure(t, fx.indMain, fx.callerSec, "from-service")
		protocolRequireHello(t, fx.proxyMain, "from-proxy")
		require.NotEqual(t, proxyPID, protocolRequirePID(t, fx.configPath, "proxy"))
		require.False(t, protocolProcessGone(extPID), "extension should stay up while the proxy restarts")

		require.NoError(t, fx.ind.Stop())
		protocolRequireGone(t, proxyPID)
		protocolRequireGone(t, protocolRequirePID(t, fx.configPath, "proxy"))
		protocolRequireGone(t, extPID)
	})

	t.Run("step_3_stop_handler_does_not_restart", func(t *testing.T) {
		fx := newProtocolIPCFixture(t)
		requireProtocolStart(t, fx.ind, fx.configPath)
		protocolPrepareCaller(t, fx.ind, fx.indMain, fx.callerSec)
		protocolRequireHello(t, fx.proxyMain, "from-proxy")

		protocolRequireManager(t, fx.indMgr, fx.ind.manager.PublicKey(), fx.callerSec, manager.StopService, fx.names.proxy)
		time.Sleep(protocolPnPHandshake * 3)
		protocolRequireTimeout(t, fx.proxyMain)

		protocolManagerRequest(t, fx.indMgr, fx.ind.manager.PublicKey(), fx.callerSec, manager.StartService, fx.names.proxy)
		time.Sleep(1200 * time.Millisecond)
		protocolRequireHello(t, fx.proxyMain, "from-proxy")
	})

	t.Run("step_4_tcp_then_ipc_handlers_flag", func(t *testing.T) {
		fx := newProtocolTCPFixture(t)
		require.NoError(t, fx.proxy.Start())
		require.NoError(t, fx.ext.Start())
		require.NoError(t, fx.ind.Start())
		protocolRequireHello(t, fx.proxyMain, "from-proxy")

		require.NoError(t, fx.ind.Stop())
		require.NoError(t, fx.proxy.Stop())
		require.NoError(t, fx.ext.Stop())
		time.Sleep(300 * time.Millisecond)

		protocolSetTransportFlag(t, fx.names.proxy, topologyConfig.IpcHandlersParameter, protocolChildCommand("proxy", fx.configPath, fx.names.proxy))
		protocolSetTransportFlag(t, fx.names.extension, topologyConfig.IpcHandlersParameter, protocolChildCommand("extension", fx.configPath, fx.names.extension))
		requireProtocolStart(t, fx.ind, fx.configPath)
		protocolRequireHello(t, fx.proxyMain, "from-proxy")
	})
}

type protocolIPCFixture struct {
	ind        *Independent
	configPath string
	names      protocolPnPNames
	indMain    message.Endpoint
	indMgr     message.Endpoint
	proxyMain  message.Endpoint
	proxyMgr   message.Endpoint
	extMain    message.Endpoint
	extMgr     message.Endpoint
	callerSec  string
}

func newProtocolIPCFixture(t *testing.T) *protocolIPCFixture {
	t.Helper()
	closeTopologyHandler(t)
	requireIsolatedTopologyHandler(t)

	names := protocolNewNames()
	configPath := testConfigPath(t)
	moduleURL := lifecycleHostModuleURL(t)
	callerPub, callerSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	fx := &protocolIPCFixture{
		configPath: configPath,
		names:      names,
		indMain:    protocolShortEndpoint("ipc"),
		indMgr:     protocolShortEndpoint("ipc"),
		proxyMain:  protocolShortEndpoint("ipc"),
		proxyMgr:   protocolShortEndpoint("ipc"),
		extMain:    protocolShortEndpoint("ipc"),
		extMgr:     protocolShortEndpoint("ipc"),
		callerSec:  callerSec,
	}
	ind, err := New(names.independent)
	require.NoError(t, err)
	requireTopologyFilepath(t, ind, configPath)
	setIndependentMushroomURL(t, ind, configPath)
	fx.ind = ind

	require.NoError(t, ind.SetServiceConfig(protocolBaseConfig(
		ProxyType, names.proxy, moduleURL, protocolChildCommand("proxy", configPath, names.proxy), fx.proxyMain, fx.proxyMgr, "",
	), names.proxy))
	require.NoError(t, ind.SetServiceConfig(protocolBaseConfig(
		ExtensionType, names.extension, moduleURL, protocolChildCommand("extension", configPath, names.extension), fx.extMain, fx.extMgr, "",
	), names.extension))
	require.NoError(t, ind.SetServiceConfig(protocolWithCommandDeps(protocolBaseConfig(
		IndependentType, names.independent, moduleURL, "/bin/true", fx.indMain, fx.indMgr, callerPub,
	), names.proxy, names.extension)))
	require.NoError(t, ind.Route(pnpCmdHello, func(req message.RequestInterface) message.ReplyInterface {
		return req.Ok(datatype.New().Set("message", "from-service"))
	}, DefaultHandlerCategory))
	ind.SetHandshakeInterval(protocolPnPHandshake)
	ind.SetHandshakeRequestTimeout(time.Second)

	t.Cleanup(func() {
		protocolStopChildren(configPath)
		_ = ind.Stop()
		for _, ep := range []message.Endpoint{fx.indMain, fx.indMgr, fx.proxyMain, fx.proxyMgr, fx.extMain, fx.extMgr} {
			protocolRemoveSocket(ep)
		}
		closeTopologyHandler(t)
	})
	return fx
}

type protocolTCPFixture struct {
	ind        *Independent
	proxy      *Proxy
	ext        *Extension
	configPath string
	names      protocolPnPNames
	proxyMain  message.Endpoint
}

func newProtocolTCPFixture(t *testing.T) *protocolTCPFixture {
	t.Helper()
	closeTopologyHandler(t)
	requireIsolatedTopologyHandler(t)

	names := protocolNewNames()
	configPath := testConfigPath(t)
	moduleURL := lifecycleHostModuleURL(t)
	fx := &protocolTCPFixture{
		configPath: configPath,
		names:      names,
		proxyMain:  protocolEndpoint(t, "proxy-main", "tcp"),
	}
	proxyMgr := protocolEndpoint(t, "proxy-mgr", "tcp")
	extMain := protocolEndpoint(t, "ext-main", "tcp")
	extMgr := protocolEndpoint(t, "ext-mgr", "tcp")
	indMain := protocolEndpoint(t, "ind-main", "tcp")
	indMgr := protocolEndpoint(t, "ind-mgr", "tcp")

	proxy, err := NewProxy(names.proxy)
	require.NoError(t, err)
	requireTopologyFilepath(t, proxy, configPath)
	setProxyMushroomURL(t, proxy, configPath)
	require.NoError(t, proxy.SetServiceConfig(protocolBaseConfig(ProxyType, names.proxy, moduleURL, "", fx.proxyMain, proxyMgr, "")))
	require.NoError(t, proxy.Route(pnpCmdHello, func(req handlers.ProxyRequest) handlers.ProxyReply {
		return handlers.ProxyReply{Reply: *req.Ok(datatype.New().Set("message", "from-proxy")).(*message.Reply)}
	}, DefaultHandlerCategory))

	ext, err := NewExt(names.extension)
	require.NoError(t, err)
	requireTopologyFilepath(t, ext, configPath)
	extPnPSetExtensionMushroomURL(t, ext, configPath)
	require.NoError(t, ext.SetServiceConfig(protocolBaseConfig(ExtensionType, names.extension, moduleURL, "", extMain, extMgr, "")))
	require.NoError(t, ext.Route(pnpCmdHello, func(req message.RequestInterface) message.ReplyInterface {
		return req.Ok(datatype.New().Set("message", "from-extension"))
	}, DefaultHandlerCategory))

	ind, err := New(names.independent)
	require.NoError(t, err)
	requireTopologyFilepath(t, ind, configPath)
	setIndependentMushroomURL(t, ind, configPath)
	require.NoError(t, ind.SetServiceConfig(protocolBaseConfig(IndependentType, names.independent, moduleURL, "", indMain, indMgr, "")))
	require.NoError(t, ind.SetCommandDeps(Dependency{
		Name:       pnpCmdHello,
		Proxies:    []string{protocolServiceLink(names.proxy)},
		Extensions: []string{protocolServiceLink(names.extension)},
	}))
	require.NoError(t, ind.Route(pnpCmdHello, func(req message.RequestInterface) message.ReplyInterface {
		return req.Ok(datatype.New().Set("message", "from-service"))
	}, DefaultHandlerCategory))
	ind.SetHandshakeInterval(protocolPnPHandshake)
	ind.SetHandshakeRequestTimeout(time.Second)

	fx.ind = ind
	fx.proxy = proxy
	fx.ext = ext
	t.Cleanup(func() {
		protocolStopChildren(configPath)
		_ = ind.Stop()
		_ = proxy.Stop()
		_ = ext.Stop()
		closeTopologyHandler(t)
	})
	return fx
}

func requireProtocolStart(t *testing.T, ind *Independent, configPath string) {
	t.Helper()
	if err := ind.Start(); err != nil {
		t.Fatalf("independent start: %v\nproxy: %s\nextension: %s", err, protocolReadChildError(configPath, "proxy"), protocolReadChildError(configPath, "extension"))
	}
}

func protocolRequirePID(t *testing.T, configPath, role string) int {
	t.Helper()
	path := protocolChildFile(configPath, role, "pid")
	require.NoError(t, protocolWaitFile(path, 20*time.Second))
	pid, err := protocolReadPID(path)
	require.NoError(t, err)
	require.NotZero(t, pid)
	return pid
}

func protocolRequireGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if protocolProcessGone(pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	require.True(t, protocolProcessGone(pid), "pid %d still running", pid)
}

func protocolStopChildren(configPath string) {
	for _, role := range []string{"proxy", "extension"} {
		pid, err := protocolReadPID(protocolChildFile(configPath, role, "pid"))
		if err == nil {
			protocolKillPID(pid)
		}
	}
}

func protocolRequireManager(t *testing.T, endpoint message.Endpoint, serverPub, clientSec, command, serviceName string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	var last error
	for {
		err := protocolManagerTry(t, endpoint, serverPub, clientSec, command, serviceName)
		if err == nil {
			return
		}
		last = err
		if time.Now().After(deadline) {
			require.NoError(t, last)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func protocolManagerTry(t *testing.T, endpoint message.Endpoint, serverPub, clientSec, command, serviceName string) error {
	t.Helper()
	client := pnpHostManagerClient(t, endpoint, serverPub, clientSec, protocolManagerHMAC, command)
	defer client.Close()
	reply, err := client.Request(&message.Request{
		Command:    command,
		Parameters: datatype.New().Set("service", serviceName),
	})
	if err != nil {
		return err
	}
	if !reply.IsOK() {
		return fmt.Errorf("%s", reply.ErrorMessage())
	}
	return nil
}
