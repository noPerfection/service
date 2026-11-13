package service

/*
PnP unit 2 — proxy in front of an independent host (depends on TestServiceLifecycle and unit 1).
Only the managed Proxy service is started; the independent is topology plus handlers (manual handshake imitation).

Purpose: Proxy acts as a front line of the independent service.
plug-and-play across Stop/Start and handshake — whitelist-caller, secure-outbounds, route allow on the host.
Repeats stop/start of services to see what must be re-done for forwarding to work again.

step_1: forward fails (no outbounds). Imitate independent manager handshake on the proxy (whitelist + secure-outbounds).
step_2: start host main, allow the proxy route on the host — forward succeeds. Imitate host crash (rotate inbound HMAC);
        forward fails until outbound credentials are refreshed (no re-handshake yet).
step_3: re-handshake on the proxy, allow route on host again — forward succeeds.
step_4: stop host main — forward fails again (dead or missing downstream).


Run:
go test -count=1 -run TestPnPProxyUnit2 -v ./...
*/

import (
	"fmt"
	"strings"
	"sync"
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

type pnpManagedFixture2 struct {
	configPath      string
	proxy           *Proxy
	proxyMain       message.Endpoint
	proxyMgr        message.Endpoint
	hostName        string
	hostMain        message.Endpoint
	hostMainPub     string
	hostMainSec     string
	hostMgrPub      string
	hostMgrSec      string
	hostManagerURL  mushroom.TopologyURL
	proxyForwardURL mushroom.TopologyURL
	proxyRoutePub   string
	hmacSecret      string
}

func pnpServiceURL(t *testing.T, serviceName string) mushroom.TopologyURL {
	t.Helper()
	u, err := mushroom.Parse("*pkg:$?var=services[name:" + serviceName + "]")
	require.NoError(t, err)
	return u
}

func pnpRouteURL(t *testing.T, serviceName, category, command string) mushroom.TopologyURL {
	t.Helper()
	u, err := mushroom.As("*pkg:$?var=services[name:"+serviceName+"]", category, command)
	require.NoError(t, err)
	return u
}

// pnpHostManagerClient imitates the host independent manager talking to the proxy manager handler.
func pnpHostManagerClient(t *testing.T, endpoint message.Endpoint, proxyMgrPub, hostMgrSec, hmacSecret string, whitelistedCmds ...string) *protocolClient.SyncReplierClient {
	t.Helper()
	client, err := protocolClient.NewSyncReplier(endpoint.Id, endpoint.Port)
	require.NoError(t, err)
	client.Allow(proxyMgrPub)
	client.Secure(hostMgrSec)
	client.Timeout(2 * time.Second)
	client.Attempt(1)
	if hmacSecret != "" {
		for _, cmd := range whitelistedCmds {
			if cmd == "" {
				continue
			}
			require.NoError(t, client.Whitelist(cmd, hmacSecret))
		}
	}
	return client
}

func pnpRequestSignedWhitelistCaller(
	t *testing.T,
	callerMgrSec string,
	callerManagerURL mushroom.TopologyURL,
	hmacSecret string,
	client *protocolClient.SyncReplierClient,
) {
	t.Helper()
	require.NotNil(t, client, "manager client required for WhitelistCaller")
	params := datatype.New().
		Set("context-url", callerManagerURL.String()).
		Set("service-url", callerManagerURL.String()).
		Set("hmac-secret", hmacSecret)
	msg := &message.Request{Command: manager.WhitelistCaller, Parameters: params}
	signature, err := message.Sign(msg.String(), callerMgrSec)
	require.NoError(t, err)
	params.Set("signature", signature)

	reply, err := client.Request(msg)
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())
}

