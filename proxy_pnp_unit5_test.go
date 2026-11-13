package service

/*
PnP unit 5 — same scenario as unit 2 with a real started Independent downstream (manager handshake).

Depends on: pnp_chain_test.go, proxy_pnp_unit2_test.go and service_lifecycle_test.go.

Relates to: proxy_pnp_unit6_test.go, proxy_pnp_unit7_test.go

Step 1: Start the proxy, then independent each with own config.
	Then stop/start of the independent should recover the connection.
Step 2 Independent-before-proxy: TestPnPProxyUnit5IndependentStart.
Step 3 Independent-only (proxy not started): TestPnPProxyUnit5IndependentOnlyNoProxy.
Step 4: Check the security and clients can't hijack it.

Run:
  go test -count=1 -run 'TestPnPProxyUnit5' -v ./...
*/

import (
	"fmt"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/manager"
	"github.com/stretchr/testify/require"
)

func newProxyConfig(proxyName string, proxyMainEP, proxyMgrEP message.Endpoint, proxyMgrPub, proxyMgrSec, moduleURL string) Config {
	return Config{
		Type:      ProxyType,
		Name:      proxyName,
		ModuleUrl: moduleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, proxyMgrPub).
			Set(ManagerSecretKeyParameter, proxyMgrSec),
		Handlers: []Handler{
			ProxyHandler{
				IndependentHandler: IndependentHandler{
					Type:     SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: proxyMainEP,
				},
				Routes: []string{pnpCmdForward},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: proxyMgrEP,
			},
		},
	}
}

func newIndependentHostConfig(
	hostName, proxyName string,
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
				Type:     SyncReplierType,
				Category: DefaultHandlerCategory,
				Endpoint: hostMainEP,
				CommandDeps: []Dependency{{
					Name:    pnpCmdForward,
					Proxies: []string{fmt.Sprintf("pkg:$?var=services[name:%s]", proxyName)},
				}},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: hostMgrEP,
			},
		},
	}
}

func pnpUnit5MainEndpointFromConfig(t *testing.T, cfg Config) message.Endpoint {
	t.Helper()
	for _, h := range cfg.Handlers {
		if proxyH, ok := h.AsProxyHandler(); ok && proxyH.Category == DefaultHandlerCategory {
			return proxyH.Endpoint
		}
		if ind, ok := h.AsIndependentHandler(); ok && ind.Category == DefaultHandlerCategory {
			return ind.Endpoint
		}
	}
	require.Fail(t, "config %q has no main handler endpoint", cfg.Name)
	return message.Endpoint{}
}

func pnpUnit5ApplyHostForwardRoute(t *testing.T, host *Independent, expectMessage string) {
	t.Helper()
	hostForward := func(req message.RequestInterface) message.ReplyInterface {
		return req.Ok(datatype.New().Set("message", expectMessage))
	}
	require.NoError(t, host.Route(pnpCmdForward, hostForward, DefaultHandlerCategory))
}

func pnpUnit5NewProxyOnly(t *testing.T, proxyName, configPath string, proxyCfg Config) (*Proxy, message.Endpoint) {
	t.Helper()
	proxy, err := NewProxy(proxyName)
	require.NoError(t, err)
	proxy.SetOutboundRequestOptions(pnpForwardOutboundTimeout, pnpClientAttempt)
	requireTopologyFilepath(t, proxy, configPath)
	setProxyMushroomURL(t, proxy, configPath)
	require.NoError(t, proxy.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))
	return proxy, pnpUnit5MainEndpointFromConfig(t, proxyCfg)
}

func pnpUnit5NewHostWithServiceConfigs(
	t *testing.T,
	hostName, configPath string,
	expectMessage string,
	configs ...Config,
) *Independent {
	t.Helper()
	require.NotEmpty(t, configs, "configs")
	host, err := New(hostName)
	require.NoError(t, err)
	requireTopologyFilepath(t, host, configPath)
	setIndependentMushroomURL(t, host, configPath)
	for _, cfg := range configs {
		require.NoError(t, host.SetServiceConfig(cfg, cfg.Name))
	}
	pnpUnit5ApplyHostForwardRoute(t, host, expectMessage)
	return host
}

