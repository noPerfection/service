package service

/*
PnP unit 3 — front proxy in a chain (depends on TestServiceLifecycle, unit 1, and unit 2).
Only the front Proxy is started; independent and proxy2 are topology plus handlers (handshake imitation).

Purpose: increment on unit 2 — front sits between client and an intermediary proxy2 that terminates the chain.

step_1: forward to front fails (no outbound). Register host on front and imitate proxy2 handshake to front.
step_2: allow front route on proxy2 main, start proxy2 — chain forward succeeds.
step_3: crash scenarios with an established chain.
  proxy2_crash: reload topology (new proxy2 main port), stop proxy2 — forward fails; start replacement proxy2,
                re-handshake on front, allow route — forward succeeds.
  front_proxy_crash: Stop/Start front proxy — forward fails (outbounds cleared); imitate chain handshake again — forward succeeds.


Run:
go test -count=1 -run TestPnPProxyUnit3 -v ./...
*/

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	protocolClient "github.com/noPerfection/protocol/client"
	protocolHandler "github.com/noPerfection/protocol/handler"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/service/zap"
	topologyConfig "github.com/noPerfection/topology/config"
	"github.com/stretchr/testify/require"
)

// pnpManagedFixture3 is the front proxy in a three-service chain (independent → front → proxy2),
// like tutorial 004 cmd/proxy. Only the front Proxy is started; host and proxy2 are topology + handlers.
type pnpManagedFixture3 struct {
	configPath       string
	proxy            *Proxy
	proxyMain        message.Endpoint
	proxyMgr         message.Endpoint
	hostName         string
	proxy2Name       string
	proxy2Main       message.Endpoint
	hostMgrPub       string
	hostMgrSec       string
	proxy2MainPub    string
	proxy2MainSec    string
	proxy2MgrPub     string
	proxy2MgrSec     string
	hostManagerURL   mushroom.TopologyURL
	proxy2ManagerURL mushroom.TopologyURL
	frontForwardURL  mushroom.TopologyURL
	proxy2ForwardURL mushroom.TopologyURL
	hmacSecret       string
	frontRoutePub    string
}

func pnpSendSignedWhitelistCallerFrom(t *testing.T, callerMgrSec string, callerManagerURL mushroom.TopologyURL, proxyManagerEP message.Endpoint, proxyMgrPub, hmacSecret string) {
	t.Helper()
	pnpSendSignedWhitelistCaller(t, callerMgrSec, callerManagerURL, proxyManagerEP, proxyMgrPub, hmacSecret)
}

func pnpSendSecureOutboundsFrom(t *testing.T, callerMgrSec string, callerManagerURL mushroom.TopologyURL, proxyManagerEP message.Endpoint, proxyMgrPub string, sourceURL, targetURL mushroom.TopologyURL, targetMainPub, hmacSecret string) string {
	t.Helper()
	routeKey := sourceURL.String()
	items := datatype.New().Set(routeKey, datatype.New().
		Set("public-key", targetMainPub).
		Set("hmac", hmacSecret).
		Set("source-url", sourceURL.String()).
		Set("target-url", targetURL.String()))

	msg := &message.Request{
		Command: manager.SecureOutbounds,
		Parameters: datatype.New().
			Set("context-url", callerManagerURL.String()).
			Set("service-url", callerManagerURL.String()).
			Set("outbounds", items),
	}

	client := pnpHostManagerClient(t, proxyManagerEP, proxyMgrPub, callerMgrSec, hmacSecret, manager.SecureOutbounds)
	defer func() { _ = client.Close() }()

	reply, err := client.Request(msg)
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())

	rawKeys, err := reply.ReplyParameters().NestedValue("outbound-route-public-keys")
	require.NoError(t, err)
	routeKeys := map[string]string{}
	require.NoError(t, rawKeys.Interface(&routeKeys))
	routePub, ok := routeKeys[routeKey]
	require.True(t, ok, "missing route public key for %s", routeKey)
	return routePub
}

func pnpImitateIndependentWhitelistOnFront(t *testing.T, fx *pnpManagedFixture3, proxyMgrEP message.Endpoint, proxyMgrPub string) {
	t.Helper()
	t.Log("Imitate independent manager: WhitelistCaller on front proxy manager (no front→host outbound in this chain).")
	pnpSendSignedWhitelistCallerFrom(t, fx.hostMgrSec, fx.hostManagerURL, proxyMgrEP, proxyMgrPub, fx.hmacSecret)
}

