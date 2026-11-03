package service

/*
PnP unit 4 — same chain as unit 3 with a real Proxy for proxy2 (depends on units 1–3 and TestServiceLifecycle).
Only the host remains topology-only; front and proxy2 are both started Proxy services (handshake imitation on front).

Purpose: increment on unit 3 — validate plug-and-play when the downstream hop is a managed proxy, not a bare handler.

step_1: forward fails (no outbound). Imitate independent + proxy2 manager on front; start proxy2 so main public key matches secure-outbounds.
step_2: allow front route on proxy2 main, whitelist forward — chain succeeds.
step_3: crash scenarios (same as unit 3).
  proxy2_crash: topology reload + new main port, Stop proxy2 — forward fails; Start proxy2, re-handshake, allow route — forward succeeds.
  front_proxy_crash: Stop/Start front — forward fails; re-handshake chain — forward succeeds.

Run:
go test -count=1 -run TestPnPProxyUnit4 -v ./...
*/

import (
	"fmt"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	protocolClient "github.com/noPerfection/protocol/client"
	protocolHandler "github.com/noPerfection/protocol/handler"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/handlers"
	"github.com/noPerfection/service/manager"
	topologyConfig "github.com/noPerfection/topology/config"
	"github.com/stretchr/testify/require"
)

type pnpManagedFixture4 struct {
	pnpManagedFixture3
	proxy2    *Proxy
	proxy2Mgr message.Endpoint
}

func pnpUnit4Proxy2ChainTerminalHandler(req ProxyRequest) ProxyReply {
	return ProxyReply{Reply: *req.Ok(datatype.New().Set("message", "from-proxy2-chain")).(*Reply)}
}

func pnpUnit4Proxy2MainPublicKey(t *testing.T, proxy2 *Proxy) string {
	t.Helper()
	pub, err := proxy2.ProxifiedHandlerPublicKey(handlers.Category(DefaultHandlerCategory))
	require.NoError(t, err)
	require.NotEmpty(t, pub)
	return pub
}

func pnpUnit4ProxifiedMainControl(t *testing.T, mainEP message.Endpoint) *protocolClient.Control {
	t.Helper()
	controlEndpoint := protocolHandler.NewInternalControlEndpoint(mainEP)
	controlClient, err := protocolClient.NewControl(controlEndpoint.Id, controlEndpoint.Port)
	require.NoError(t, err)
	controlClient.Timeout(2 * time.Second)
	controlClient.Attempt(1)
	return controlClient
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

func pnpUnit4ConfigureProxy2Service(t *testing.T, fx *pnpManagedFixture4, mainEP message.Endpoint) {
	t.Helper()
	require.NoError(t, fx.proxy2.SetServiceConfig(Config{
		Type:      ProxyType,
		Name:      fx.proxy2Name,
		ModuleUrl: DefaultModuleUrl,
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
	fx.proxy2MainPub = pnpUnit4Proxy2MainPublicKey(t, fx.proxy2)
}

func (fx *pnpManagedFixture4) stopProxy2(t *testing.T) {
	t.Helper()
	require.NoError(t, fx.proxy2.Stop())
}

func (fx *pnpManagedFixture4) allowFrontRouteOnProxy2Main(t *testing.T) {
	t.Helper()
	pnpZapAllowFrontRouteOnProxy2Main(t, fx.proxy2Name, fx.frontRoutePub)
	control := pnpUnit4ProxifiedMainControl(t, fx.proxy2Main)
	require.NoError(t, control.RequireWhitelist(pnpCmdForward, fx.hmacSecret))
	_ = control.Close()
}

func TestPnPProxyUnit4FrontProxyChainWithProxy2Service(t *testing.T) {
	t.Log("=== PnP unit 4: front proxy chain (proxy2 is a Proxy service) ===")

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
		requirePnPForwardRouteNotReady(t, reply.ErrorMessage())
		t.Logf("OK: %s", reply.ErrorMessage())

		pnpImitateIndependentWhitelistOnFront(t, &fixture.pnpManagedFixture3, fixture.proxyMgr, fixture.proxy.manager.PublicKey())
		fixture.startProxy2(t)
		pnpImitateProxy2HandshakeOnFront(t, &fixture.pnpManagedFixture3, fixture.proxyMgr, fixture.proxy.manager.PublicKey())
		require.NotEmpty(t, fixture.frontRoutePub)
	})

	t.Run("step_2", func(t *testing.T) {
		require.NotEmpty(t, fixture.frontRoutePub, "step_1 must handshake on front")
		fixture.allowFrontRouteOnProxy2Main(t)
		t.Log("Proxy2 service running; inbound HMAC matches front outbound from step_1.")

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
			fixture.startProxy2(t)
			fixture.hmacSecret = message.GenerateSecret()
			pnpImitateProxy2HandshakeOnFront(t, &fixture.pnpManagedFixture3, fixture.proxyMgr, fixture.proxy.manager.PublicKey())
			require.NotEmpty(t, fixture.frontRoutePub)
			fixture.allowFrontRouteOnProxy2Main(t)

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
			requirePnPForwardRouteNotReady(t, reply.ErrorMessage())
			t.Logf("OK: %s", reply.ErrorMessage())

			pnpImitateIndependentWhitelistOnFront(t, &fixture.pnpManagedFixture3, fixture.proxyMgr, fixture.proxy.manager.PublicKey())
			fixture.proxy2MainPub = pnpUnit4Proxy2MainPublicKey(t, fixture.proxy2)
			pnpImitateProxy2HandshakeOnFront(t, &fixture.pnpManagedFixture3, fixture.proxyMgr, fixture.proxy.manager.PublicKey())
			require.NotEmpty(t, fixture.frontRoutePub)
			fixture.allowFrontRouteOnProxy2Main(t)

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