func pnpUnit5ConfigureHandshakeForTests(host *Independent) {
	host.SetHandshakeInterval(100 * time.Millisecond)
	host.SetHandshakeRequestTimeout(time.Second)
}

func pnpUnit5NewIndependentFrontAndHost(
	t *testing.T,
	expectMessage string,
	proxyConfigs []Config,
	hostConfigs []Config,
) (*Proxy, message.Endpoint, *Independent) {
	t.Helper()
	require.NotEmpty(t, proxyConfigs, "proxyConfigs")
	require.NotEmpty(t, hostConfigs, "hostConfigs")

	configPath := testConfigPath(t)

	proxy, err := NewProxy(proxyConfigs[0].Name)
	require.NoError(t, err)
	proxy.SetOutboundRequestOptions(pnpForwardOutboundTimeout, pnpClientAttempt)
	requireTopologyFilepath(t, proxy, configPath)
	setProxyMushroomURL(t, proxy, configPath)
	for _, cfg := range proxyConfigs {
		require.NoError(t, proxy.SetServiceConfig(cfg))
		require.NoError(t, proxy.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))
	}

	host, err := New(hostConfigs[0].Name)
	require.NoError(t, err)
	requireTopologyFilepath(t, host, configPath)
	setIndependentMushroomURL(t, host, configPath)
	for _, cfg := range hostConfigs {
		require.NoError(t, host.SetServiceConfig(cfg))
	}
	pnpUnit5ApplyHostForwardRoute(t, host, expectMessage)

	proxyMainEP := pnpUnit5MainEndpointFromConfig(t, proxyConfigs[0])
	return proxy, proxyMainEP, host
}

