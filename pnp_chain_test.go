package service

/*
PnP chain tests — proxy1 (front) → proxy2 (intermediary) with a host (independent service) imitator.

Rule of thumb: proxy1 outbounds match proxy2 inbounds;

Purpose: test the proxy chain recovery after crash and restart.

Unit 4 builds on this file once chain steps pass in isolation.
Step 1: proxy 1, proxy 2 are started, and host secures inbound, outbound connections, which will initiate handshake.
Step 2: proxy chain restart
	step 1: proxy 2 stopped and started. (no change in secret keys). simply whitelist host, then secure inbound con
	step 2: proxy 1 stopped and started. (no change in secret keys). simply whitelist host, then secure outbound con
Step 3: proxy chain crash
	step 1: proxy 2 stopped, regenerated keys, started. allow host to call it, whitelist host, secure inbound con
	step 2: proxy 1 stopped, regenerated keys, started. allow host, proxy 2 to call it, whitelist host, secure outbound con

Run:
  go test -count=1 -run TestPnPChain -v ./...
*/

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	protocolClient "github.com/noPerfection/protocol/client"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/mushroom"
	topologyConfig "github.com/noPerfection/topology/config"
	"github.com/stretchr/testify/require"
)

type pnpHostImitatorFixture struct {
	ManagerURL    mushroom.TopologyURL
	Mgr           message.Endpoint
	MgrPub        string
	MgrSec        string
	HMACSecret    string
	InboundEdges  map[string]manager.EdgeConnectionMsg
	OutboundEdges map[string]manager.EdgeConnectionMsg
}

type pnpProxyFixture struct {
	Proxy      *Proxy
	Main       message.Endpoint
	Mgr        message.Endpoint
	Name       string
	MgrPub     string
	MgrSec     string
	ManagerURL mushroom.TopologyURL
	ForwardURL mushroom.TopologyURL
	HostClient *protocolClient.SyncReplierClient
}

type pnpChainFixture struct {
	configPath    string
	hostModuleURL string
	host          *pnpHostImitatorFixture
	proxy1        *pnpProxyFixture
	proxy2        *pnpProxyFixture
}

func (host *pnpHostImitatorFixture) EvaluateStatusOn(
	t *testing.T,
	dep *pnpProxyFixture,
	contextURL, serviceURL mushroom.TopologyURL,
	depStatus manager.ServiceStatusMsg,
) (manager.ServiceStatusMsg, error) {
	t.Helper()
	require.NotNil(t, dep.HostClient, "host manager client not wired for %s", dep.Name)

	depKV, err := datatype.NewFromInterface(depStatus)
	if err != nil {
		return manager.ServiceStatusMsg{}, err
	}
	reply, err := dep.HostClient.Request(&message.Request{
		Command: manager.EvaluateStatus,
		Parameters: datatype.New().
			Set("context-url", contextURL.String()).
			Set("service-url", serviceURL.String()).
			Set("dep-status", depKV),
	})
	if err != nil {
		return manager.ServiceStatusMsg{}, err
	}
	if !reply.IsOK() {
		return manager.ServiceStatusMsg{}, fmt.Errorf("%s", reply.ErrorMessage())
	}
	raw, err := reply.ReplyParameters().NestedValue("dep-status")
	if err != nil {
		return manager.ServiceStatusMsg{}, err
	}
	var status manager.ServiceStatusMsg
	if err := raw.Interface(&status); err != nil {
		return manager.ServiceStatusMsg{}, err
	}
	return status, nil
}

func pnpChainIntermediaryGreetingHandler(req ProxyRequest) ProxyReply {
	return ProxyReply{Reply: *req.Ok(datatype.New().Set("message", "greeting from proxy2")).(*Reply)}
}

func pnpProxyAllowManagerCaller(t *testing.T, dep *pnpProxyFixture, callerManagerURL mushroom.TopologyURL, callerMgrPub string) {
	t.Helper()
	allowParams := topologyConfig.Service{Parameters: datatype.New()}
	if existing, ok := dep.Proxy.serviceParams[dep.Name]; ok && existing != nil {
		if raw, err := existing.NestedValue("allowed"); err == nil {
			var allowed map[string]any
			if err := raw.Interface(&allowed); err == nil {
				allowParams.Parameters.Set("allowed", allowed)
			}
		}
	}
	callerLink := callerManagerURL.New(ServiceManagerCategory)
	mushroom.AddAllowedPublicKey(&allowParams, callerLink, callerManagerURL.ResourcePublicKey())
	if allowed, ok := allowParams.Parameters["allowed"].(map[string]any); ok {
		if managerAllowed, ok := allowed[ServiceManagerCategory].(map[string]any); ok {
			managerAllowed[callerLink.String()] = callerMgrPub
		}
	}
	require.NoError(t, dep.Proxy.SetServiceParams(allowParams.Parameters))
}

