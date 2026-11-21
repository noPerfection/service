package service

/*
PnP unit 8 — same chain as unit 3 with a real Independent host and real Proxy for proxy2 (like unit 4).

Chain: host → front proxy → proxy2 (unit 3 topology). Client hits the front proxy main handler.
Mix of unit 4 (real proxy2) and unit 5 (real host). Test only starts services, sleeps, and asserts on client forward — allow/handshake/topology reload are internal.

Compared with unit 5 and pnp_chain_test:
  Unit 5: one CommandDep proxy; host.Start() allowServiceManager + Handshake secures a single hop (front → host main).
  pnp_chain: two proxies, host is manager-only stub (no Start); chain is wired with SecureOutboundCon on proxy1 and SecureInboundCon on proxy2 (+ allow on managers), then sleep.
  Unit 8: two CommandDep proxies like unit 3; expects host.Start() to subsume pnp_chain’s manager steps. Until that handshake path is complete, step_2 stays red.

Depends on: proxy_pnp_unit3_test.go, proxy_pnp_unit4_test.go, proxy_pnp_unit5_test.go, pnp_chain_test.go.

Run:
  go test -count=1 -run TestPnPProxyUnit8 -v ./...
*/

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	protocolClient "github.com/noPerfection/protocol/client"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/topology"
	topologyConfig "github.com/noPerfection/topology/config"
	"github.com/stretchr/testify/require"
)

type pnpHandshakeHost interface {
	Start() error
	Stop() error
	SetHandshakeInterval(time.Duration)
	SetHandshakeRequestTimeout(time.Duration)
}

type pnpChainRealHostFixture struct {
	configPath    string
	hostModuleURL string
	hostName      string
	frontName     string
	proxy2Name    string
	hostMain      message.Endpoint
	hostMgr       message.Endpoint
	hostMgrPub    string
	hostMgrSec    string
	front         *Proxy
	proxy2        *Proxy
	frontMain     message.Endpoint
	frontMgr      message.Endpoint
	frontMgrPub   string
	frontMgrSec   string
	proxy2Main    message.Endpoint
	proxy2Mgr     message.Endpoint
	proxy2MgrPub  string
	proxy2MgrSec  string
	host          pnpHandshakeHost
}

func pnpChainTwoProxyHostDeps(frontName, proxy2Name string) []Dependency {
	return []Dependency{{
		Name: pnpCmdForward,
		Proxies: []string{
			fmt.Sprintf("pkg:$?var=services[name:%s]", frontName),
			fmt.Sprintf("pkg:$?var=services[name:%s]", proxy2Name),
		},
	}}
}

func pnpChainHostMgrEndpoints(t *testing.T, prefix string) (message.Endpoint, message.Endpoint, string, string) {
	t.Helper()
	hostMainEP := protocolEndpoint(t, prefix+"-host-main", "tcp")
	hostMgrEP := protocolEndpoint(t, prefix+"-host-mgr", "tcp")
	hostMgrPub, hostMgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	return hostMainEP, hostMgrEP, hostMgrPub, hostMgrSec
}

func pnpChainIndependentHostConfig(
	hostName, frontName, proxy2Name string,
	hostMainEP, hostMgrEP message.Endpoint,
	hostMgrPub, hostMgrSec, moduleURL string,
) Config {
	return Config{
		Type:      IndependentType,
		Name:      hostName,
		ModuleUrl: moduleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, hostMgrPub).
			Set(ManagerSecretKeyParameter, hostMgrSec),
		Handlers: []Handler{
			IndependentHandler{
				Type:        SyncReplierType,
				Category:    DefaultHandlerCategory,
				Endpoint:    hostMainEP,
				CommandDeps: pnpChainTwoProxyHostDeps(frontName, proxy2Name),
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: hostMgrEP,
			},
		},
	}
}

func pnpChainFrontProxyConfig(
	frontName string,
	frontMainEP, frontMgrEP message.Endpoint,
	proxyMgrPub, proxyMgrSec, moduleURL string,
) Config {
	return Config{
		Type:      ProxyType,
		Name:      frontName,
		ModuleUrl: moduleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, proxyMgrPub).
			Set(ManagerSecretKeyParameter, proxyMgrSec),
		Handlers: []Handler{
			ProxyHandler{
				IndependentHandler: IndependentHandler{
					Type:     SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: frontMainEP,
				},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: frontMgrEP,
			},
		},
	}
}