func TestPnPProxyUnit5(t *testing.T) {
	const (
		handshakeSettle = 1200 * time.Millisecond
		expectMessage   = "from-host"
	)

	closeTopologyHandler(t)
	t.Cleanup(func() { closeTopologyHandler(t) })

	t.Log("=== PnP unit 5: front proxy, real Independent downstream ===")

	hostName := testEndpointID(t, "pnp5-ind-host")
	proxyName := testEndpointID(t, "pnp5-ind-front")
	hostMainEP := protocolEndpoint(t, "pnp5-ind-host-main", "tcp")
	hostMgrEP := protocolEndpoint(t, "pnp5-ind-host-mgr", "tcp")
	proxyMainEP := protocolEndpoint(t, proxyName+"-main", "tcp")
	proxyMgrEP := protocolEndpoint(t, proxyName+"-manager", "tcp")

	hostMgrPub, hostMgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	proxyMgrPub, proxyMgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	hostModuleURL := lifecycleHostModuleURL(t)
	proxyConfigs := []Config{newProxyConfig(proxyName, proxyMainEP, proxyMgrEP, proxyMgrPub, proxyMgrSec, hostModuleURL)}
	hostConfigs := []Config{newIndependentHostConfig(hostName, proxyName, hostMainEP, hostMgrEP, hostMgrPub, hostMgrSec, hostModuleURL)}
	proxy, proxyMainEP, host := pnpUnit5NewIndependentFrontAndHost(t, expectMessage, proxyConfigs, hostConfigs)

	proxy.SetHandshakeInterval(100 * time.Millisecond)
	proxy.SetHandshakeRequestTimeout(time.Second)

	t.Log("--- Starting front proxy (downstream not started yet) ---")
	require.NoError(t, proxy.Start())
	t.Cleanup(func() { _ = proxy.Stop() })
	client := pnpProxyClient(t, proxyMainEP, pnpClientTimeout)
	t.Cleanup(func() { _ = client.Close() })

	pnpUnit5ConfigureHandshakeForTests(host)

	t.Log("Only the front proxy is started; downstream is not running.")
	t.Log("Forward fails with a reply (`no outbounds`), not a dial timeout.")
	t.Logf("OK: %s", pnpRequireForwardNoOutbounds(t, client))

	t.Log("Starting downstream (manager handshake on Start).")
	require.NoError(t, host.Start())
	time.Sleep(handshakeSettle)
	t.Logf("OK: forward replied %q.", pnpRequireForwardRequestOK(t, client, expectMessage))

	t.Log("Stop downstream (crash); front outbound still targets the same TCP endpoint.")
	require.NoError(t, host.Stop())
	time.Sleep(handshakeSettle)
	t.Logf("OK: forward failed as expected: %s", pnpRequireForwardOutboundRequestTimeout(t, client))

	t.Log("Start downstream again (handshake refreshes front outbound credentials).")
	require.NoError(t, host.Start())
	time.Sleep(handshakeSettle)
	t.Logf("OK: forward replied %q after restart.", pnpRequireForwardRequestOK(t, client, expectMessage))

	t.Log("Downstream stopped — front outbound still points at the same TCP endpoint.")
	require.NoError(t, host.Stop())
	time.Sleep(handshakeSettle)
	t.Logf("Outbound timeout pnpForwardOutboundTimeout=%v — expect failed reply (outbound dial timeout).", pnpForwardOutboundTimeout)
	t.Logf("OK: forward failed as expected: %s", pnpRequireForwardOutboundRequestTimeout(t, client))

	t.Run("front_proxy_restart", func(t *testing.T) {
		t.Skip("TODO: client npac after proxy Stop+Start")
		t.Log("Start downstream so forward can succeed once the front proxy is back.")
		require.NoError(t, host.Start())
		time.Sleep(handshakeSettle)
		t.Logf("OK: forward replied %q.", pnpRequireForwardRequestOK(t, client, expectMessage))

		t.Log("Stop front proxy; client forward must fail.")
		require.NoError(t, proxy.Stop())
		time.Sleep(handshakeSettle)
		t.Logf("OK: forward failed as expected: %s", pnpRequireForwardNoOutbounds(t, client))

		t.Log("Start front proxy again; host handshake should refresh front outbounds.")
		require.NoError(t, proxy.Start())
		_ = client.Close()
		client = pnpProxyClient(t, proxyMainEP, pnpClientTimeout)
		time.Sleep(handshakeSettle)
		t.Logf("OK: forward replied %q after front restart.", pnpRequireForwardRequestOK(t, client, expectMessage))

		require.NoError(t, host.Stop())
	})

}