func newPnPChainFixture(t *testing.T) *pnpChainFixture {
	t.Helper()

	configPath := testConfigPath(t)
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)

	hostModuleURL := lifecycleHostModuleURL(t)
	host := newPnPHostImitatorFixture(t, &appConfig, hostModuleURL)
	proxy1 := newPnPProxyFixture(t, configPath, &appConfig, host, "pnp-chain-proxy1", "pnp-chain-p1-main", "pnp-chain-p1-mgr", hostModuleURL, pnpHelloProxyHandler)
	proxy2 := newPnPProxyFixture(t, configPath, &appConfig, host, "pnp-chain-proxy2", "pnp-chain-p2-main", "pnp-chain-p2-mgr", hostModuleURL, pnpChainIntermediaryGreetingHandler)
	require.NoError(t, appConfig.Save())
	require.NoError(t, proxy1.Proxy.topology().Reload())
	require.NoError(t, proxy2.Proxy.topology().Reload())

	host.InboundEdges = map[string]manager.EdgeConnectionMsg{
		proxy2.ForwardURL.String(): {
			Status: manager.STATUS_ROUTE_UNSET,
			DepURL: proxy1.ForwardURL.String(),
		},
	}
	host.OutboundEdges = map[string]manager.EdgeConnectionMsg{
		proxy1.ForwardURL.String(): {
			Status: manager.STATUS_ROUTE_UNSET,
			DepURL: proxy2.ForwardURL.String(),
		},
	}

	t.Cleanup(func() {
		if proxy1.Proxy != nil {
			_ = proxy1.Proxy.Stop()
		}
		if proxy2.Proxy != nil {
			_ = proxy2.Proxy.Stop()
		}
		requireIsolatedTopologyHandler(t)
	})

	return &pnpChainFixture{
		configPath:    configPath,
		hostModuleURL: hostModuleURL,
		host:          host,
		proxy1:        proxy1,
		proxy2:        proxy2,
	}
}

func pnpChainSecureOutboundConOnProxy1(t *testing.T, fx *pnpChainFixture) {
	t.Helper()
	t.Log("Host: SecureOutboundCon on proxy1 (manager outbound-con + forward route outbounds) in the host context.")
	serviceLink, err := fx.proxy2.Proxy.topology().GetLink(fx.proxy2.Name)
	require.NoError(t, err)
	proxy2Manager, err := mushroom.As(serviceLink, ServiceManagerCategory)
	require.NoError(t, err)
	contextURL := fx.host.ManagerURL.String()
	outboundCons := datatype.New().Set(proxy2Manager.String(), datatype.New().
		Set("public-key", fx.proxy2.MgrPub).
		Set("source-url", fx.proxy1.ManagerURL.String()).
		Set("target-url", proxy2Manager.String()))
	// Route edges: same shape as host.OutboundEdges — proxy1 forward → proxy2 forward.
	outbounds := datatype.New().Set(fx.proxy1.ForwardURL.String(), datatype.New().
		Set("source-url", fx.proxy1.ForwardURL.String()).
		Set("target-url", fx.proxy2.ForwardURL.String()))

	require.NotNil(t, fx.proxy1.HostClient, "proxy1 manager client not wired")
	require.NoError(t, fx.proxy1.HostClient.Whitelist(manager.SecureOutboundCon, fx.host.HMACSecret))

	reply, err := fx.proxy1.HostClient.Request(&message.Request{
		Command: manager.SecureOutboundCon,
		Parameters: datatype.New().
			Set("context-url", contextURL).
			Set("service-url", contextURL).
			Set("outbound-cons", outboundCons).
			Set("outbounds", outbounds),
	})
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())
}

func pnpChainEvaluateInboundEdge(
	t *testing.T,
	fx *pnpChainFixture,
	dep *pnpProxyFixture,
	routeKey string,
	expectedStatus string,
	assertMsg string,
) {
	t.Helper()
	status, err := fx.host.EvaluateStatusOn(t, dep, fx.host.ManagerURL, fx.host.ManagerURL, manager.ServiceStatusMsg{
		InboundEdges: fx.host.InboundEdges,
	})
	require.NoError(t, err)
	edge, ok := status.InboundEdges[routeKey]
	require.True(t, ok, "missing inbound edge %s in dep-status", routeKey)
	require.Equal(t, expectedStatus, edge.Status, assertMsg)
	t.Logf("OK: inbound edge on %s status=%s", dep.Name, edge.Status)
}

