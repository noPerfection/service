package service

/*
PnP unit 4 — same chain as unit 3 with a real Proxy for proxy2
Host is topology-only (imitated manager). Front and proxy2 are started Proxy services.

Chain handshake steps are debugged incrementally in pnp_chain_test.go before relying on this test.

Purpose: increment on unit 3 — two proxies, front and intermediary proxy2 that terminates the chain.
This time, proxy 2 is a real Proxy service.

Depends on: pnp_chain_test.go, proxy_pnp_unit3_test.go and service_lifecycle_test.go.

Handshake under test:
  • Host independent → proxy2: WhitelistCaller on proxy2 manager, then SecureInboundCon + inbound edges on proxy2.
  • Host independent → front (proxy1): WhitelistCaller, then SecureOutboundCon + outbound edges.
  • Proxy2.Start() runs manager.Handshake(); the outbound on the front secures the inbound edge on proxy2.

step_1: forward fails;
step_2: start proxy2; host SecureInboundCon on proxy2 and SecureOutboundCon on the front; EvaluateStatus until the inbound edge on proxy2 and the outbound edge on the front are route-secured; forward succeeds.
step_3: crash scenarios (re-run proxy2 start + host inbound and outbound handshake as needed).

Run:
go test -count=1 -run TestPnPProxyUnit4 -v ./...
*/

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/mushroom"
	topologyConfig "github.com/noPerfection/topology/config"
	"github.com/stretchr/testify/require"
)

type pnpManagedFixture4 struct {
	pnpManagedFixture3
	proxy2    *Proxy
	proxy2Mgr message.Endpoint
	hostMgr   message.Endpoint
}

func pnpUnit4Proxy2ChainTerminalHandler(req ProxyRequest) ProxyReply {
	return ProxyReply{Reply: *req.Ok(datatype.New().Set("message", "from-proxy2-chain")).(*Reply)}
}

func pnpUnit4LoadManagerEndpoint(t *testing.T, configPath, serviceName string) message.Endpoint {
	t.Helper()
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	handlerURL := fmt.Sprintf("*pkg:$?var=services[name:%s]&category=%s", serviceName, ServiceManagerCategory)
	h, err := appConfig.GetHandler(handlerURL)
	require.NoError(t, err)
	indep, ok := h.AsIndependentHandler()
	require.True(t, ok)
	return indep.Endpoint
}

func pnpUnit4LoadProxy2ManagerEndpoint(t *testing.T, configPath, proxy2Name string) message.Endpoint {
	t.Helper()
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	handlerURL := fmt.Sprintf("*pkg:$?var=services[name:%s]&category=%s", proxy2Name, ServiceManagerCategory)
	h, err := appConfig.GetHandler(handlerURL)
	require.NoError(t, err)
	indep, ok := h.AsIndependentHandler()
	require.True(t, ok)
	return indep.Endpoint
}

func pnpUnit4WhitelistHostOnProxy2(t *testing.T, fx *pnpManagedFixture4) {
	t.Helper()
	t.Log("Imitate host manager: WhitelistCaller on proxy2 manager.")
	client := pnpHostManagerClient(t, fx.proxy2Mgr, fx.proxy2MgrPub, fx.hostMgrSec, "", "")
	defer func() { _ = client.Close() }()
	pnpRequestSignedWhitelistCaller(t, fx.hostMgrSec, fx.hostManagerURL, fx.hmacSecret, client)
}