func TestPnPProxyUnit5IndependentStart(t *testing.T) {
	const (
		handshakeSettle = 1200 * time.Millisecond
		expectMessage   = "from-host"
	)
	t.Log("=== PnP unit 5 independent-start: Independent Start() before proxy Start() ===")

	t.Run("both_configs_on_independent", func(t *testing.T) {
		t.Skip("TODO: proxy must call SetServiceConfig to register npac outbounds; see split_service_configs")
		closeTopologyHandler(t)
		t.Cleanup(func() { closeTopologyHandler(t) })

		t.Log("Independent holds proxy + host SetServiceConfig; proxy has no SetServiceConfig.")
		configPath := testConfigPath(t)

		hostName := testEndpointID(t, "pnp5-is-host")
		proxyName := testEndpointID(t, "pnp5-is-front")
		hostMainEP := protocolEndpoint(t, "pnp5-is-host-main", "tcp")
		hostMgrEP := protocolEndpoint(t, "pnp5-is-host-mgr", "tcp")
		proxyMainEP := protocolEndpoint(t, proxyName+"-main", "tcp")
		proxyMgrEP := protocolEndpoint(t, proxyName+"-manager", "tcp")

		hostMgrPub, hostMgrSec, err := message.GenerateCurveKey()
		require.NoError(t, err)
		proxyMgrPub, proxyMgrSec, err := message.GenerateCurveKey()
		require.NoError(t, err)

		hostModuleURL := lifecycleHostModuleURL(t)
		proxyCfg := newProxyConfig(proxyName, proxyMainEP, proxyMgrEP, proxyMgrPub, proxyMgrSec, hostModuleURL)
		hostCfg := newIndependentHostConfig(hostName, proxyName, hostMainEP, hostMgrEP, hostMgrPub, hostMgrSec, hostModuleURL)

		host := pnpUnit5NewHostWithServiceConfigs(t, hostName, configPath, expectMessage, hostCfg, proxyCfg)
		pnpUnit5ConfigureHandshakeForTests(host)
		t.Cleanup(func() { _ = host.Stop() })

		proxy, proxyMainEP := pnpUnit5NewProxyOnly(t, proxyName, configPath, proxyCfg)
		t.Cleanup(func() { _ = proxy.Stop() })

		require.NoError(t, host.Start())
		require.NoError(t, proxy.Start())
		client := pnpProxyClient(t, proxyMainEP, pnpClientTimeout)
		t.Cleanup(func() { _ = client.Close() })

		time.Sleep(handshakeSettle)
		t.Logf("OK: forward replied %q.", pnpRequireForwardRequestOK(t, client, expectMessage))
	})

	t.Run("split_service_configs", func(t *testing.T) {
		closeTopologyHandler(t)
		t.Cleanup(func() { closeTopologyHandler(t) })

		t.Log("Rebuild: one config on Independent, one on Proxy; independent starts first.")
		configPath := testConfigPath(t)

		hostName := testEndpointID(t, "pnp5-split-host")
		proxyName := testEndpointID(t, "pnp5-split-front")
		hostMainEP := protocolEndpoint(t, "pnp5-split-host-main", "tcp")
		hostMgrEP := protocolEndpoint(t, "pnp5-split-host-mgr", "tcp")
		proxyMainEP := protocolEndpoint(t, proxyName+"-main", "tcp")
		proxyMgrEP := protocolEndpoint(t, proxyName+"-manager", "tcp")

		hostMgrPub, hostMgrSec, err := message.GenerateCurveKey()
		require.NoError(t, err)
		proxyMgrPub, proxyMgrSec, err := message.GenerateCurveKey()
		require.NoError(t, err)

		hostModuleURL := lifecycleHostModuleURL(t)
		proxyCfg := newProxyConfig(proxyName, proxyMainEP, proxyMgrEP, proxyMgrPub, proxyMgrSec, hostModuleURL)
		hostCfg := newIndependentHostConfig(hostName, proxyName, hostMainEP, hostMgrEP, hostMgrPub, hostMgrSec, hostModuleURL)

		host, err := New(hostName)
		require.NoError(t, err)
		requireTopologyFilepath(t, host, configPath)
		setIndependentMushroomURL(t, host, configPath)
		require.NoError(t, host.SetServiceConfig(hostCfg, hostCfg.Name))
		require.NoError(t, host.SetServiceConfig(proxyCfg, proxyCfg.Name))
		pnpUnit5ApplyHostForwardRoute(t, host, expectMessage)
		pnpUnit5ConfigureHandshakeForTests(host)
		t.Cleanup(func() { _ = host.Stop() })

		proxy, err := NewProxy(proxyName)
		require.NoError(t, err)
		proxy.SetOutboundRequestOptions(pnpForwardOutboundTimeout, pnpClientAttempt)
		requireTopologyFilepath(t, proxy, configPath)
		setProxyMushroomURL(t, proxy, configPath)
		require.NoError(t, proxy.SetServiceConfig(proxyCfg))
		require.NoError(t, proxy.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))
		t.Cleanup(func() { _ = proxy.Stop() })

		require.NoError(t, host.Start())
		require.NoError(t, proxy.Start())
		client := pnpProxyClient(t, proxyMainEP, pnpClientTimeout)
		t.Cleanup(func() { _ = client.Close() })

		time.Sleep(handshakeSettle)
		t.Logf("OK: forward replied %q.", pnpRequireForwardRequestOK(t, client, expectMessage))
	})
}

