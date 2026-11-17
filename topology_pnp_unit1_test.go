package service

/*
PnP topology unit 1 — one independent service with one command dependency.

The command dep names a proxy that is not in the topology.
Start() skips that proxy and succeeds. Nothing else is added yet.

Run:
go test -count=1 -run TestPnPTopologyUnit1 -v .
*/

import (
	"fmt"
	"testing"
	"time"

	"github.com/noPerfection/protocol/message"
	"github.com/stretchr/testify/require"
)

func TestPnPTopologyUnit1(t *testing.T) {
	t.Log("=== PnP topology unit 1: independent service, one command dep, target not added ===")

	closeTopologyHandler(t)
	requireIsolatedTopologyHandler(t)

	serviceName := testEndpointID(t, "pnp-topo-ind")
	missingProxy := testEndpointID(t, "pnp-topo-missing-proxy")
	mainEndpoint := protocolEndpoint(t, "pnp-topo-main", "tcp")
	managerEndpoint := protocolEndpoint(t, "pnp-topo-manager", "tcp")
	missingProxyEndpoint := protocolEndpoint(t, "pnp-topo-missing-proxy-main", "tcp")
	missingProxyManagerEndpoint := protocolEndpoint(t, "pnp-topo-missing-proxy-manager", "tcp")

	independent, err := New(serviceName)
	require.NoError(t, err)
	configPath := testConfigPath(t)
	requireTopologyFilepath(t, independent, configPath)

	require.NoError(t, independent.SetServiceConfig(Config{
		Type:      IndependentType,
		Name:      serviceName,
		ModuleUrl: lifecycleHostModuleURL(t),
		Handlers: []Handler{
			IndependentHandler{
				Type:     SyncReplierType,
				Category: DefaultHandlerCategory,
				Endpoint: mainEndpoint,
				CommandDeps: []Dependency{{
					Name:    "hello-world",
					Proxies: []string{fmt.Sprintf("pkg:$?var=services[name:%s]&category=main&command=forward", missingProxy)},
				}},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: managerEndpoint,
			},
		},
	}))
	require.NoError(t, independent.Route("hello-world", lifecycleHelloHandler, DefaultHandlerCategory))
	independent.SetHandshakeInterval(100 * time.Millisecond)
	independent.SetHandshakeRequestTimeout(time.Second)

	t.Cleanup(func() {
		_ = independent.Stop()
		closeTopologyHandler(t)
		requireIsolatedTopologyHandler(t)
	})

	t.Log("Only this independent service is defined. The command dep proxy is not in the topology.")
	err = independent.Start()
	require.NoError(t, err)
	t.Log("OK: Start skipped the missing proxy")

	time.Sleep(1200 * time.Millisecond)

	t.Log("Client to independent hello-world: missing proxy — expect no-curve-key.")
	client := pnpProxyClient(t, mainEndpoint, pnpClientTimeout)
	t.Cleanup(func() { _ = client.Close() })
	_, err = pnpRequest(t, client, "hello-world")
	requirePnPNoCurveKey(t, err)

	proxyPub, proxySec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	proxy, err := NewProxy(missingProxy)
	require.NoError(t, err)
	requireTopologyFilepath(t, proxy, configPath)
	setProxyMushroomURL(t, proxy, configPath)
	require.NoError(t, proxy.SetServiceConfig(newProxyConfig(
		missingProxy,
		missingProxyEndpoint,
		missingProxyManagerEndpoint,
		proxyPub,
		proxySec,
		lifecycleHostModuleURL(t),
	)))
	require.NoError(t, proxy.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))
	t.Cleanup(func() { _ = proxy.Stop() })

	t.Log("Launch the command dep proxy.")
	require.NoError(t, proxy.Start())
	time.Sleep(1200 * time.Millisecond)

	t.Log("Client to proxy forward: expect success.")
	proxyClient := pnpProxyClient(t, missingProxyEndpoint, pnpClientTimeout)
	t.Cleanup(func() { _ = proxyClient.Close() })
	reply, err := pnpRequest(t, proxyClient, pnpCmdForward)
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())
}