func pnpRequestSecureOutbounds(
	t *testing.T,
	callerManagerURL mushroom.TopologyURL,
	proxyForwardURL, hostForwardURL mushroom.TopologyURL,
	hostMainPub, hmacSecret string,
	client *protocolClient.SyncReplierClient,
) string {
	t.Helper()
	require.NotNil(t, client, "manager client required for SecureOutbounds")
	routeKey := proxyForwardURL.String()
	items := datatype.New().Set(routeKey, datatype.New().
		Set("public-key", hostMainPub).
		Set("hmac", hmacSecret).
		Set("source-url", proxyForwardURL.String()).
		Set("target-url", hostForwardURL.String()))

	msg := &message.Request{
		Command: manager.SecureOutbounds,
		Parameters: datatype.New().
			Set("context-url", callerManagerURL.String()).
			Set("service-url", callerManagerURL.String()).
			Set("outbounds", items),
	}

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

func pnpZapAllowProxyRouteOnHostMain(t *testing.T, hostName, proxyRoutePublicKey string) {
	t.Helper()
	hostMainURL, err := mushroom.As("*pkg:$?var=services[name:"+hostName+"]", DefaultHandlerCategory)
	require.NoError(t, err)
	zap.AuthCurveAdd(hostMainURL.String(), proxyRoutePublicKey)
}

func pnpNewHostMainForwardHandler(t *testing.T, hostName string, endpoint message.Endpoint, hostMainSec string) protocolHandler.Interface {
	t.Helper()
	handler := protocolHandler.NewSyncReplier()
	handler.SetEndpoint(endpoint)
	handler.Secure(hostMainSec)
	mushroomURL, err := mushroom.As("*pkg:$?var=services[name:"+hostName+"]", DefaultHandlerCategory)
	require.NoError(t, err)
	handler.SetMushroomURL(mushroomURL.String())
	require.NoError(t, handler.Route(pnpCmdForward, func(req message.RequestInterface) message.ReplyInterface {
		return req.Ok(datatype.New().Set("message", "from-host"))
	}))
	return handler
}

func pnpStartHostMainHandler(t *testing.T, handler protocolHandler.Interface) {
	t.Helper()
	require.NoError(t, handler.Start())
}

func pnpStopHostMainHandler(t *testing.T, handler protocolHandler.Interface) {
	t.Helper()
	require.NoError(t, handler.Close())
}

func pnpHostMainControl(t *testing.T, handler protocolHandler.Interface) *protocolClient.Control {
	t.Helper()
	endpoint := handler.Endpoint()
	controlEndpoint := protocolHandler.NewInternalControlEndpoint(endpoint)
	controlClient, err := protocolClient.NewControl(controlEndpoint.Id, controlEndpoint.Port)
	require.NoError(t, err)
	controlClient.Timeout(2 * time.Second)
	controlClient.Attempt(1)
	return controlClient
}

func pnpStartHostMainForward(t *testing.T, hostName string, endpoint message.Endpoint, hostMainSec string) func() {
	t.Helper()
	handler := pnpNewHostMainForwardHandler(t, hostName, endpoint, hostMainSec)
	pnpStartHostMainHandler(t, handler)
	return func() { pnpStopHostMainHandler(t, handler) }
}

// pnpImitateHostHandshakeOnProxy2 sends whitelist-caller + secure-outbounds to the proxy manager,
// same end state as host Independent manager Handshake(), without starting any Independent service.
func pnpImitateHostHandshakeOnProxy2(t *testing.T, fx *pnpManagedFixture2, proxyMgrEP message.Endpoint, proxyMgrPub string) {
	t.Helper()
	hostForwardURL := pnpRouteURL(t, fx.hostName, DefaultHandlerCategory, pnpCmdForward)
	t.Log("Imitate host manager: WhitelistCaller on proxy manager.")
	whitelistClient := pnpHostManagerClient(t, proxyMgrEP, proxyMgrPub, fx.hostMgrSec, "", "")
	defer func() { _ = whitelistClient.Close() }()
	pnpRequestSignedWhitelistCaller(t, fx.hostMgrSec, fx.hostManagerURL, fx.hmacSecret, whitelistClient)
	t.Log("Imitate host manager: SecureOutbounds (proxy forward route → host main).")
	secureOutClient := pnpHostManagerClient(t, proxyMgrEP, proxyMgrPub, fx.hostMgrSec, fx.hmacSecret, manager.SecureOutbounds)
	defer func() { _ = secureOutClient.Close() }()
	fx.proxyRoutePub = pnpRequestSecureOutbounds(t, fx.hostManagerURL, fx.proxyForwardURL, hostForwardURL, fx.hostMainPub, fx.hmacSecret, secureOutClient)
}

func newPnPManagedProxyFixture2(t *testing.T) *pnpManagedFixture2 {
	t.Helper()
	closeTopologyHandler(t)
	requireIsolatedTopologyHandler(t)

	hostName := testEndpointID(t, "pnp-host")
	proxyName := testEndpointID(t, "pnp-proxy")
	hostMainEP := protocolEndpoint(t, "pnp-host-main", "tcp")
	hostMgrEP := protocolEndpoint(t, "pnp-host-mgr", "tcp")
	proxyMainEP := protocolEndpoint(t, "pnp-main", "tcp")
	proxyMgrEP := protocolEndpoint(t, "pnp-manager", "tcp")

	hostMgrPub, hostMgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	hostMainPub, hostMainSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	configPath := testConfigPath(t)
	hostModuleURL := lifecycleHostModuleURL(t)
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)

	hostService := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      hostName,
		ModuleUrl: hostModuleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, hostMgrPub).
			Set(ManagerSecretKeyParameter, hostMgrSec),
		Handlers: []topologyConfig.Handler{
			topologyConfig.IndependentHandler{
				Type:     topologyConfig.SyncReplierType,
				Category: DefaultHandlerCategory,
				Endpoint: hostMainEP,
				CommandDeps: []topologyConfig.DepService{{
					Name:    pnpCmdForward,
					Proxies: []string{fmt.Sprintf("pkg:$?var=services[name:%s]", proxyName)},
				}},
			},
			topologyConfig.IndependentHandler{
				Type:     topologyConfig.SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: hostMgrEP,
			},
		},
	}
	proxyStub := topologyConfig.Service{
		Type:      topologyConfig.ProxyType,
		Name:      proxyName,
		ModuleUrl: hostModuleURL,
		Handlers: []topologyConfig.Handler{
			topologyConfig.ProxyHandler{
				IndependentHandler: topologyConfig.IndependentHandler{
					Type:     topologyConfig.SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: message.NewEndpoint(testEndpointID(t, "stub-main"), 0),
				},
			},
		},
	}
	hostServiceURL := pnpServiceURL(t, hostName)
	require.NoError(t, appConfig.AddService(hostService, rootServicesParent))
	require.NoError(t, appConfig.AddService(proxyStub, rootServicesParent))
	require.NoError(t, appConfig.Save())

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
	callerManagerLink := hostServiceURL.New(ServiceManagerCategory)
	allowParams := topologyConfig.Service{Parameters: datatype.New()}
	mushroom.AddAllowedPublicKey(&allowParams, callerManagerLink, hostServiceURL.ResourcePublicKey())
	if allowed, ok := allowParams.Parameters["allowed"].(map[string]any); ok {
		if managerAllowed, ok := allowed[ServiceManagerCategory].(map[string]any); ok {
			managerAllowed[callerManagerLink.String()] = hostMgrPub
		}
	}
	require.NoError(t, proxy.SetServiceParams(allowParams.Parameters))
	require.NoError(t, proxy.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))

	hostManagerURL, err := mushroom.As("*pkg:$?var=services[name:"+hostName+"]", ServiceManagerCategory)
	require.NoError(t, err)
	proxyForwardURL := pnpRouteURL(t, proxyName, DefaultHandlerCategory, pnpCmdForward)
	hmacSecret := message.GenerateSecret()

	t.Cleanup(func() {
		if proxy != nil {
			_ = proxy.Stop()
		}
		closeTopologyHandler(t)
		requireIsolatedTopologyHandler(t)
	})

	return &pnpManagedFixture2{
		configPath:      configPath,
		proxy:           proxy,
		proxyMain:       proxyMainEP,
		proxyMgr:        proxyMgrEP,
		hostName:        hostName,
		hostMain:        hostMainEP,
		hostMainPub:     hostMainPub,
		hostMainSec:     hostMainSec,
		hostMgrPub:      hostMgrPub,
		hostMgrSec:      hostMgrSec,
		hostManagerURL:  hostManagerURL,
		proxyForwardURL: proxyForwardURL,
		hmacSecret:      hmacSecret,
	}
}