func pnpChainEvaluateOutboundEdge(
	t *testing.T,
	fx *pnpChainFixture,
	dep *pnpProxyFixture,
	routeKey string,
	expectedStatus string,
	assertMsg string,
) {
	t.Helper()
	status, err := fx.host.EvaluateStatusOn(t, dep, fx.host.ManagerURL, fx.host.ManagerURL, manager.ServiceStatusMsg{
		OutboundEdges: fx.host.OutboundEdges,
	})
	require.NoError(t, err)
	edge, ok := status.OutboundEdges[routeKey]
	require.True(t, ok, "missing outbound edge %s in dep-status", routeKey)
	require.Equal(t, expectedStatus, edge.Status, assertMsg)
	t.Logf("OK: outbound edge on %s status=%s", dep.Name, edge.Status)
}

func pnpChainRequireClientRequestSuccess(t *testing.T, client *protocolClient.SyncReplierClient) {
	t.Helper()
	client.Timeout(pnpClientTimeout)
	reply, err := pnpRequest(t, client, pnpCmdForward)
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())
	msg, err := reply.ReplyParameters().StringValue("message")
	require.NoError(t, err)
	require.Equal(t, "greeting from proxy2", msg)
}

func pnpChainSecureInboundConOnProxy2(t *testing.T, fx *pnpChainFixture) {
	t.Helper()
	t.Log("Proxy2 manager: SecureInboundCon on proxy1 manager.")
	contextURL := fx.host.ManagerURL.String()
	inboundRouteKey := fx.proxy2.ManagerURL.New(ServiceManagerCategory).String()
	inboundCons := datatype.New().Set(inboundRouteKey, datatype.New().
		Set("public-key", fx.proxy1.MgrPub).
		Set("source-url", fx.proxy2.ManagerURL.String()).
		Set("target-url", fx.proxy1.ManagerURL.String()).
		Set("endpoint-id", fx.proxy1.Mgr.Id).
		Set("endpoint-port", strconv.FormatUint(uint64(fx.proxy1.Mgr.Port), 10)))
	inbounds := datatype.New().Set(fx.proxy2.ForwardURL.String(), datatype.New().
		Set("source-url", fx.proxy2.ForwardURL.String()).
		Set("target-url", fx.proxy1.ForwardURL.String()))

	require.NotNil(t, fx.proxy2.HostClient, "proxy2 manager client to proxy1 not wired")

	reply, err := fx.proxy2.HostClient.Request(&message.Request{
		Command: manager.SecureInboundCon,
		Parameters: datatype.New().
			Set("context-url", contextURL).
			Set("service-url", contextURL).
			Set("inbound-cons", inboundCons).
			Set("inbounds", inbounds),
	})
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())
}

// func TestPnPChainTwoProxiesStep1SecureInboundThenEvaluateUnset(t *testing.T) {
// 	t.Log("=== PnP chain step 1: proxy1→proxy2 SecureInboundCon, inbound edge still route-unset ===")

// 	fx := newPnPChainFixture(t)
// 	handshakeInterval := 100 * time.Millisecond
// 	handshakeRequestTimeout := 100 * time.Millisecond

// 	t.Log("Proxy1 allows proxy2 and host; proxy2 allows host on managers, then start both proxies.")
// 	pnpProxyAllowManagerCaller(t, fx.proxy1, fx.proxy2.ManagerURL, fx.proxy2.MgrPub)
// 	pnpProxyAllowManagerCaller(t, fx.proxy1, fx.host.ManagerURL, fx.host.MgrPub)
// 	pnpProxyAllowManagerCaller(t, fx.proxy2, fx.host.ManagerURL, fx.host.MgrPub)
// 	require.NoError(t, fx.proxy1.Proxy.Start())
// 	fx.proxy2.Proxy.SetHandshakeInterval(handshakeInterval)
// 	fx.proxy2.Proxy.SetHandshakeRequestTimeout(handshakeRequestTimeout)
// 	require.NoError(t, fx.proxy2.Proxy.Start())

// 	forwardClient := pnpProxyClient(t, fx.proxy1.Main, handshakeInterval)
// 	t.Cleanup(func() {
// 		_ = forwardClient.Close()
// 	})