func TestPnPProxyUnit5IndependentOnlyNoProxy(t *testing.T) {
	const expectMessage = "from-host"

	closeTopologyHandler(t)
	t.Cleanup(func() { closeTopologyHandler(t) })

	t.Log("=== PnP unit 5: Independent started, front proxy not started ===")

	hostName := testEndpointID(t, "pnp5-ionp-host")
	proxyName := testEndpointID(t, "pnp5-ionp-front")
	hostMainEP := protocolEndpoint(t, "pnp5-ionp-host-main", "tcp")
	hostMgrEP := protocolEndpoint(t, "pnp5-ionp-host-mgr", "tcp")
	proxyMainEP := protocolEndpoint(t, proxyName+"-main", "tcp")
	proxyMgrEP := protocolEndpoint(t, proxyName+"-manager", "tcp")

	hostMgrPub, hostMgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	proxyMgrPub, proxyMgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	configPath := testConfigPath(t)
	hostModuleURL := lifecycleHostModuleURL(t)
	proxyCfg := newProxyConfig(proxyName, proxyMainEP, proxyMgrEP, proxyMgrPub, proxyMgrSec, hostModuleURL)
	hostCfg := newIndependentHostConfig(hostName, proxyName, hostMainEP, hostMgrEP, hostMgrPub, hostMgrSec, hostModuleURL)

	host := pnpUnit5NewHostWithServiceConfigs(t, hostName, configPath, expectMessage, hostCfg, proxyCfg)
	pnpUnit5ConfigureHandshakeForTests(host)
	t.Cleanup(func() { _ = host.Stop() })

	proxy, proxyMainEP := pnpUnit5NewProxyOnly(t, proxyName, configPath, proxyCfg)
	t.Cleanup(func() { _ = proxy.Stop() })

	t.Log("--- Starting only downstream Independent; front proxy not started ---")
	require.NoError(t, host.Start())
	t.Cleanup(func() { _ = host.Stop() })

	proxyClient := pnpProxyClient(t, proxyMainEP, pnpPreStartTimeout)
	t.Cleanup(func() { _ = proxyClient.Close() })
	hostClient := pnpProxyClient(t, hostMainEP, pnpClientTimeout)
	t.Cleanup(func() { _ = hostClient.Close() })

	//---------------------------------------------------------------
	//
	// Clients test before the proxy is started.
	//
	//---------------------------------------------------------------

	t.Log("Client to proxy main: proxy not listening — expect request timeout.")
	_, err = pnpRequest(t, proxyClient, pnpCmdForward)
	requirePnPRequestTimeout(t, err)
	t.Logf("OK: proxy client timed out as expected: %v", err)

	t.Log("Client to host main: proxy not started — expect no-curve-key (npac outbound unset).")
	_, err = pnpRequest(t, hostClient, pnpCmdForward)
	requirePnPNoCurveKey(t, err)
	t.Logf("OK: host client failed as expected: %v", err)

	t.Log("Curve-authenticated host main client (allowed CURVE key, random forward HMAC) — expect not-whitelisted.")
	_, callerSec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	securedHostClient := pnpProxyClient(t, hostMainEP, pnpClientTimeout)
	securedHostClient.Allow(hostMgrPub)
	securedHostClient.Secure(callerSec)
	require.NoError(t, securedHostClient.Whitelist(pnpCmdForward, message.GenerateSecret()))
	t.Cleanup(func() { _ = securedHostClient.Close() })

	_, err = pnpRequest(t, securedHostClient, pnpCmdForward)
	requirePnPNoCurveKey(t, err)
	t.Logf("OK: secured host client failed as expected: %v", err)
}
