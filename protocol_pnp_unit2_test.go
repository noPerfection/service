package service

/*
PnP protocol unit 2 — inproc instead of IPC and TCP.

Same sequence as protocol unit 1. The inproc topology launches the proxy and
extension when the independent starts. Handshake restarts a stopped proxy.
Stopping the proxy through the independent manager only pauses its main handler.
A TCP topology can be switched onto inproc with the inproc-handlers flag; the
main endpoints stay TCP and only the independent is started the second time.

Run:
go test -count=1 -run TestProtocolPnPUnit2 -v .
*/

import (
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/handlers"
	"github.com/noPerfection/service/manager"
	topologyConfig "github.com/noPerfection/topology/config"
	"github.com/stretchr/testify/require"
)

func TestProtocolPnPUnit2(t *testing.T) {
	t.Run("step_1_inproc_launches_proxy", func(t *testing.T) {
		fx := newProtocolInprocFixture(t, "inproc")
		require.NoError(t, fx.ind.Start())
		protocolRequireHello(t, fx.proxyMain, "from-proxy")
	})

	t.Run("step_2_restart_stopped_proxy_then_stop_tree", func(t *testing.T) {
		fx := newProtocolInprocFixture(t, "inproc")
		require.NoError(t, fx.ind.Start())
		protocolPrepareCaller(t, fx.ind, fx.indMain, fx.callerSec)
		protocolRequireHelloSecure(t, fx.indMain, fx.callerSec, "from-service")
		protocolRequireHello(t, fx.proxyMain, "from-proxy")

		require.NoError(t, fx.proxy.Stop())
		protocolRequireHelloSecure(t, fx.indMain, fx.callerSec, "from-service")
		protocolRequireHello(t, fx.proxyMain, "from-proxy")

		require.NoError(t, fx.ind.Stop())
		protocolRequireTimeout(t, fx.proxyMain)
		protocolRequireTimeout(t, fx.extMain)
	})

	t.Run("step_3_stop_handler_does_not_restart", func(t *testing.T) {
		fx := newProtocolInprocFixture(t, "inproc")
		require.NoError(t, fx.ind.Start())
		protocolPrepareCaller(t, fx.ind, fx.indMain, fx.callerSec)
		protocolRequireHello(t, fx.proxyMain, "from-proxy")

		protocolRequireManager(t, fx.indMgr, fx.ind.manager.PublicKey(), fx.callerSec, manager.StopService, fx.names.proxy)
		time.Sleep(protocolPnPHandshake * 3)
		protocolRequireTimeout(t, fx.proxyMain)

		protocolManagerRequest(t, fx.indMgr, fx.ind.manager.PublicKey(), fx.callerSec, manager.StartService, fx.names.proxy)
		time.Sleep(1200 * time.Millisecond)
		protocolRequireHello(t, fx.proxyMain, "from-proxy")
	})

	t.Run("step_4_tcp_then_inproc_handlers_flag", func(t *testing.T) {
		fx := newProtocolInprocFixture(t, "tcp")
		require.NoError(t, fx.proxy.Start())
		require.NoError(t, fx.ext.Start())
		require.NoError(t, fx.ind.Start())
		protocolRequireHello(t, fx.proxyMain, "from-proxy")

		require.NoError(t, fx.ind.Stop())
		require.NoError(t, fx.proxy.Stop())
		require.NoError(t, fx.ext.Stop())

		protocolSetTransportFlag(t, fx.names.proxy, topologyConfig.InprocHandlersParameter, "")
		protocolSetTransportFlag(t, fx.names.extension, topologyConfig.InprocHandlersParameter, "")
		require.NoError(t, fx.ind.Start())
		protocolRequireHello(t, fx.proxyMain, "from-proxy")
	})
}