// 	pnpRequestSignedWhitelistCaller(t, fx.host.MgrSec, fx.host.ManagerURL, fx.host.HMACSecret, fx.proxy1.HostClient)
// 	pnpRequestSignedWhitelistCaller(t, fx.host.MgrSec, fx.host.ManagerURL, fx.host.HMACSecret, fx.proxy2.HostClient)

// 	routeKey := fx.proxy2.ForwardURL.String()
// 	outboundRouteKey := fx.proxy1.ForwardURL.String()

// 	pnpChainEvaluateInboundEdge(t, fx, fx.proxy2, routeKey, manager.STATUS_ROUTE_NOT_FOUND,
// 		"proxy2→proxy1 inbound edge should be route-not-found on proxy2 before SecureInboundCon")
// 	pnpChainEvaluateOutboundEdge(t, fx, fx.proxy1, outboundRouteKey, manager.STATUS_ROUTE_NOT_FOUND,
// 		"proxy1→proxy2 outbound edge should be route-not-found on proxy1 before SecureInboundCon")

// 	t.Log("Forward to proxy1 before inbound/outbound cons — expect failed reply (no outbounds).")
// 	pnpRequireForwardNoOutbounds(t, forwardClient)

// 	pnpChainSecureInboundConOnProxy2(t, fx)
// 	pnpChainSecureOutboundConOnProxy1(t, fx)

// 	t.Log("Forward after SecureInboundCon but before handshake completes — expect no outbounds.")
// 	pnpRequireForwardNoOutbounds(t, forwardClient)

// 	pnpChainEvaluateInboundEdge(t, fx, fx.proxy2, routeKey, manager.STATUS_ROUTE_UNSET,
// 		"proxy2→proxy1 inbound edge should stay route-unset until the chain completes handshake")
// 	pnpChainEvaluateOutboundEdge(t, fx, fx.proxy1, outboundRouteKey, manager.STATUS_ROUTE_UNSET,
// 		"proxy1→proxy2 outbound edge should be route-unset on proxy1 after SecureInboundCon")

// 	time.Sleep(500 * time.Millisecond)
// 	pnpChainEvaluateInboundEdge(t, fx, fx.proxy2, routeKey, manager.STATUS_ROUTE_SECURED,
// 		"proxy2→proxy1 inbound edge should be route-secured after the handshake interval")
// 	pnpChainEvaluateOutboundEdge(t, fx, fx.proxy1, outboundRouteKey, manager.STATUS_ROUTE_SECURED,
// 		"proxy1→proxy2 outbound edge on proxy1 should be route-secured after the handshake interval")

// 	t.Log("Forward proxy1→proxy2 after routes are secured — expect greeting from proxy2.")
// 	pnpChainRequireClientRequestSuccess(t, forwardClient)
// 	t.Log("OK: chain forward returned greeting from proxy2.")
// }