func pnpUnit4HostSecureInboundToProxy2(t *testing.T, fx *pnpManagedFixture4) {
	t.Helper()
	t.Log("Imitate host manager: SecureInboundCon + inbound edges on proxy2 manager.")
	contextURL := fx.hostManagerURL.String()
	frontManagerURL, err := mushroom.As("*pkg:$?var=services[name:"+fx.proxy.name+"]", ServiceManagerCategory)
	require.NoError(t, err)
	inboundRouteKey := fx.proxy2ManagerURL.String()
	inboundCons := datatype.New().Set(inboundRouteKey, datatype.New().
		Set("public-key", fx.proxy.manager.PublicKey()).
		Set("source-url", fx.proxy2ManagerURL.String()).
		Set("target-url", frontManagerURL.String()).
		Set("endpoint-id", fx.proxyMgr.Id).
		Set("endpoint-port", strconv.FormatUint(uint64(fx.proxyMgr.Port), 10)))
	inbounds := datatype.New().Set(fx.proxy2ForwardURL.String(), datatype.New().
		Set("source-url", fx.proxy2ForwardURL.String()).
		Set("target-url", fx.frontForwardURL.String()))

	client := pnpHostManagerClient(t, fx.proxy2Mgr, fx.proxy2MgrPub, fx.hostMgrSec, fx.hmacSecret, manager.SecureInboundCon)
	defer func() { _ = client.Close() }()

	reply, err := client.Request(&message.Request{
		Command: manager.SecureInboundCon,
		Parameters: datatype.New().
			Set("context-url", contextURL).
			Set("service-url", fx.hostManagerURL.String()).
			Set("inbound-cons", inboundCons).
			Set("inbounds", inbounds),
	})
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())

	depURL := fx.proxy2ForwardURL.String()
	rawKeys, err := reply.ReplyParameters().NestedValue(manager.InboundPublicKeys)
	require.NoError(t, err)
	inboundPublicKeys := map[string]string{}
	require.NoError(t, rawKeys.Interface(&inboundPublicKeys))
	pub, ok := inboundPublicKeys[depURL]
	require.True(t, ok, "missing %s for inbound edge dep %s", manager.InboundPublicKeys, depURL)
	require.NotEmpty(t, pub)
	t.Logf("OK: inbound public key for %s is %s.", depURL, pub)
	fx.proxy2MainPub = pub
}