func pnpChainProxy2Config(
	proxy2Name string,
	proxy2MainEP, proxy2MgrEP message.Endpoint,
	proxy2MgrPub, proxy2MgrSec, moduleURL string,
) Config {
	return Config{
		Type:      ProxyType,
		Name:      proxy2Name,
		ModuleUrl: moduleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, proxy2MgrPub).
			Set(ManagerSecretKeyParameter, proxy2MgrSec),
		Handlers: []Handler{
			ProxyHandler{
				IndependentHandler: IndependentHandler{
					Type:     SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: proxy2MainEP,
				},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: proxy2MgrEP,
			},
		},
	}
}

func pnpChainConfigureHandshakeForTests(svc pnpHandshakeHost) {
	svc.SetHandshakeInterval(100 * time.Millisecond)
	svc.SetHandshakeRequestTimeout(time.Second)
}

const pnpChainHostForwardMessage = "from-host"

func pnpChainExpectHostMessage(t *testing.T, client *protocolClient.SyncReplierClient) {
	t.Helper()
	reply, err := pnpRequest(t, client, pnpCmdForward)
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())
	msg, err := reply.ReplyParameters().StringValue("message")
	require.NoError(t, err)
	require.Equal(t, pnpChainHostForwardMessage, msg)
	t.Logf("OK: chain forward replied %q.", msg)
}

func newPnPChainRealHostFixture(
	t *testing.T,
	prefix string,
	buildHost func(t *testing.T, fx *pnpChainRealHostFixture) pnpHandshakeHost,
) *pnpChainRealHostFixture {
	t.Helper()
	closeTopologyHandler(t)
	requireIsolatedTopologyHandler(t)

	hostName := testEndpointID(t, prefix+"-host")
	frontName := testEndpointID(t, prefix+"-front")
	proxy2Name := testEndpointID(t, prefix+"-proxy2")

	hostMainEP, hostMgrEP, hostMgrPub, hostMgrSec := pnpChainHostMgrEndpoints(t, prefix)
	frontMainEP := protocolEndpoint(t, prefix+"-front-main", "tcp")
	frontMgrEP := protocolEndpoint(t, prefix+"-front-mgr", "tcp")
	proxy2MainEP := protocolEndpoint(t, prefix+"-proxy2-main", "tcp")
	proxy2MgrEP := protocolEndpoint(t, prefix+"-proxy2-mgr", "tcp")

	var err error
	frontMgrPub, frontMgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	proxy2MgrPub, proxy2MgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	configPath := testConfigPath(t)
	hostModuleURL := lifecycleHostModuleURL(t)

	fx := &pnpChainRealHostFixture{
		configPath:    configPath,
		hostModuleURL: hostModuleURL,
		hostName:      hostName,
		frontName:     frontName,
		proxy2Name:    proxy2Name,
		hostMain:      hostMainEP,
		hostMgr:       hostMgrEP,
		hostMgrPub:    hostMgrPub,
		hostMgrSec:    hostMgrSec,
		frontMain:     frontMainEP,
		frontMgr:      frontMgrEP,
		frontMgrPub:   frontMgrPub,
		frontMgrSec:   frontMgrSec,
		proxy2Main:    proxy2MainEP,
		proxy2Mgr:     proxy2MgrEP,
		proxy2MgrPub:  proxy2MgrPub,
		proxy2MgrSec:  proxy2MgrSec,
	}

	front, err := NewProxy(frontName)
	require.NoError(t, err)
	front.SetOutboundRequestOptions(pnpForwardOutboundTimeout, pnpClientAttempt)
	requireTopologyFilepath(t, front, configPath)
	setProxyMushroomURL(t, front, configPath)
	require.NoError(t, front.SetServiceConfig(pnpChainFrontProxyConfig(frontName, frontMainEP, frontMgrEP, frontMgrPub, frontMgrSec, hostModuleURL)))
	require.NoError(t, front.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))
	fx.front = front

	proxy2, err := NewProxy(proxy2Name)
	require.NoError(t, err)
	proxy2.SetOutboundRequestOptions(pnpForwardOutboundTimeout, pnpClientAttempt)
	requireTopologyFilepath(t, proxy2, configPath)
	setProxyMushroomURL(t, proxy2, configPath)
	require.NoError(t, proxy2.SetServiceConfig(pnpChainProxy2Config(proxy2Name, proxy2MainEP, proxy2MgrEP, proxy2MgrPub, proxy2MgrSec, hostModuleURL)))
	require.NoError(t, proxy2.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))
	fx.proxy2 = proxy2

	fx.host = buildHost(t, fx)

	t.Cleanup(func() {
		if fx.host != nil {
			_ = fx.host.Stop()
		}
		if fx.proxy2 != nil {
			_ = fx.proxy2.Stop()
		}
		if fx.front != nil {
			_ = fx.front.Stop()
		}
		closeTopologyHandler(t)
		requireIsolatedTopologyHandler(t)
	})

	return fx
}