func TestPnPChainRecoveryAfterRestart(t *testing.T) {
	t.Log("=== PnP chain: secure chain, forward, recovery after proxy restart (same keys) ===")

	fx := newPnPChainFixture(t)
	handshakeInterval := 100 * time.Millisecond
	handshakeRequestTimeout := 100 * time.Millisecond

	t.Log("Proxy1 allows proxy2 and host; proxy2 allows host on managers, then start both proxies.")
	pnpProxyAllowManagerCaller(t, fx.proxy1, fx.proxy2.ManagerURL, fx.proxy2.MgrPub)
	pnpProxyAllowManagerCaller(t, fx.proxy1, fx.host.ManagerURL, fx.host.MgrPub)
	pnpProxyAllowManagerCaller(t, fx.proxy2, fx.host.ManagerURL, fx.host.MgrPub)
	require.NoError(t, fx.proxy1.Proxy.Start())
	fx.proxy2.Proxy.SetHandshakeInterval(handshakeInterval)
	fx.proxy2.Proxy.SetHandshakeRequestTimeout(handshakeRequestTimeout)
	require.NoError(t, fx.proxy2.Proxy.Start())

	forwardClient := pnpProxyClient(t, fx.proxy1.Main, handshakeInterval)
	t.Cleanup(func() {
		_ = forwardClient.Close()
	})

	pnpRequestSignedWhitelistCaller(t, fx.host.MgrSec, fx.host.ManagerURL, fx.host.HMACSecret, fx.proxy1.HostClient)
	pnpRequestSignedWhitelistCaller(t, fx.host.MgrSec, fx.host.ManagerURL, fx.host.HMACSecret, fx.proxy2.HostClient)

	pnpChainSecureInboundConOnProxy2(t, fx)
	pnpChainSecureOutboundConOnProxy1(t, fx)

	time.Sleep(2 * time.Second)
	t.Log("Client request to proxy1 main after routes are secured — expect OK reply.")
	pnpChainRequireClientRequestSuccess(t, forwardClient)
	t.Log("OK: client request succeeded.")

	t.Run("proxy2_restart", func(t *testing.T) {
		t.Log("Restart intermediary proxy2: client request must fail while down, then Start proxy2, re-whitelist and SecureInboundCon.")
		require.NoError(t, fx.proxy2.Proxy.Stop())
		pnpRequireForwardOutboundRequestTimeout(t, forwardClient)

		fx.proxy2.Proxy.SetHandshakeInterval(handshakeInterval)
		fx.proxy2.Proxy.SetHandshakeRequestTimeout(handshakeRequestTimeout)
		require.NoError(t, fx.proxy2.Proxy.Start())
		pnpRequestSignedWhitelistCaller(t, fx.host.MgrSec, fx.host.ManagerURL, fx.host.HMACSecret, fx.proxy2.HostClient)
		pnpChainSecureInboundConOnProxy2(t, fx)

		time.Sleep(1200 * time.Millisecond)
		pnpChainRequireClientRequestSuccess(t, forwardClient)
	})

	t.Run("proxy1_restart", func(t *testing.T) {
		t.Log("Restart front proxy1: client request must fail while down; proxy2 must not stay secured; Start proxy1 and recover the chain.")
		require.NoError(t, fx.proxy1.Proxy.Stop())
		pnpRequireForwardClientTimeout(t, forwardClient)

		// the service takes up to
		time.Sleep(3 * time.Second)

		routeKey := fx.proxy2.ForwardURL.String()
		inboundConKey := fx.proxy2.ManagerURL.New(ServiceManagerCategory).String()
		status, err := fx.host.EvaluateStatusOn(t, fx.proxy2, fx.host.ManagerURL, fx.host.ManagerURL, manager.ServiceStatusMsg{
			InboundEdges: fx.host.InboundEdges,
			InboundCons: map[string]manager.EdgeConnectionMsg{
				inboundConKey: {
					Status: manager.STATUS_MANAGER_UNSET,
					DepURL: fx.proxy1.ManagerURL.String(),
				},
			},
		})
		require.NoError(t, err)
		edge, ok := status.InboundEdges[routeKey]
		require.True(t, ok, "missing inbound edge %s", routeKey)
		inboundCon, ok := status.InboundCons[inboundConKey]

		t.Logf("proxy2 inbound edge status after proxy1 restart (down): %s", edge.Status)
		t.Logf("proxy2 inbound con status after proxy1 restart (down): %s", inboundCon.Status)

		require.True(t, ok, "missing inbound con %s", inboundConKey)
		require.Equal(t, manager.STATUS_MANAGER_ERR, inboundCon.Status,
			"proxy2 inbound con while proxy1 is down (got %q)", inboundCon.Status)

		require.Equal(t, manager.STATUS_ROUTE_ERR, edge.Status,
			"proxy2 inbound edge while proxy1 is down (got %q)", edge.Status)

		require.NoError(t, fx.proxy1.Proxy.Start())
		pnpRequestSignedWhitelistCaller(t, fx.host.MgrSec, fx.host.ManagerURL, fx.host.HMACSecret, fx.proxy1.HostClient)
		pnpChainSecureOutboundConOnProxy1(t, fx)

		time.Sleep(2 * time.Second)

		status, err = fx.host.EvaluateStatusOn(t, fx.proxy2, fx.host.ManagerURL, fx.host.ManagerURL, manager.ServiceStatusMsg{
			InboundEdges: fx.host.InboundEdges,
			InboundCons: map[string]manager.EdgeConnectionMsg{
				inboundConKey: {
					Status: manager.STATUS_MANAGER_UNSET,
					DepURL: fx.proxy1.ManagerURL.String(),
				},
			},
		})
		require.NoError(t, err)
		edge, ok = status.InboundEdges[routeKey]
		require.True(t, ok, "missing inbound edge %s", routeKey)
		inboundCon, ok = status.InboundCons[inboundConKey]

		t.Logf("proxy2 inbound edge status after proxy1 restart (up): %s", edge.Status)
		t.Logf("proxy2 inbound con status after proxy1 restart (up): %s", inboundCon.Status)

		pnpChainRequireClientRequestSuccess(t, forwardClient)
	})
}

