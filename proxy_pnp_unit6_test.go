package service

/*
PnP unit 6 — same as unit 5, but the downstream is a real started Extension (manager handshake).

Depends on: pnp_chain_test.go, proxy_pnp_unit2_test.go and service_lifecycle_test.go.

Run:
  go test -count=1 -run TestPnPProxyUnit6 -v ./...
*/

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/mushroom"
	"github.com/stretchr/testify/require"
)

func TestPnPProxyUnit6(t *testing.T) {
	const (
		handshakeSettle = 1200 * time.Millisecond
		expectMessage   = "from-host"
	)

	closeTopologyHandler(t)
	t.Cleanup(func() { closeTopologyHandler(t) })

	t.Log("=== PnP unit 6: front proxy, real Extension downstream ===")

	hostName := testEndpointID(t, "pnp6-ext-host")
	proxyName := testEndpointID(t, "pnp6-ext-front")
	hostMainEP := protocolEndpoint(t, "pnp6-ext-host-main", "tcp")
	hostMgrEP := protocolEndpoint(t, "pnp6-ext-host-mgr", "tcp")
	proxyMainEP := protocolEndpoint(t, proxyName+"-main", "tcp")
	proxyMgrEP := protocolEndpoint(t, proxyName+"-manager", "tcp")

	hostMgrPub, hostMgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	configPath := testConfigPath(t)
	hostModuleURL := lifecycleHostModuleURL(t)

	proxy, err := NewProxy(proxyName)
	require.NoError(t, err)
	proxy.SetOutboundRequestOptions(pnpForwardOutboundTimeout, pnpClientAttempt)
	requireTopologyFilepath(t, proxy, configPath)
	setProxyMushroomURL(t, proxy, configPath)
	require.NoError(t, proxy.SetServiceConfig(Config{
		Type:      ProxyType,
		Name:      proxyName,
		ModuleUrl: hostModuleURL,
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
	}))
	require.NoError(t, proxy.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))

	host, err := NewExt(hostName)
	require.NoError(t, err)
	requireTopologyFilepath(t, host, configPath)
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

	require.NoError(t, host.SetServiceConfig(Config{
		Type:      ExtensionType,
		Name:      hostName,
		ModuleUrl: hostModuleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, hostMgrPub).
			Set(ManagerSecretKeyParameter, hostMgrSec),
		Handlers: []Handler{
			ExtensionHandler{
				IndependentHandler: IndependentHandler{
					Type:     SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: hostMainEP,
					CommandDeps: []Dependency{{
						Name:    pnpCmdForward,
						Proxies: []string{fmt.Sprintf("pkg:$?var=services[name:%s]", proxyName)},
					}},
				},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: hostMgrEP,
			},
		},
	}))
	hostForward := func(req message.RequestInterface) message.ReplyInterface {
		return req.Ok(datatype.New().Set("message", expectMessage))
	}
	require.NoError(t, host.Route(pnpCmdForward, hostForward, DefaultHandlerCategory))

	t.Cleanup(func() {
		_ = host.Stop()
		_ = proxy.Stop()
	})

	t.Log("--- Starting front proxy (downstream not started yet) ---")
	require.NoError(t, proxy.Start())
	client := pnpProxyClient(t, proxyMainEP, pnpClientTimeout)
	t.Cleanup(func() { _ = client.Close() })

	host.SetHandshakeInterval(100 * time.Millisecond)
	host.SetHandshakeRequestTimeout(100 * time.Millisecond)

	t.Log("Only the front proxy is started; downstream is not running.")
	reply, err := pnpRequest(t, client, pnpCmdForward)
	require.NoError(t, err)
	require.False(t, reply.IsOK())
	require.Contains(t, reply.ErrorMessage(), "no outbounds")

	t.Log("Starting downstream (manager handshake on Start).")
	require.NoError(t, host.Start())
	time.Sleep(handshakeSettle)
	reply, err = pnpRequest(t, client, pnpCmdForward)
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())
	msg, err := reply.ReplyParameters().StringValue("message")
	require.NoError(t, err)
	require.Equal(t, expectMessage, msg)

	require.NoError(t, host.Stop())
	time.Sleep(handshakeSettle)
	reply, err = pnpRequest(t, client, pnpCmdForward)
	require.NoError(t, err)
	require.False(t, reply.IsOK())

	require.NoError(t, host.Start())
	time.Sleep(handshakeSettle)
	reply, err = pnpRequest(t, client, pnpCmdForward)
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())
	msg, err = reply.ReplyParameters().StringValue("message")
	require.NoError(t, err)
	require.Equal(t, expectMessage, msg)

	require.NoError(t, host.Stop())
	time.Sleep(handshakeSettle)
	reply, err = pnpRequest(t, client, pnpCmdForward)
	require.NoError(t, err)
	require.False(t, reply.IsOK())
}