func pnpChainBuildIndependentHost(t *testing.T, fx *pnpChainRealHostFixture) pnpHandshakeHost {
	t.Helper()
	hostCfg := pnpChainIndependentHostConfig(
		fx.hostName, fx.frontName, fx.proxy2Name,
		fx.hostMain, fx.hostMgr, fx.hostMgrPub, fx.hostMgrSec, fx.hostModuleURL,
	)
	host, err := New(fx.hostName)
	require.NoError(t, err)
	requireTopologyFilepath(t, host, fx.configPath)
	setIndependentMushroomURL(t, host, fx.configPath)
	// Same split-topology pattern as unit 5: host owns dep service configs for sync/handshake links.
	require.NoError(t, host.SetServiceConfig(hostCfg, hostCfg.Name))
	pnpChainHostAlsoRegistersProxyConfigs(t, fx, host)
	// Manager handshake builds route edges from live handler commands (see manager.getRouteInbounds).
	hostForward := func(req message.RequestInterface) message.ReplyInterface {
		return req.Ok(datatype.New().Set("message", pnpChainHostForwardMessage))
	}
	require.NoError(t, host.Route(pnpCmdForward, hostForward, DefaultHandlerCategory))
	return host
}

func pnpChainSetExtensionMushroomURL(t *testing.T, host *Extension, configPath string) {
	t.Helper()
	abs, err := filepath.Abs(configPath)
	require.NoError(t, err)
	hostLink := fmt.Sprintf(
		"pkg:json/%s#%s?var=services[name:%s]",
		filepath.Dir(abs),
		filepath.Base(abs),
		host.rawMushroomURL,
	)
	host.mushroomURL, err = mushroom.Parse(hostLink)
	require.NoError(t, err)
}

func pnpChainBuildExtensionHost(t *testing.T, fx *pnpChainRealHostFixture) pnpHandshakeHost {
	t.Helper()
	hostCfg := pnpChainExtensionHostConfig(
		fx.hostName, fx.frontName, fx.proxy2Name,
		fx.hostMain, fx.hostMgr, fx.hostMgrPub, fx.hostMgrSec, fx.hostModuleURL,
	)
	host, err := NewExt(fx.hostName)
	require.NoError(t, err)
	requireTopologyFilepath(t, host, fx.configPath)
	pnpChainSetExtensionMushroomURL(t, host, fx.configPath)
	require.NoError(t, host.SetServiceConfig(hostCfg, hostCfg.Name))
	pnpChainHostAlsoRegistersProxyConfigsExt(t, fx, host)
	// Same as Independent/Proxy hosts: Start refuses handlers with no Route (2bc49ba1).
	hostForward := func(req message.RequestInterface) message.ReplyInterface {
		return req.Ok(datatype.New().Set("message", pnpChainHostForwardMessage))
	}
	require.NoError(t, host.Route(pnpCmdForward, hostForward, DefaultHandlerCategory))
	return host
}

func pnpChainHostAlsoRegistersProxyConfigs(t *testing.T, fx *pnpChainRealHostFixture, host *Independent) {
	t.Helper()
	require.NoError(t, host.SetServiceConfig(
		pnpChainFrontProxyConfig(fx.frontName, fx.frontMain, fx.frontMgr, fx.frontMgrPub, fx.frontMgrSec, fx.hostModuleURL),
		fx.frontName,
	))
	require.NoError(t, host.SetServiceConfig(
		pnpChainProxy2Config(fx.proxy2Name, fx.proxy2Main, fx.proxy2Mgr, fx.proxy2MgrPub, fx.proxy2MgrSec, fx.hostModuleURL),
		fx.proxy2Name,
	))
}