func pnpUnit4HostEvaluateStatusOnProxy2(t *testing.T, fx *pnpManagedFixture4, depStatus manager.ServiceStatusMsg) (manager.ServiceStatusMsg, error) {
	t.Helper()
	depKV, err := datatype.NewFromInterface(depStatus)
	if err != nil {
		return manager.ServiceStatusMsg{}, err
	}
	client := pnpHostManagerClient(t, fx.proxy2Mgr, fx.proxy2MgrPub, fx.hostMgrSec, fx.hmacSecret, manager.EvaluateStatus)
	defer func() { _ = client.Close() }()
	reply, err := client.Request(&message.Request{
		Command: manager.EvaluateStatus,
		Parameters: datatype.New().
			Set("context-url", fx.hostManagerURL.String()).
			Set("service-url", fx.hostManagerURL.String()).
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

func pnpUnit4WaitHostInboundEdgeSecuredOnProxy2(t *testing.T, fx *pnpManagedFixture4) {
	t.Helper()
	routeKey := fx.proxy2ForwardURL.String()
	frontManagerURL, err := mushroom.As("*pkg:$?var=services[name:"+fx.proxy.name+"]", ServiceManagerCategory)
	require.NoError(t, err)
	inboundConKey := fx.proxy2ManagerURL.String()

	t.Log("Imitate host manager: EvaluateStatus on proxy2 for inbound con + edge (front→proxy2) after handshake.")
	depStatus := manager.ServiceStatusMsg{
		InboundEdges: map[string]manager.EdgeConnectionMsg{
			routeKey: {
				Status: manager.STATUS_ROUTE_UNSET,
				DepURL: fx.frontForwardURL.String(),
			},
		},
		InboundCons: map[string]manager.EdgeConnectionMsg{
			inboundConKey: {
				Status: manager.STATUS_MANAGER_UNSET,
				DepURL: frontManagerURL.String(),
			},
		},
	}

	time.Sleep(600 * time.Millisecond)

	status, err := pnpUnit4HostEvaluateStatusOnProxy2(t, fx, depStatus)
	require.NoError(t, err)
	inboundCon, ok := status.InboundCons[inboundConKey]
	require.True(t, ok, "missing inbound con %s in evaluate-status reply", inboundConKey)
	require.Equal(t, manager.STATUS_MANAGER_SECURED, inboundCon.Status,
		"proxy2 inbound con (got %q) at %s", inboundCon.Status, inboundCon.DepURL)
	edge, ok := status.InboundEdges[routeKey]
	require.True(t, ok, "missing inbound edge %s in evaluate-status reply", routeKey)
	require.Equal(t, manager.STATUS_ROUTE_SECURED, edge.Status,
		"proxy2 inbound edge (got %q)", edge.Status)
	t.Logf("OK: inbound con %s is %s; inbound edge %s is %s.", inboundConKey, inboundCon.Status, routeKey, edge.Status)
}

func pnpUnit4HostEvaluateStatusOnProxy1(t *testing.T, fx *pnpManagedFixture4, depStatus manager.ServiceStatusMsg) (manager.ServiceStatusMsg, error) {
	t.Helper()
	depKV, err := datatype.NewFromInterface(depStatus)
	if err != nil {
		return manager.ServiceStatusMsg{}, err
	}
	client := pnpHostManagerClient(t, fx.proxyMgr, fx.proxy.manager.PublicKey(), fx.hostMgrSec, fx.hmacSecret, manager.EvaluateStatus)
	defer func() { _ = client.Close() }()
	reply, err := client.Request(&message.Request{
		Command: manager.EvaluateStatus,
		Parameters: datatype.New().
			Set("context-url", fx.hostManagerURL.String()).
			Set("service-url", fx.hostManagerURL.String()).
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

func pnpUnit4WaitHostOutboundEdgeSecuredOnProxy1(t *testing.T, fx *pnpManagedFixture4) {
	t.Helper()
	routeKey := fx.frontForwardURL.String()

	t.Log("Imitate host manager: EvaluateStatus on front proxy for outbound edge (front→proxy2) after handshake.")
	depStatus := manager.ServiceStatusMsg{
		OutboundEdges: map[string]manager.EdgeConnectionMsg{
			routeKey: {
				Status: manager.STATUS_ROUTE_UNSET,
				DepURL: fx.proxy2ForwardURL.String(),
			},
		},
	}

	time.Sleep(1 * time.Second)

	status, err := pnpUnit4HostEvaluateStatusOnProxy1(t, fx, depStatus)
	require.NoError(t, err)
	edge, ok := status.OutboundEdges[routeKey]
	require.True(t, ok, "missing outbound edge %s in evaluate-status reply", routeKey)
	require.Equal(t, manager.STATUS_ROUTE_SECURED, edge.Status,
		"front outbound edge (got %q) at %s", edge.Status, edge.DepURL)
	t.Logf("OK: outbound edge %s is %s.", routeKey, edge.Status)
}

func pnpUnit4WhitelistHostOnFront(t *testing.T, fx *pnpManagedFixture4) {
	t.Helper()
	t.Log("Imitate host manager: WhitelistCaller on front proxy manager.")
	client := pnpHostManagerClient(t, fx.proxyMgr, fx.proxy.manager.PublicKey(), fx.hostMgrSec, "", "")
	defer func() { _ = client.Close() }()
	pnpRequestSignedWhitelistCaller(t, fx.hostMgrSec, fx.hostManagerURL, fx.hmacSecret, client)
}

// pnpUnit4SecureOutboundConToFront sends the host's outbound connection and forward edge to the front proxy.
// Same parameter shape as pnpChainSecureOutboundConOnProxy1: proxy1 manager → proxy2 manager, and proxy1 forward → proxy2 forward.
func pnpUnit4SecureOutboundConToFront(t *testing.T, fx *pnpManagedFixture4) {
	t.Helper()
	t.Log("Imitate host manager: SecureOutboundCon on front proxy.")
	serviceLink, err := fx.proxy2.topology().GetLink(fx.proxy2Name)
	require.NoError(t, err)
	proxy2Manager, err := mushroom.As(serviceLink, ServiceManagerCategory)
	require.NoError(t, err)
	contextURL := fx.hostManagerURL.String()
	frontManagerURL, err := mushroom.As("*pkg:$?var=services[name:"+fx.proxy.name+"]", ServiceManagerCategory)
	require.NoError(t, err)
	outboundCons := datatype.New().Set(proxy2Manager.String(), datatype.New().
		Set("public-key", fx.proxy2MgrPub).
		Set("source-url", frontManagerURL.String()).
		Set("target-url", proxy2Manager.String()))
	outbounds := datatype.New().Set(fx.frontForwardURL.String(), datatype.New().
		Set("source-url", fx.frontForwardURL.String()).
		Set("target-url", fx.proxy2ForwardURL.String()))

	client := pnpHostManagerClient(t, fx.proxyMgr, fx.proxy.manager.PublicKey(), fx.hostMgrSec, fx.hmacSecret, manager.SecureOutboundCon)
	defer func() { _ = client.Close() }()

	reply, err := client.Request(&message.Request{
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

func pnpUnit4EstablishHostOnProxy1(t *testing.T, fx *pnpManagedFixture4) {
	t.Helper()
	pnpUnit4WhitelistHostOnFront(t, fx)
	pnpUnit4SecureOutboundConToFront(t, fx)
}

func pnpUnit4EstablishHostOnProxy2(t *testing.T, fx *pnpManagedFixture4) {
	t.Helper()
	pnpUnit4WhitelistHostOnProxy2(t, fx)
	pnpUnit4HostSecureInboundToProxy2(t, fx)
}

func pnpUnit4ConfigureProxy2Service(t *testing.T, fx *pnpManagedFixture4, mainEP message.Endpoint) {
	t.Helper()
	require.NoError(t, fx.proxy2.SetServiceConfig(Config{
		Type:      ProxyType,
		Name:      fx.proxy2Name,
		ModuleUrl: fx.hostModuleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, fx.proxy2MgrPub).
			Set(ManagerSecretKeyParameter, fx.proxy2MgrSec),
		Handlers: []Handler{
			ProxyHandler{
				IndependentHandler: IndependentHandler{
					Type:     SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: mainEP,
				},
				Routes: []string{pnpCmdForward},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: fx.proxy2Mgr,
			},
		},
	}))
	require.NoError(t, fx.proxy2.Route(pnpCmdForward, pnpUnit4Proxy2ChainTerminalHandler, DefaultHandlerCategory))
	pnpUnit4SetServiceParamsAllowHostOnProxy2Manager(t, fx)
}

// Same CURVE allow-list pattern as unit 3 front: imitated host manager may call proxy2 manager (WhitelistCaller, etc.).
func pnpUnit4SetServiceParamsAllowHostOnProxy2Manager(t *testing.T, fx *pnpManagedFixture4) {
	t.Helper()
	hostManagerLink := fx.hostManagerURL.New(ServiceManagerCategory)
	allowParams := topologyConfig.Service{Parameters: datatype.New()}
	mushroom.AddAllowedPublicKey(&allowParams, hostManagerLink, fx.hostManagerURL.ResourcePublicKey())
	if allowed, ok := allowParams.Parameters["allowed"].(map[string]any); ok {
		if managerAllowed, ok := allowed[ServiceManagerCategory].(map[string]any); ok {
			managerAllowed[hostManagerLink.String()] = fx.hostMgrPub
		}
	}
	require.NoError(t, fx.proxy2.SetServiceParams(allowParams.Parameters))
}

func newPnPManagedProxyFixture4(t *testing.T) *pnpManagedFixture4 {
	t.Helper()
	base := newPnPManagedProxyFixture3(t)

	proxy2, err := NewProxy(base.proxy2Name)
	require.NoError(t, err)
	proxy2.SetOutboundRequestOptions(pnpForwardOutboundTimeout, pnpClientAttempt)

	requireTopologyFilepath(t, proxy2, base.configPath)
	setProxyMushroomURL(t, proxy2, base.configPath)

	fx := &pnpManagedFixture4{
		pnpManagedFixture3: *base,
		proxy2:             proxy2,
		proxy2Mgr:          pnpUnit4LoadProxy2ManagerEndpoint(t, base.configPath, base.proxy2Name),
		hostMgr:            pnpUnit4LoadManagerEndpoint(t, base.configPath, base.hostName),
	}
	pnpUnit4ConfigureProxy2Service(t, fx, fx.proxy2Main)

	t.Cleanup(func() {
		if fx.proxy2 != nil {
			_ = fx.proxy2.Stop()
		}
	})

	return fx
}

func (fx *pnpManagedFixture4) startProxy2(t *testing.T) {
	t.Helper()
	require.NoError(t, fx.proxy2.Start())
}

func (fx *pnpManagedFixture4) stopProxy2(t *testing.T) {
	t.Helper()
	require.NoError(t, fx.proxy2.Stop())
}

func TestPnPProxyUnit4FrontProxyChainWithProxy2Service(t *testing.T) {
	t.Log("=== PnP unit 4: front proxy chain (proxy2 is a Proxy service) ===")

	handshakeInterval := 100 * time.Millisecond
	handshakeTimeout := 100 * time.Millisecond

	fixture := newPnPManagedProxyFixture4(t)

	t.Log("--- Starting front proxy (proxy2 configured but not started yet) ---")
	require.NoError(t, fixture.proxy.Start())

	client := pnpProxyClient(t, fixture.proxyMain, pnpClientTimeout)
	t.Cleanup(func() { _ = client.Close() })

	t.Run("step_1", func(t *testing.T) {
		t.Log("Forward before handshake — outbound route missing.")
		reply, err := pnpRequest(t, client, pnpCmdForward)
		require.NoError(t, err)
		require.False(t, reply.IsOK())
		requirePnPForwardReplyNoOutbounds(t, reply)
		t.Logf("OK: %s", reply.ErrorMessage())
	})

	t.Run("step_2", func(t *testing.T) {
		t.Log("\n\n>> Proxy2 starting proxy 2. <<\n\n")
		fixture.proxy2.SetHandshakeInterval(handshakeInterval)
		fixture.proxy2.SetHandshakeRequestTimeout(handshakeTimeout)
		fixture.startProxy2(t)

		pnpUnit4EstablishHostOnProxy2(t, fixture)
		pnpUnit4EstablishHostOnProxy1(t, fixture)
		pnpUnit4WaitHostInboundEdgeSecuredOnProxy2(t, fixture)
		pnpUnit4WaitHostOutboundEdgeSecuredOnProxy1(t, fixture)

		require.NotEmpty(t, fixture.proxy2MainPub, "SecureInboundCon on proxy2 must return the handler public key")
		t.Log("Proxy2 service running; inbound edge secured from the front outbound.")

		reply, err := pnpRequest(t, client, pnpCmdForward)
		require.NoError(t, err)
		require.True(t, reply.IsOK(), reply.ErrorMessage())
		msg, err := reply.ReplyParameters().StringValue("message")
		require.NoError(t, err)
		require.Equal(t, "from-proxy2-chain", msg)
		t.Logf("OK: chain forward replied %q.", msg)
	})

	t.Run("step_3", func(t *testing.T) {
		t.Run("proxy2_crash", func(t *testing.T) {
			t.Log("Reload topology with a new proxy2 main TCP port (inproc control is keyed by localhost+port).")
			newMain := protocolEndpoint(t, "pnp4-proxy2-main", "tcp")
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
			require.NoError(t, fixture.proxy.topology().Reload())
			fixture.proxy2Main = newMain

			t.Log("Proxy2 stopped — front outbound still targets the old TCP port until re-handshake.")
			fixture.stopProxy2(t)

			reply, err := pnpRequest(t, client, pnpCmdForward)
			require.NoError(t, err)
			require.False(t, reply.IsOK(), "expected failed reply while proxy2 is down, got OK")
			t.Logf("Proxy2 down — forward failed as expected: %s", reply.ErrorMessage())

			pnpUnit4ConfigureProxy2Service(t, fixture, newMain)
			fixture.proxy2.SetHandshakeInterval(handshakeInterval)
			fixture.proxy2.SetHandshakeRequestTimeout(handshakeTimeout)
			fixture.startProxy2(t)
			fixture.hmacSecret = message.GenerateSecret()
			pnpUnit4EstablishHostOnProxy2(t, fixture)
			pnpUnit4EstablishHostOnProxy1(t, fixture)
			pnpUnit4WaitHostInboundEdgeSecuredOnProxy2(t, fixture)
			pnpUnit4WaitHostOutboundEdgeSecuredOnProxy1(t, fixture)

			reply, err = pnpRequest(t, client, pnpCmdForward)
			require.NoError(t, err)
			require.True(t, reply.IsOK(), reply.ErrorMessage())
			msg, err := reply.ReplyParameters().StringValue("message")
			require.NoError(t, err)
			require.Equal(t, "from-proxy2-chain", msg)
			t.Logf("OK: forward replied %q after proxy2 recovery.", msg)
		})

		t.Run("front_proxy_crash", func(t *testing.T) {
			t.Log("Front proxy Stop/Start — proxified handlers and outbound clients reset.")
			require.NoError(t, client.Close())
			require.NoError(t, fixture.proxy.Stop())
			require.NoError(t, fixture.proxy.Start())
			client = pnpProxyClient(t, fixture.proxyMain, pnpClientTimeout)

			reply, err := pnpRequest(t, client, pnpCmdForward)
			require.NoError(t, err)
			require.False(t, reply.IsOK())
			requirePnPForwardReplyNoOutbounds(t, reply)
			t.Logf("OK: %s", reply.ErrorMessage())

			pnpUnit4EstablishHostOnProxy1(t, fixture)
			time.Sleep(600 * time.Millisecond)
			pnpUnit4WaitHostInboundEdgeSecuredOnProxy2(t, fixture)
			pnpUnit4WaitHostOutboundEdgeSecuredOnProxy1(t, fixture)

			reply, err = pnpRequest(t, client, pnpCmdForward)
			require.NoError(t, err)
			require.True(t, reply.IsOK(), reply.ErrorMessage())
			msg, err := reply.ReplyParameters().StringValue("message")
			require.NoError(t, err)
			require.Equal(t, "from-proxy2-chain", msg)
			t.Logf("OK: forward replied %q after front proxy recovery.", msg)
		})
	})
}