func TestPnPProxyUnit2ManagedForwardViaWhitelistAndSecureOutbounds(t *testing.T) {
	t.Log("=== PnP unit 2: managed proxy, whitelist + secure-outbounds ===")

	fixture := newPnPManagedProxyFixture2(t)

	t.Log("--- Starting proxy (only service started; host is topology + handlers) ---")
	require.NoError(t, fixture.proxy.Start())

	client := pnpProxyClient(t, fixture.proxyMain, pnpClientTimeout)
	t.Cleanup(func() { _ = client.Close() })

	t.Run("step_1", func(t *testing.T) {
		t.Log("Only the proxy is started; the host is not active (topology + keys only).")
		t.Log("Forward fails with a reply (`no outbounds`), not a dial timeout.")

		reply, err := pnpRequest(t, client, pnpCmdForward)
		require.NoError(t, err)
		require.False(t, reply.IsOK())
		require.Contains(t, reply.ErrorMessage(), "no outbounds")
		t.Logf("OK: %s", reply.ErrorMessage())

		t.Log("Imitate host independent manager on the proxy (whitelist-caller + secure-outbounds); host main handler not listening yet.")
		pnpImitateHostHandshakeOnProxy2(t, fixture, fixture.proxyMgr, fixture.proxy.manager.PublicKey())
		require.NotEmpty(t, fixture.proxyRoutePub, "secure-outbounds should register proxy forward outbound")
	})

	hostMainHandler := pnpNewHostMainForwardHandler(t, fixture.hostName, fixture.hostMain, fixture.hostMainSec)
	var hostMainStopOnce sync.Once
	stopHostMain := func() { hostMainStopOnce.Do(func() { pnpStopHostMainHandler(t, hostMainHandler) }) }
	t.Cleanup(stopHostMain)

	t.Run("step_2", func(t *testing.T) {
		require.NotEmpty(t, fixture.proxyRoutePub, "step_1 must register proxy forward outbound")
		pnpZapAllowProxyRouteOnHostMain(t, fixture.hostName, fixture.proxyRoutePub)

		pnpStartHostMainHandler(t, hostMainHandler)
		t.Log("Host main handler listening on forward route.")

		reply, err := pnpRequest(t, client, pnpCmdForward)
		require.NoError(t, err)
		require.True(t, reply.IsOK(), reply.ErrorMessage())
		msg, err := reply.ReplyParameters().StringValue("message")
		require.NoError(t, err)
		require.Equal(t, "from-host", msg)
		t.Logf("OK: forward replied %q.", msg)

		fixture.hmacSecret = message.GenerateSecret()
		t.Log("Imitate host crash (inbound HMAC rotated); proxy outbound client still has the pre-crash secret.")
		control := pnpHostMainControl(t, hostMainHandler)
		require.NoError(t, control.RequireWhitelist(pnpCmdForward, fixture.hmacSecret))
		_ = control.Close()

		reply, err = pnpRequest(t, client, pnpCmdForward)
		require.NoError(t, err)
		require.False(t, reply.IsOK(), "expected failed reply, got OK")
		lower := strings.ToLower(reply.ErrorMessage())
		require.True(t, strings.Contains(lower, "whitelist") || strings.Contains(lower, "access-denied"),
			"expected not-whitelisted / access-denied error, got: %s", reply.ErrorMessage())
		t.Logf("OK: forward failed as expected: %s", reply.ErrorMessage())
	})

	// step_3 runs before step_3: host main handler control cannot Start again after step_3 HandlerClose.
	t.Run("step_3", func(t *testing.T) {
		t.Log("Re-handshake on proxy (secure-outbounds overwrites outbound HMAC); host main still up from step_2.")
		pnpImitateHostHandshakeOnProxy2(t, fixture, fixture.proxyMgr, fixture.proxy.manager.PublicKey())
		require.NotEmpty(t, fixture.proxyRoutePub)
		pnpZapAllowProxyRouteOnHostMain(t, fixture.hostName, fixture.proxyRoutePub)

		reply, err := pnpRequest(t, client, pnpCmdForward)
		require.NoError(t, err)
		require.True(t, reply.IsOK(), reply.ErrorMessage())
		msg, err := reply.ReplyParameters().StringValue("message")
		require.NoError(t, err)
		require.Equal(t, "from-host", msg)
		t.Logf("OK: forward replied %q after re-handshake.", msg)
	})

	t.Run("step_4", func(t *testing.T) {
		stopHostMain()
		t.Log("Host main stopped — proxy outbound still points at host main TCP endpoint.")

		t.Logf("Outbound timeout pnpForwardOutboundTimeout=%v — expect failed reply (outbound fails before client times out).", pnpForwardOutboundTimeout)
		reply, err := pnpRequest(t, client, pnpCmdForward)
		require.NoError(t, err)
		require.False(t, reply.IsOK(), "expected failed reply while host main is down, got OK")
		t.Logf("OK: forward failed as expected: %s", reply.ErrorMessage())
	})
}