func TestPnPChainCrashRecoveryRegeneratedKeys(t *testing.T) {
	t.Log("=== PnP chain: crash recovery — reinstantiate proxy with new manager keys (same name/ports) ===")

	fx := newPnPChainFixture(t)
	handshakeInterval := 100 * time.Millisecond
	handshakeRequestTimeout := 100 * time.Millisecond

	t.Log("Proxy1 allows proxy2 and host; proxy2 allows host on managers, then start both proxies.")
	pnpProxyAllowManagerCaller(t, fx.proxy1, fx.proxy2.ManagerURL, fx.proxy2.MgrPub)
	pnpProxyAllowManagerCaller(t, fx.proxy1, fx.host.ManagerURL, fx.host.MgrPub)
	pnpProxyAllowManagerCaller(t, fx.proxy2, fx.host.ManagerURL, fx.host.MgrPub)
	require.NoError(t, fx.proxy1.Proxy.Start())
	fx.proxy2.Proxy.SetHandshakeInterval(handshakeInterval)
	fx.proxy2.Proxy.SetHandshakeRequestTimeout(handshakeRequestTimeout)
	require.NoError(t, fx.proxy2.Proxy.Start())

	forwardClient := pnpProxyClient(t, fx.proxy1.Main, handshakeInterval)
	t.Cleanup(func() {
		_ = forwardClient.Close()
	})

	pnpRequestSignedWhitelistCaller(t, fx.host.MgrSec, fx.host.ManagerURL, fx.host.HMACSecret, fx.proxy1.HostClient)
	pnpRequestSignedWhitelistCaller(t, fx.host.MgrSec, fx.host.ManagerURL, fx.host.HMACSecret, fx.proxy2.HostClient)

	pnpChainSecureInboundConOnProxy2(t, fx)
	pnpChainSecureOutboundConOnProxy1(t, fx)

	time.Sleep(2 * time.Second)
	t.Log("Client request to proxy1 main after routes are secured — expect OK reply.")
	pnpChainRequireClientRequestSuccess(t, forwardClient)
	t.Log("OK: client request succeeded.")

	t.Run("proxy2_crash", func(t *testing.T) {
		t.Log("Proxy2 crash: reinstantiate with new keys, re-allow callers, SecureInboundCon, forward should succeed.")
		require.NoError(t, fx.proxy2.Proxy.Stop())
		pnpRequireForwardOutboundRequestTimeout(t, forwardClient)

		time.Sleep(2 * time.Second)
		appConfig, err := topologyConfig.Load(fx.configPath)
		require.NoError(t, err)
		fx.proxy2 = pnpRenewProxy(t, fx.configPath, &appConfig, fx.host, fx.proxy2, fx.hostModuleURL, pnpChainIntermediaryGreetingHandler)
		pnpProxyAllowManagerCaller(t, fx.proxy2, fx.host.ManagerURL, fx.host.MgrPub)
		fx.proxy2.Proxy.SetHandshakeInterval(handshakeInterval)
		fx.proxy2.Proxy.SetHandshakeRequestTimeout(handshakeRequestTimeout)
		require.NoError(t, fx.proxy2.Proxy.Start())
		require.Equal(t, fx.proxy2.MgrPub, fx.proxy2.Proxy.manager.PublicKey())
		pnpRequestSignedWhitelistCaller(t, fx.host.MgrSec, fx.host.ManagerURL, fx.host.HMACSecret, fx.proxy2.HostClient)

		routeKey := fx.proxy2.ForwardURL.String()
		inboundConKey := fx.proxy2.ManagerURL.New(ServiceManagerCategory).String()
		outboundRouteKey := fx.proxy1.ForwardURL.String()
		outboundConKey := fx.proxy2.ManagerURL.New(ServiceManagerCategory).String()

		status, err := fx.host.EvaluateStatusOn(t, fx.proxy2, fx.host.ManagerURL, fx.host.ManagerURL, manager.ServiceStatusMsg{
			InboundEdges: fx.host.InboundEdges,
			InboundCons: map[string]manager.EdgeConnectionMsg{
				inboundConKey: {
					Status: manager.STATUS_MANAGER_UNSET,
					DepURL: fx.proxy1.ManagerURL.String(),
				},
			},
		})
		require.NoError(t, err)
		inboundCon, ok := status.InboundCons[inboundConKey]
		require.True(t, ok, "missing inbound con %s", inboundConKey)
		edge, ok := status.InboundEdges[routeKey]
		require.True(t, ok, "missing inbound edge %s", routeKey)
		require.Equal(t, manager.STATUS_MANAGER_NOT_FOUND, inboundCon.Status,
			"proxy2 inbound con before Secure* after crash renew (got %q)", inboundCon.Status)
		require.Equal(t, manager.STATUS_ROUTE_NOT_FOUND, edge.Status,
			"proxy2 inbound edge before Secure* after crash renew (got %q)", edge.Status)

		p1AfterProxy2Renew, err := fx.host.EvaluateStatusOn(t, fx.proxy1, fx.host.ManagerURL, fx.host.ManagerURL, manager.ServiceStatusMsg{
			OutboundEdges: fx.host.OutboundEdges,
			OutboundCons: map[string]manager.EdgeConnectionMsg{
				outboundConKey: {
					Status: manager.STATUS_MANAGER_UNSET,
					DepURL: fx.proxy2.ManagerURL.String(),
				},
			},
		})
		require.NoError(t, err)
		p1OutboundCon, ok := p1AfterProxy2Renew.OutboundCons[outboundConKey]
		require.True(t, ok, "missing proxy1 outbound con %s", outboundConKey)
		p1OutboundEdge, ok := p1AfterProxy2Renew.OutboundEdges[outboundRouteKey]
		require.True(t, ok, "missing proxy1 outbound edge %s", outboundRouteKey)
		require.Equal(t, manager.STATUS_MANAGER_SECURED, p1OutboundCon.Status,
			"proxy1 outbound con after proxy2 renew (before Secure* on new proxy2) (got %q)", p1OutboundCon.Status)
		require.Equal(t, manager.STATUS_ROUTE_SECURED, p1OutboundEdge.Status,
			"proxy1 outbound edge after proxy2 renew (before Secure* on new proxy2) (got %q)", p1OutboundEdge.Status)

		pnpChainSecureInboundConOnProxy2(t, fx)
		pnpChainSecureOutboundConOnProxy1(t, fx) // resets the status of the outbounds to re-establish them.

		p1AfterSecure, err := fx.host.EvaluateStatusOn(t, fx.proxy1, fx.host.ManagerURL, fx.host.ManagerURL, manager.ServiceStatusMsg{
			OutboundEdges: fx.host.OutboundEdges,
			OutboundCons: map[string]manager.EdgeConnectionMsg{
				outboundConKey: {
					Status: manager.STATUS_MANAGER_UNSET,
					DepURL: fx.proxy2.ManagerURL.String(),
				},
			},
		})
		require.NoError(t, err)
		p1OutboundCon, ok = p1AfterSecure.OutboundCons[outboundConKey]
		require.True(t, ok, "missing proxy1 outbound con %s after Secure*", outboundConKey)
		p1OutboundEdge, ok = p1AfterSecure.OutboundEdges[outboundRouteKey]
		require.True(t, ok, "missing proxy1 outbound edge %s after Secure*", outboundRouteKey)
		t.Logf("proxy1 outbound con after Secure*: %q (expect %s)", p1OutboundCon.Status, manager.STATUS_MANAGER_WAITING)
		t.Logf("proxy1 outbound edge after Secure*: %q (expect %s)", p1OutboundEdge.Status, manager.STATUS_ROUTE_WAITING)
		require.Equal(t, manager.STATUS_MANAGER_WAITING, p1OutboundCon.Status,
			"proxy1 outbound con after Secure* (got %q)", p1OutboundCon.Status)
		require.Equal(t, manager.STATUS_ROUTE_UNSET, p1OutboundEdge.Status,
			"proxy1 outbound edge (route) after Secure* (got %q)", p1OutboundEdge.Status)

		time.Sleep(500 * time.Millisecond)

		p1AfterHandshake, err := fx.host.EvaluateStatusOn(t, fx.proxy1, fx.host.ManagerURL, fx.host.ManagerURL, manager.ServiceStatusMsg{
			OutboundEdges: fx.host.OutboundEdges,
			OutboundCons: map[string]manager.EdgeConnectionMsg{
				outboundConKey: {
					Status: manager.STATUS_MANAGER_UNSET,
					DepURL: fx.proxy2.ManagerURL.String(),
				},
			},
		})
		require.NoError(t, err)
		p1OutboundCon, ok = p1AfterHandshake.OutboundCons[outboundConKey]
		require.True(t, ok, "missing proxy1 outbound con %s after handshake sleep", outboundConKey)
		p1OutboundEdge, ok = p1AfterHandshake.OutboundEdges[outboundRouteKey]
		require.True(t, ok, "missing proxy1 outbound edge %s after handshake sleep", outboundRouteKey)
		require.Equal(t, manager.STATUS_MANAGER_SECURED, p1OutboundCon.Status,
			"proxy1 outbound con after handshake sleep (got %q)", p1OutboundCon.Status)
		require.Equal(t, manager.STATUS_ROUTE_SECURED, p1OutboundEdge.Status,
			"proxy1 outbound edge after handshake sleep (got %q)", p1OutboundEdge.Status)

		status, err = fx.host.EvaluateStatusOn(t, fx.proxy2, fx.host.ManagerURL, fx.host.ManagerURL, manager.ServiceStatusMsg{
			InboundEdges: fx.host.InboundEdges,
			InboundCons: map[string]manager.EdgeConnectionMsg{
				inboundConKey: {
					Status: manager.STATUS_MANAGER_UNSET,
					DepURL: fx.proxy1.ManagerURL.String(),
				},
			},
		})
		require.NoError(t, err)
		inboundCon, ok = status.InboundCons[inboundConKey]
		require.True(t, ok, "missing inbound con %s", inboundConKey)
		edge, ok = status.InboundEdges[routeKey]
		require.True(t, ok, "missing inbound edge %s", routeKey)
		require.Equal(t, manager.STATUS_MANAGER_SECURED, inboundCon.Status,
			"proxy2 inbound con after forward succeeds (got %q)", inboundCon.Status)
		require.Equal(t, manager.STATUS_ROUTE_SECURED, edge.Status,
			"proxy2 inbound edge after forward succeeds (got %q)", edge.Status)

		pnpChainRequireClientRequestSuccess(t, forwardClient)
	})

	t.Run("proxy1_crash", func(t *testing.T) {
		t.Log("Proxy1 crash: reinstantiate with new keys; proxy2 should show err then recover after SecureOutboundCon.")

		require.NoError(t, fx.proxy1.Proxy.Stop())
		pnpRequireForwardClientTimeout(t, forwardClient)

		routeKey := fx.proxy2.ForwardURL.String()
		inboundConKey := fx.proxy2.ManagerURL.New(ServiceManagerCategory).String()
		// Give proxy2's background handshake time to probe proxy1 and clear disconnected status
		// (same idea as proxy1_restart in TestPnPChainRecoveryAfterRestart).
		time.Sleep(4 * time.Second)

		status, err := fx.host.EvaluateStatusOn(t, fx.proxy2, fx.host.ManagerURL, fx.host.ManagerURL, manager.ServiceStatusMsg{
			InboundEdges: fx.host.InboundEdges,
			InboundCons: map[string]manager.EdgeConnectionMsg{
				inboundConKey: {
					Status: manager.STATUS_MANAGER_UNSET,
					DepURL: fx.proxy1.ManagerURL.String(),
				},
			},
		})
		require.NoError(t, err)
		edge, ok := status.InboundEdges[routeKey]
		require.True(t, ok, "missing inbound edge %s", routeKey)
		inboundCon, ok := status.InboundCons[inboundConKey]
		require.True(t, ok, "missing inbound con %s", inboundConKey)
		require.Equal(t, manager.STATUS_MANAGER_ERR, inboundCon.Status,
			"proxy2 inbound con after proxy1 crash (got %q)", inboundCon.Status)
		require.Equal(t, manager.STATUS_ROUTE_ERR, edge.Status,
			"proxy2 inbound edge after proxy1 crash (got %q)", edge.Status)

		appConfig, err := topologyConfig.Load(fx.configPath)
		require.NoError(t, err)
		fx.proxy1 = pnpRenewProxy(t, fx.configPath, &appConfig, fx.host, fx.proxy1, fx.hostModuleURL, pnpHelloProxyHandler)
		require.NoError(t, appConfig.Save())
		require.NoError(t, fx.proxy2.Proxy.topology().Reload())

		pnpProxyAllowManagerCaller(t, fx.proxy1, fx.host.ManagerURL, fx.host.MgrPub)
		pnpProxyAllowManagerCaller(t, fx.proxy2, fx.proxy1.ManagerURL, fx.proxy1.MgrPub)
		require.NoError(t, fx.proxy1.Proxy.Start())
		fx.proxy1.Proxy.SetHandshakeInterval(handshakeInterval)
		fx.proxy1.Proxy.SetHandshakeRequestTimeout(handshakeRequestTimeout)

		pnpRequestSignedWhitelistCaller(t, fx.host.MgrSec, fx.host.ManagerURL, fx.host.HMACSecret, fx.proxy1.HostClient)
		pnpChainSecureOutboundConOnProxy1(t, fx)

		time.Sleep(500 * time.Millisecond)
		pnpChainRequireClientRequestSuccess(t, forwardClient)
	})
}