func pnpChainHostAlsoRegistersProxyConfigsExt(t *testing.T, fx *pnpChainRealHostFixture, host *Extension) {
	t.Helper()
	require.NoError(t, host.SetServiceConfig(
		pnpChainFrontProxyConfig(fx.frontName, fx.frontMain, fx.frontMgr, fx.frontMgrPub, fx.frontMgrSec, fx.hostModuleURL),
		fx.frontName,
	))
	require.NoError(t, host.SetServiceConfig(
		pnpChainProxy2Config(fx.proxy2Name, fx.proxy2Main, fx.proxy2Mgr, fx.proxy2MgrPub, fx.proxy2MgrSec, fx.hostModuleURL),
		fx.proxy2Name,
	))
}

func pnpChainBuildProxyHost(t *testing.T, fx *pnpChainRealHostFixture) pnpHandshakeHost {
	t.Helper()
	hostCfg := pnpChainProxyHostConfig(
		fx.hostName, fx.frontName, fx.proxy2Name,
		fx.hostMain, fx.hostMgr, fx.hostMgrPub, fx.hostMgrSec, fx.hostModuleURL,
	)
	host, err := NewProxy(fx.hostName)
	require.NoError(t, err)
	requireTopologyFilepath(t, host, fx.configPath)
	setProxyMushroomURL(t, host, fx.configPath)
	require.NoError(t, host.SetServiceConfig(hostCfg, hostCfg.Name))
	require.NoError(t, host.SetServiceConfig(
		pnpChainFrontProxyConfig(fx.frontName, fx.frontMain, fx.frontMgr, fx.frontMgrPub, fx.frontMgrSec, fx.hostModuleURL),
		fx.frontName,
	))
	require.NoError(t, host.SetServiceConfig(
		pnpChainProxy2Config(fx.proxy2Name, fx.proxy2Main, fx.proxy2Mgr, fx.proxy2MgrPub, fx.proxy2MgrSec, fx.hostModuleURL),
		fx.proxy2Name,
	))
	hostForward := func(req ProxyRequest) ProxyReply {
		return ProxyReply{Reply: *req.Ok(datatype.New().Set("message", pnpChainHostForwardMessage)).(*Reply)}
	}
	require.NoError(t, host.Route(pnpCmdForward, hostForward, DefaultHandlerCategory))
	return host
}

func pnpChainExtensionHostConfig(
	hostName, frontName, proxy2Name string,
	hostMainEP, hostMgrEP message.Endpoint,
	hostMgrPub, hostMgrSec, moduleURL string,
) Config {
	return Config{
		Type:      ExtensionType,
		Name:      hostName,
		ModuleUrl: moduleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, hostMgrPub).
			Set(ManagerSecretKeyParameter, hostMgrSec),
		Handlers: []Handler{
			ExtensionHandler{
				IndependentHandler: IndependentHandler{
					Type:        SyncReplierType,
					Category:    DefaultHandlerCategory,
					Endpoint:    hostMainEP,
					CommandDeps: pnpChainTwoProxyHostDeps(frontName, proxy2Name),
				},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: hostMgrEP,
			},
		},
	}
}

func pnpChainProxyHostConfig(
	hostName, frontName, proxy2Name string,
	hostMainEP, hostMgrEP message.Endpoint,
	hostMgrPub, hostMgrSec, moduleURL string,
) Config {
	return Config{
		Type:      ProxyType,
		Name:      hostName,
		ModuleUrl: moduleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, hostMgrPub).
			Set(ManagerSecretKeyParameter, hostMgrSec),
		Handlers: []Handler{
			ProxyHandler{
				IndependentHandler: IndependentHandler{
					Type:        SyncReplierType,
					Category:    DefaultHandlerCategory,
					Endpoint:    hostMainEP,
					CommandDeps: pnpChainTwoProxyHostDeps(frontName, proxy2Name),
				},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: hostMgrEP,
			},
		},
	}
}