func pnpImitateProxy2HandshakeOnFront(t *testing.T, fx *pnpManagedFixture3, proxyMgrEP message.Endpoint, proxyMgrPub string) {
	t.Helper()
	t.Log("Imitate proxy2 manager: WhitelistCaller on front proxy manager.")
	pnpSendSignedWhitelistCallerFrom(t, fx.proxy2MgrSec, fx.proxy2ManagerURL, proxyMgrEP, proxyMgrPub, fx.hmacSecret)
	t.Log("Imitate proxy2 manager: SecureOutbounds (front forward route → proxy2 main).")
	fx.frontRoutePub = pnpSendSecureOutboundsFrom(t, fx.proxy2MgrSec, fx.proxy2ManagerURL, proxyMgrEP, proxyMgrPub,
		fx.frontForwardURL, fx.proxy2ForwardURL, fx.proxy2MainPub, fx.hmacSecret)
}

func pnpZapAllowFrontRouteOnProxy2Main(t *testing.T, proxy2Name, frontRoutePublicKey string) {
	t.Helper()
	proxy2MainURL, err := mushroom.As("*pkg:$?var=services[name:"+proxy2Name+"]", DefaultHandlerCategory)
	require.NoError(t, err)
	zap.AuthCurveAdd(proxy2MainURL.String(), frontRoutePublicKey)
}

func pnpNewProxy2ChainHandler(t *testing.T, proxy2Name string, endpoint message.Endpoint, proxy2MainSec string) protocolHandler.Interface {
	t.Helper()
	handler := protocolHandler.NewSyncReplier()
	handler.SetEndpoint(endpoint)
	handler.Secure(proxy2MainSec)
	mushroomURL, err := mushroom.As("*pkg:$?var=services[name:"+proxy2Name+"]", DefaultHandlerCategory)
	require.NoError(t, err)
	handler.SetMushroomURL(mushroomURL.String())
	require.NoError(t, handler.Route(pnpCmdForward, func(req message.RequestInterface) message.ReplyInterface {
		return req.Ok(datatype.New().Set("message", "from-proxy2-chain"))
	}))
	return handler
}

func pnpStartHandler(t *testing.T, handler protocolHandler.Interface) {
	t.Helper()
	require.NoError(t, handler.Start())
}

func pnpStopHandler(t *testing.T, handler protocolHandler.Interface) {
	t.Helper()
	require.NoError(t, handler.Close())
}

func pnpHandlerControl(t *testing.T, handler protocolHandler.Interface) *protocolClient.Control {
	t.Helper()
	endpoint := handler.Endpoint()
	controlEndpoint := protocolHandler.NewInternalControlEndpoint(endpoint)
	controlClient, err := protocolClient.NewControl(controlEndpoint.Id, controlEndpoint.Port)
	require.NoError(t, err)
	controlClient.Timeout(2 * time.Second)
	controlClient.Attempt(1)
	return controlClient
}