type protocolInprocFixture struct {
	ind        *Independent
	proxy      *Proxy
	ext        *Extension
	inproc     *InprocTopologyService
	names      protocolPnPNames
	indMain    message.Endpoint
	indMgr     message.Endpoint
	proxyMain  message.Endpoint
	extMain    message.Endpoint
	callerSec  string
}

func newProtocolInprocFixture(t *testing.T, mainProtocol string) *protocolInprocFixture {
	t.Helper()
	closeTopologyHandler(t)
	requireIsolatedTopologyHandler(t)

	names := protocolNewNames()
	configPath := testConfigPath(t)
	moduleURL := lifecycleHostModuleURL(t)
	callerPub, callerSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	mainEP := func(name string) message.Endpoint {
		if mainProtocol == "tcp" {
			return protocolEndpoint(t, name, "tcp")
		}
		return protocolShortEndpoint("inproc")
	}
	mgrEP := func() message.Endpoint { return protocolShortEndpoint("inproc") }

	fx := &protocolInprocFixture{
		names:     names,
		indMain:   mainEP("ind-main"),
		indMgr:    mgrEP(),
		proxyMain: mainEP("proxy-main"),
		extMain:   mainEP("ext-main"),
		callerSec: callerSec,
	}
	proxyMgr := mgrEP()
	extMgr := mgrEP()

	proxyCfg := protocolBaseConfig(ProxyType, names.proxy, moduleURL, "", fx.proxyMain, proxyMgr, "")
	extCfg := protocolBaseConfig(ExtensionType, names.extension, moduleURL, "", fx.extMain, extMgr, "")
	indCfg := protocolWithCommandDeps(protocolBaseConfig(
		IndependentType, names.independent, moduleURL, "", fx.indMain, fx.indMgr, callerPub,
	), names.proxy, names.extension)

	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	topoCfg := defaultInprocTopologyExtensionServiceConfig()
	topoCfg.ModuleUrl = moduleURL
	require.NoError(t, appConfig.AddService(topoCfg, rootServicesParent))
	require.NoError(t, appConfig.AddService(proxyCfg, rootServicesParent))
	require.NoError(t, appConfig.AddService(extCfg, rootServicesParent))
	require.NoError(t, appConfig.AddService(indCfg, rootServicesParent))
	require.NoError(t, appConfig.Save())

	inproc, err := NewInprocExtension()
	require.NoError(t, err)
	requireTopologyFilepath(t, inproc, configPath)
	require.NoError(t, inproc.Start())

	proxy, err := NewProxy(names.proxy)
	require.NoError(t, err)
	requireTopologyFilepath(t, proxy, configPath)
	setProxyMushroomURL(t, proxy, configPath)
	require.NoError(t, proxy.Route(pnpCmdHello, func(req handlers.ProxyRequest) handlers.ProxyReply {
		return handlers.ProxyReply{Reply: *req.Ok(datatype.New().Set("message", "from-proxy")).(*message.Reply)}
	}, DefaultHandlerCategory))
	require.NoError(t, inproc.SetService(names.proxy, proxy))

	ext, err := NewExt(names.extension)
	require.NoError(t, err)
	requireTopologyFilepath(t, ext, configPath)
	extPnPSetExtensionMushroomURL(t, ext, configPath)
	require.NoError(t, ext.Route(pnpCmdHello, func(req message.RequestInterface) message.ReplyInterface {
		return req.Ok(datatype.New().Set("message", "from-extension"))
	}, DefaultHandlerCategory))
	require.NoError(t, inproc.SetService(names.extension, ext))

	ind, err := New(names.independent)
	require.NoError(t, err)
	requireTopologyFilepath(t, ind, configPath)
	setIndependentMushroomURL(t, ind, configPath)
	require.NoError(t, ind.SetServiceConfig(indCfg))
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
	fx.inproc = inproc
	t.Cleanup(func() {
		_ = ind.Stop()
		_ = proxy.Stop()
		_ = ext.Stop()
		_ = inproc.Stop()
		closeTopologyHandler(t)
	})
	return fx
}