func runPnPChainRealHostTest(t *testing.T, title string, buildHost func(t *testing.T, fx *pnpChainRealHostFixture) pnpHandshakeHost) {
	t.Helper()
	const handshakeSettle = 3 * time.Second

	t.Log(title)

	fixture := newPnPChainRealHostFixture(t, "pnp-chain", buildHost)
	pnpChainConfigureHandshakeForTests(fixture.host)
	pnpChainConfigureHandshakeForTests(fixture.proxy2)

	t.Log("--- Starting front proxy only ---")
	require.NoError(t, fixture.front.Start())

	client := pnpProxyClient(t, fixture.frontMain, pnpClientTimeout)
	t.Cleanup(func() { _ = client.Close() })

	t.Run("step_1", func(t *testing.T) {
		t.Log("Forward before downstream services start — no outbound route on front.")
		reply, err := pnpRequest(t, client, pnpCmdForward)
		require.NoError(t, err)
		require.False(t, reply.IsOK())
		requirePnPForwardReplyNoOutbounds(t, reply)
		t.Logf("OK: %s", reply.ErrorMessage())
	})

	t.Run("step_2", func(t *testing.T) {
		t.Log("Start proxy2 and host; manager handshake via Start() (settle with sleep).")
		require.NoError(t, fixture.proxy2.Start())
		require.NoError(t, fixture.host.Start())
		time.Sleep(handshakeSettle)
		pnpChainExpectHostMessage(t, client)
	})

	t.Run("step_3", func(t *testing.T) {
		t.Run("proxy2_crash", func(t *testing.T) {
			t.Log("Stop proxy2 — chain forward should fail.")
			require.NoError(t, fixture.proxy2.Stop())
			time.Sleep(2 * handshakeSettle)

			reply, err := pnpRequest(t, client, pnpCmdForward)
			require.NoError(t, err)
			require.False(t, reply.IsOK(), "expected failed reply while proxy2 is down, got OK")
			t.Logf("Proxy2 down — forward failed as expected: %s", reply.ErrorMessage())

			t.Log("Reload topology with a new proxy2 main TCP port.")
			newMain := protocolEndpoint(t, "pnp-chain-proxy2-main", "tcp")
			appConfig, err := topologyConfig.Load(fixture.configPath)
			require.NoError(t, err)
			handlerURL := fmt.Sprintf("*pkg:$?var=services[name:%s]&category=main", fixture.proxy2Name)
			h, err := appConfig.GetHandler(handlerURL)
			require.NoError(t, err)
			proxyH, ok := h.AsProxyHandler()
			require.True(t, ok)
			proxyH.Endpoint = newMain
			require.NoError(t, appConfig.SetHandler(proxyH, handlerURL))
			require.NoError(t, appConfig.Save())
			fixture.proxy2Main = newMain

			// Push the file change into the live topology handler before proxy2 binds again.
			// Otherwise peers keep the old main endpoint and re-secured outbounds miss the new port.
			tp, err := topology.NewClient()
			require.NoError(t, err)
			require.NoError(t, tp.Reload())
			_ = tp.Close()

			require.NoError(t, fixture.proxy2.SetServiceConfig(pnpChainProxy2Config(
				fixture.proxy2Name, newMain, fixture.proxy2Mgr, fixture.proxy2MgrPub, fixture.proxy2MgrSec, fixture.hostModuleURL,
			)))
			require.NoError(t, fixture.proxy2.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))

			require.NoError(t, fixture.proxy2.Start())
			time.Sleep(handshakeSettle)
			pnpChainExpectHostMessage(t, client)
		})

		t.Run("front_proxy_crash", func(t *testing.T) {
			t.Log("Front proxy Stop/Start — proxified handlers and outbound clients reset.")
			require.NoError(t, client.Close())
			require.NoError(t, fixture.front.Stop())
			time.Sleep(2 * handshakeSettle)

			require.NoError(t, fixture.front.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))
			require.NoError(t, fixture.front.Start())
			client = pnpProxyClient(t, fixture.frontMain, pnpClientTimeout)

			time.Sleep(handshakeSettle)
			pnpChainExpectHostMessage(t, client)
		})

		t.Run("host_crash", func(t *testing.T) {
			t.Log("Stop host — chain forward should fail.")
			require.NoError(t, fixture.host.Stop())
			time.Sleep(2 * handshakeSettle)

			reply, err := pnpRequest(t, client, pnpCmdForward)
			require.NoError(t, err)
			require.False(t, reply.IsOK(), "expected failed reply while host is down, got OK")
			t.Logf("Host down — forward failed as expected: %s", reply.ErrorMessage())

			t.Log("Start host — the host handshake restores the chain.")
			require.NoError(t, fixture.host.Start())
			time.Sleep(handshakeSettle)
			pnpChainExpectHostMessage(t, client)
		})
	})
}

func TestPnPProxyUnit8FrontProxyChainRealIndependent(t *testing.T) {
	runPnPChainRealHostTest(t, "=== PnP unit 8: front proxy chain, real Independent host ===", pnpChainBuildIndependentHost)
}