func newPnPManagedProxyFixture3(t *testing.T) *pnpManagedFixture3 {
	t.Helper()
	closeTopologyHandler(t)
	requireIsolatedTopologyHandler(t)

	hostName := testEndpointID(t, "pnp3-host")
	frontName := testEndpointID(t, "pnp3-front")
	proxy2Name := testEndpointID(t, "pnp3-proxy2")

	hostMainEP := protocolEndpoint(t, "pnp3-host-main", "tcp")
	hostMgrEP := protocolEndpoint(t, "pnp3-host-mgr", "tcp")
	proxy2MainEP := protocolEndpoint(t, "pnp3-proxy2-main", "tcp")
	proxy2MgrEP := protocolEndpoint(t, "pnp3-proxy2-mgr", "tcp")
	frontMainEP := protocolEndpoint(t, "pnp3-front-main", "tcp")
	frontMgrEP := protocolEndpoint(t, "pnp3-front-mgr", "tcp")

	hostMgrPub, hostMgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	proxy2MgrPub, proxy2MgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	proxy2MainPub, proxy2MainSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	configPath := testConfigPath(t)
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)

	hostService := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      hostName,
		ModuleUrl: DefaultModuleUrl,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, hostMgrPub).
			Set(ManagerSecretKeyParameter, hostMgrSec),
		Handlers: []topologyConfig.Handler{
			topologyConfig.IndependentHandler{
				Type:     topologyConfig.SyncReplierType,
				Category: DefaultHandlerCategory,
				Endpoint: hostMainEP,
				CommandDeps: []topologyConfig.DepService{{
					Name: pnpCmdForward,
					Proxies: []string{
						fmt.Sprintf("pkg:$?var=services[name:%s]", frontName),
						fmt.Sprintf("pkg:$?var=services[name:%s]", proxy2Name),
					},
				}},
			},
			topologyConfig.IndependentHandler{
				Type:     topologyConfig.SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: hostMgrEP,
			},
		},
	}

	frontStub := topologyConfig.Service{
		Type:      topologyConfig.ProxyType,
		Name:      frontName,
		ModuleUrl: DefaultModuleUrl,
		Handlers: []topologyConfig.Handler{
			topologyConfig.ProxyHandler{
				IndependentHandler: topologyConfig.IndependentHandler{
					Type:     topologyConfig.SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: message.NewEndpoint(testEndpointID(t, "stub-front-main"), 0),
				},
			},
		},
	}
	proxy2Stub := topologyConfig.Service{
		Type:      topologyConfig.ProxyType,
		Name:      proxy2Name,
		ModuleUrl: DefaultModuleUrl,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, proxy2MgrPub).
			Set(ManagerSecretKeyParameter, proxy2MgrSec),
		Handlers: []topologyConfig.Handler{
			topologyConfig.ProxyHandler{
				IndependentHandler: topologyConfig.IndependentHandler{
					Type:     topologyConfig.SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: proxy2MainEP,
				},
			},
			topologyConfig.IndependentHandler{
				Type:     topologyConfig.SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: proxy2MgrEP,
			},
		},
	}

	require.NoError(t, appConfig.AddService(hostService, rootServicesParent))
	require.NoError(t, appConfig.AddService(frontStub, rootServicesParent))
	require.NoError(t, appConfig.AddService(proxy2Stub, rootServicesParent))
	require.NoError(t, appConfig.Save())

	proxy, err := NewProxy(frontName)
	require.NoError(t, err)
	proxy.SetOutboundRequestOptions(pnpForwardOutboundTimeout, pnpClientAttempt)
	requireTopologyFilepath(t, proxy, configPath)
	setProxyMushroomURL(t, proxy, configPath)

	require.NoError(t, proxy.SetServiceConfig(Config{
		Type:      ProxyType,
		Name:      frontName,
		ModuleUrl: DefaultModuleUrl,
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

	hostManagerURL, err := mushroom.As("*pkg:$?var=services[name:"+hostName+"]", ServiceManagerCategory)
	require.NoError(t, err)
	proxy2ManagerURL, err := mushroom.As("*pkg:$?var=services[name:"+proxy2Name+"]", ServiceManagerCategory)
	require.NoError(t, err)
	frontForwardURL := pnpRouteURL(t, frontName, DefaultHandlerCategory, pnpCmdForward)
	proxy2ForwardURL := pnpRouteURL(t, proxy2Name, DefaultHandlerCategory, pnpCmdForward)
	allowParams := topologyConfig.Service{Parameters: datatype.New()}
	mushroom.AddAllowedPublicKey(&allowParams, hostManagerURL.New(ServiceManagerCategory), hostManagerURL.ResourcePublicKey())
	mushroom.AddAllowedPublicKey(&allowParams, proxy2ManagerURL.New(ServiceManagerCategory), proxy2ManagerURL.ResourcePublicKey())
	if allowed, ok := allowParams.Parameters["allowed"].(map[string]any); ok {
		if managerAllowed, ok := allowed[ServiceManagerCategory].(map[string]any); ok {
			hostMgrLink := hostManagerURL.New(ServiceManagerCategory).String()
			proxy2MgrLink := proxy2ManagerURL.New(ServiceManagerCategory).String()
			managerAllowed[hostMgrLink] = hostMgrPub
			managerAllowed[proxy2MgrLink] = proxy2MgrPub
		}
	}
	require.NoError(t, proxy.SetServiceParams(allowParams.Parameters))

	hmacSecret := message.GenerateSecret()

	require.NoError(t, proxy.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))

	t.Cleanup(func() {
		if proxy != nil {
			_ = proxy.Stop()
		}
		closeTopologyHandler(t)
		requireIsolatedTopologyHandler(t)
	})

	return &pnpManagedFixture3{
		configPath:       configPath,
		proxy:            proxy,
		proxyMain:        frontMainEP,
		proxyMgr:         frontMgrEP,
		hostName:         hostName,
		proxy2Name:       proxy2Name,
		proxy2Main:       proxy2MainEP,
		hostMgrPub:       hostMgrPub,
		hostMgrSec:       hostMgrSec,
		proxy2MainPub:    proxy2MainPub,
		proxy2MainSec:    proxy2MainSec,
		proxy2MgrPub:     proxy2MgrPub,
		proxy2MgrSec:     proxy2MgrSec,
		hostManagerURL:   hostManagerURL,
		proxy2ManagerURL: proxy2ManagerURL,
		frontForwardURL:  frontForwardURL,
		proxy2ForwardURL: proxy2ForwardURL,
		hmacSecret:       hmacSecret,
	}
}

func requirePnPForwardRouteNotReady(t *testing.T, errMsg string) {
	t.Helper()
	lower := strings.ToLower(errMsg)
	require.True(t,
		strings.Contains(lower, "not found") ||
			strings.Contains(lower, "unsupported outbound") ||
			strings.Contains(lower, "no outbounds"),
		"expected forward route/outbound not ready, got: %s", errMsg)
}

func TestPnPProxyUnit3FrontProxyChain(t *testing.T) {
	t.Log("=== PnP unit 3: front proxy in a chain (independent → front → proxy2 handlers) ===")

	fixture := newPnPManagedProxyFixture3(t)

	t.Log("--- Starting front proxy only (tutorial 004 default-name-proxy role) ---")
	require.NoError(t, fixture.proxy.Start())

	client := pnpProxyClient(t, fixture.proxyMain, pnpClientTimeout)
	t.Cleanup(func() { _ = client.Close() })

	t.Run("step_1", func(t *testing.T) {
		t.Log("Client forward before any manager handshake — outbound for configured forward route is missing.")
		reply, err := pnpRequest(t, client, pnpCmdForward)
		require.NoError(t, err)
		require.False(t, reply.IsOK())
		requirePnPForwardRouteNotReady(t, reply.ErrorMessage())
		t.Logf("OK: %s", reply.ErrorMessage())

		pnpImitateIndependentWhitelistOnFront(t, fixture, fixture.proxyMgr, fixture.proxy.manager.PublicKey())
		pnpImitateProxy2HandshakeOnFront(t, fixture, fixture.proxyMgr, fixture.proxy.manager.PublicKey())
		require.NotEmpty(t, fixture.frontRoutePub)
	})

	proxy2Handler := pnpNewProxy2ChainHandler(t, fixture.proxy2Name, fixture.proxy2Main, fixture.proxy2MainSec)
	t.Cleanup(func() {
		fmt.Printf("cleanup proxy2Handler closing\n\n\n")
		pnpStopHandler(t, proxy2Handler)
	})

	t.Run("step_2", func(t *testing.T) {
		require.NotEmpty(t, fixture.frontRoutePub, "step_1 must handshake on front")
		pnpZapAllowFrontRouteOnProxy2Main(t, fixture.proxy2Name, fixture.frontRoutePub)
		pnpStartHandler(t, proxy2Handler)
		control := pnpHandlerControl(t, proxy2Handler)
		require.NoError(t, control.RequireWhitelist(pnpCmdForward, fixture.hmacSecret))
		_ = control.Close()
		t.Log("Proxy2 main listening; inbound HMAC matches front outbound from step_1.")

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
			t.Log("Prepare replacement proxy2 main on a new TCP port (inproc control is keyed by localhost+port).")
			newMain := protocolEndpoint(t, "pnp3-proxy2-main", "tcp")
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

			t.Log("Proxy2 main stopped — front outbound still targets the old TCP port until re-handshake.")
			pnpStopHandler(t, proxy2Handler)

			reply, err := pnpRequest(t, client, pnpCmdForward)
			require.NoError(t, err)
			require.False(t, reply.IsOK(), "expected failed reply while proxy2 main is down, got OK")
			t.Logf("Proxy2 down — forward failed as expected: %s", reply.ErrorMessage())

			proxy2Handler = pnpNewProxy2ChainHandler(t, fixture.proxy2Name, newMain, fixture.proxy2MainSec)
			pnpStartHandler(t, proxy2Handler)
			fixture.hmacSecret = message.GenerateSecret()
			pnpImitateProxy2HandshakeOnFront(t, fixture, fixture.proxyMgr, fixture.proxy.manager.PublicKey())
			require.NotEmpty(t, fixture.frontRoutePub)

			pnpZapAllowFrontRouteOnProxy2Main(t, fixture.proxy2Name, fixture.frontRoutePub)
			control := pnpHandlerControl(t, proxy2Handler)
			require.NoError(t, control.RequireWhitelist(pnpCmdForward, fixture.hmacSecret))
			_ = control.Close()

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

			t.Log("Chain handshake on front; proxy2 main still up but inbound not synced → timeout.")
			pnpImitateIndependentWhitelistOnFront(t, fixture, fixture.proxyMgr, fixture.proxy.manager.PublicKey())
			pnpImitateProxy2HandshakeOnFront(t, fixture, fixture.proxyMgr, fixture.proxy.manager.PublicKey())
			require.NotEmpty(t, fixture.frontRoutePub)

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
