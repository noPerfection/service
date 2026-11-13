package service

/*
PnP unit 7 — front proxy with a real rear Proxy downstream (CommandDeps + manager handshake).

Depends on: pnp_chain_test.go, proxy_pnp_unit2_test.go and service_lifecycle_test.go.

Run:
  go test -count=1 -run TestPnPProxyUnit7 -v ./...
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

func TestPnPProxyUnit7(t *testing.T) {
	const (
		handshakeSettle = 1200 * time.Millisecond
		expectMessage   = "from-back-proxy"
	)

	closeTopologyHandler(t)
	t.Cleanup(func() { closeTopologyHandler(t) })

	t.Log("=== PnP unit 7: front proxy, real rear Proxy downstream ===")

	frontName := testEndpointID(t, "pnp7-proxy-front")
	rearName := testEndpointID(t, "pnp7-proxy-rear")
	rearMainEP := protocolEndpoint(t, "pnp7-proxy-rear-main", "tcp")
	rearMgrEP := protocolEndpoint(t, "pnp7-proxy-rear-mgr", "tcp")
	frontMainEP := protocolEndpoint(t, frontName+"-main", "tcp")
	frontMgrEP := protocolEndpoint(t, frontName+"-manager", "tcp")

	rearMgrPub, rearMgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	configPath := testConfigPath(t)
	hostModuleURL := lifecycleHostModuleURL(t)

	front, err := NewProxy(frontName)
	require.NoError(t, err)
	front.SetOutboundRequestOptions(pnpForwardOutboundTimeout, pnpClientAttempt)
	requireTopologyFilepath(t, front, configPath)
	setProxyMushroomURL(t, front, configPath)
	require.NoError(t, front.SetServiceConfig(Config{
		Type:      ProxyType,
		Name:      frontName,
		ModuleUrl: hostModuleURL,
		Handlers: []Handler{
			ProxyHandler{
				IndependentHandler: IndependentHandler{
					Type:     SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: frontMainEP,
				},
				Routes: []string{pnpCmdForward},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: frontMgrEP,
			},
		},
	}))
	require.NoError(t, front.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))

	rear, err := NewProxy(rearName)
	require.NoError(t, err)
	rear.SetOutboundRequestOptions(pnpForwardOutboundTimeout, pnpClientAttempt)
	requireTopologyFilepath(t, rear, configPath)
	setProxyMushroomURL(t, rear, configPath)
	require.NoError(t, rear.SetServiceConfig(Config{
		Type:      ProxyType,
		Name:      rearName,
		ModuleUrl: hostModuleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, rearMgrPub).
			Set(ManagerSecretKeyParameter, rearMgrSec),
		Handlers: []Handler{
			ProxyHandler{
				IndependentHandler: IndependentHandler{
					Type:     SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: rearMainEP,
					CommandDeps: []Dependency{{
						Name:    pnpCmdForward,
						Proxies: []string{fmt.Sprintf("pkg:$?var=services[name:%s]", frontName)},
					}},
				},
				Routes: []string{pnpCmdForward},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: rearMgrEP,
			},
		},
	}))
	rearForward := func(req ProxyRequest) ProxyReply {
		return ProxyReply{Reply: *req.Ok(datatype.New().Set("message", expectMessage)).(*Reply)}
	}
	require.NoError(t, rear.Route(pnpCmdForward, rearForward, DefaultHandlerCategory))

	t.Cleanup(func() {
		_ = rear.Stop()
		_ = front.Stop()
	})

	t.Logf("The host url is: %s,\n\trear = %s\n\tfront = %s\n", hostModuleURL, rearName, frontName)

	t.Log("--- Starting front proxy (rear not started yet) ---")
	require.NoError(t, front.Start())
	client := pnpProxyClient(t, frontMainEP, pnpClientTimeout)
	t.Cleanup(func() { _ = client.Close() })

	rear.SetHandshakeInterval(100 * time.Millisecond)
	rear.SetHandshakeRequestTimeout(100 * time.Millisecond)

	reply, err := pnpRequest(t, client, pnpCmdForward)
	require.NoError(t, err)
	require.False(t, reply.IsOK())
	require.Contains(t, reply.ErrorMessage(), "no outbounds")

	require.NoError(t, rear.Start())
	time.Sleep(handshakeSettle)
	reply, err = pnpRequest(t, client, pnpCmdForward)
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())
	msg, err := reply.ReplyParameters().StringValue("message")
	require.NoError(t, err)
	require.Equal(t, expectMessage, msg)

	require.NoError(t, rear.Stop())
	time.Sleep(handshakeSettle)
	reply, err = pnpRequest(t, client, pnpCmdForward)
	require.NoError(t, err)
	require.False(t, reply.IsOK())

	require.NoError(t, rear.Start())
	time.Sleep(handshakeSettle)
	reply, err = pnpRequest(t, client, pnpCmdForward)
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())
	msg, err = reply.ReplyParameters().StringValue("message")
	require.NoError(t, err)
	require.Equal(t, expectMessage, msg)

	require.NoError(t, rear.Stop())
	time.Sleep(handshakeSettle)
	reply, err = pnpRequest(t, client, pnpCmdForward)
	require.NoError(t, err)
	require.False(t, reply.IsOK())
}
