package service

/*
PnP ext unit 1 — Extension alone with a host imitator (depends on todo 19 Inbounds map).

Only the Extension is started. The Independent is topology + manager handshake imitation
(whitelist-caller + secure-outbounds), same idea as proxy_pnp_unit2 but inverted:
the started service is the Extension dependency, not a front Proxy.

step_1: Extension started; outside client is denied.
        Imitate host manager handshake on the extension manager.
        Host-imitator credentials can call the extension; outside still fails.

Run:
  go test -count=1 -run TestPnPExtUnit1 -v .
*/

import (
	"fmt"
	"testing"

	"github.com/noPerfection/datatype"
	protocolClient "github.com/noPerfection/protocol/client"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/service/zap"
	topologyConfig "github.com/noPerfection/topology/config"
	"github.com/stretchr/testify/require"
)

type extPnPFixture1 struct {
	configPath     string
	ext            *Extension
	extMain        message.Endpoint
	extMgr         message.Endpoint
	extMgrPub      string
	hostName       string
	extName        string
	hostMgrPub     string
	hostMgrSec     string
	hostMainPub    string
	hostMainSec    string
	hostManagerURL mushroom.TopologyURL
	extHelloURL    mushroom.TopologyURL
	hostHelloURL   mushroom.TopologyURL
	hmacSecret     string
	extRoutePub    string
}

func newExtPnPFixture1(t *testing.T) *extPnPFixture1 {
	t.Helper()
	closeTopologyHandler(t)
	requireIsolatedTopologyHandler(t)

	hostName := testEndpointID(t, "ext1-host")
	extName := testEndpointID(t, "ext1-ext")
	hostMainEP := protocolEndpoint(t, "ext1-host-main", "tcp")
	hostMgrEP := protocolEndpoint(t, "ext1-host-mgr", "tcp")
	extMainEP := protocolEndpoint(t, "ext1-ext-main", "tcp")
	extMgrEP := protocolEndpoint(t, "ext1-ext-mgr", "tcp")

	hostMgrPub, hostMgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	hostMainPub, hostMainSec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	extMgrPub, extMgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	configPath := testConfigPath(t)
	moduleURL := lifecycleHostModuleURL(t)
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)

	hostService := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      hostName,
		ModuleUrl: moduleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, hostMgrPub).
			Set(ManagerSecretKeyParameter, hostMgrSec),
		Handlers: []topologyConfig.Handler{
			topologyConfig.IndependentHandler{
				Type:     topologyConfig.SyncReplierType,
				Category: DefaultHandlerCategory,
				Endpoint: hostMainEP,
				CommandDeps: []topologyConfig.DepService{{
					Name:       pnpCmdHello,
					Extensions: []string{fmt.Sprintf("pkg:$?var=services[name:%s]", extName)},
				}},
			},
			topologyConfig.IndependentHandler{
				Type:     topologyConfig.SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: hostMgrEP,
			},
		},
	}
	extStub := topologyConfig.Service{
		Type:      topologyConfig.ExtensionType,
		Name:      extName,
		ModuleUrl: moduleURL,
		Handlers: []topologyConfig.Handler{
			topologyConfig.ExtensionHandler{
				IndependentHandler: topologyConfig.IndependentHandler{
					Type:     topologyConfig.SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: message.NewEndpoint(testEndpointID(t, "stub-ext-main"), 0),
				},
				Inbounds: map[string][]string{},
			},
		},
	}
	require.NoError(t, appConfig.AddService(hostService, rootServicesParent))
	require.NoError(t, appConfig.AddService(extStub, rootServicesParent))
	require.NoError(t, appConfig.Save())

	ext, err := NewExt(extName)
	require.NoError(t, err)
	requireTopologyFilepath(t, ext, configPath)
	extPnPSetExtensionMushroomURL(t, ext, configPath)
	require.NoError(t, ext.SetServiceConfig(extPnPExtensionConfig(extName, extMainEP, extMgrEP, extMgrPub, extMgrSec, moduleURL)))

	hostServiceURL := pnpServiceURL(t, hostName)
	callerManagerLink := hostServiceURL.New(ServiceManagerCategory)
	allowParams := topologyConfig.Service{Parameters: datatype.New()}
	mushroom.AddAllowedPublicKey(&allowParams, callerManagerLink, hostServiceURL.ResourcePublicKey())
	if allowed, ok := allowParams.Parameters["allowed"].(map[string]any); ok {
		if managerAllowed, ok := allowed[ServiceManagerCategory].(map[string]any); ok {
			managerAllowed[callerManagerLink.String()] = hostMgrPub
		}
	}
	require.NoError(t, ext.SetServiceParams(allowParams.Parameters))
	require.NoError(t, ext.Route(pnpCmdHello, func(req message.RequestInterface) message.ReplyInterface {
		return req.Ok(datatype.New().Set("message", "from-extension"))
	}, DefaultHandlerCategory))

	hostManagerURL, err := mushroom.As("*pkg:$?var=services[name:"+hostName+"]", ServiceManagerCategory)
	require.NoError(t, err)
	extHelloURL := pnpRouteURL(t, extName, DefaultHandlerCategory, pnpCmdHello)
	hostHelloURL := pnpRouteURL(t, hostName, DefaultHandlerCategory, pnpCmdHello)

	return &extPnPFixture1{
		configPath:     configPath,
		ext:            ext,
		extMain:        extMainEP,
		extMgr:         extMgrEP,
		extMgrPub:      extMgrPub,
		hostName:       hostName,
		extName:        extName,
		hostMgrPub:     hostMgrPub,
		hostMgrSec:     hostMgrSec,
		hostMainPub:    hostMainPub,
		hostMainSec:    hostMainSec,
		hostManagerURL: hostManagerURL,
		extHelloURL:    extHelloURL,
		hostHelloURL:   hostHelloURL,
		hmacSecret:     message.GenerateSecret(),
	}
}

func extPnPImitateHostHandshakeOnExtension(t *testing.T, fx *extPnPFixture1) {
	t.Helper()
	extMgrPub := fx.ext.manager.PublicKey()
	require.NotEmpty(t, extMgrPub)

	t.Log("Imitate host manager: WhitelistCaller on extension manager.")
	whitelistClient := pnpHostManagerClient(t, fx.extMgr, extMgrPub, fx.hostMgrSec, "", "")
	defer func() { _ = whitelistClient.Close() }()
	pnpRequestSignedWhitelistCaller(t, fx.hostMgrSec, fx.hostManagerURL, fx.hmacSecret, whitelistClient)

	t.Log("Imitate host manager: SecureOutbounds (extension hello → host hello).")
	secureClient := pnpHostManagerClient(t, fx.extMgr, extMgrPub, fx.hostMgrSec, fx.hmacSecret, manager.SecureOutbounds)
	defer func() { _ = secureClient.Close() }()
	fx.extRoutePub = pnpRequestSecureOutbounds(t, fx.hostManagerURL, fx.extHelloURL, fx.hostHelloURL, fx.hostMainPub, fx.hmacSecret, secureClient)
}

func TestPnPExtUnit1ExtensionAloneHostImitator(t *testing.T) {
	fx := newExtPnPFixture1(t)
	t.Cleanup(func() {
		_ = fx.ext.Stop()
		closeTopologyHandler(t)
	})

	t.Log("=== PnP ext unit 1: Extension alone, host imitator ===")
	require.NoError(t, fx.ext.Start())

	t.Run("step_1_imitator_ok_outside_denied", func(t *testing.T) {
		extPub := extPnPMainPublicKey(t, fx.extMain)

		extPnPImitateHostHandshakeOnExtension(t, fx)
		require.NotEmpty(t, fx.extRoutePub)

		// Host-main CURVE identity + HMAC from SecureOutbounds can call the extension.
		hostMainURL, err := mushroom.As("*pkg:$?var=services[name:"+fx.hostName+"]", DefaultHandlerCategory)
		require.NoError(t, err)
		zap.AuthCurveAdd(fx.ext.mushroomURL.New(DefaultHandlerCategory).String(), fx.hostMainPub)
		_ = hostMainURL

		client, err := protocolClient.NewSyncReplier(fx.extMain.Id, fx.extMain.Port)
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Close() })
		client.Timeout(pnpClientTimeout)
		client.Attempt(pnpClientAttempt)
		client.Allow(extPub)
		client.Secure(fx.hostMainSec)
		require.NoError(t, client.Whitelist(pnpCmdHello, fx.hmacSecret))

		reply, err := pnpRequest(t, client, pnpCmdHello)
		require.NoError(t, err)
		require.True(t, reply.IsOK(), reply.ErrorMessage())
		msg, err := reply.ReplyParameters().StringValue("message")
		require.NoError(t, err)
		require.Equal(t, "from-extension", msg)
		t.Log("OK: host imitator reached extension")

		// A different caller that only knows the extension public key is denied.
		extPnPRequireOutsideDenied(t, fx.ext, fx.extMain, extPub, pnpCmdHello)
	})
}
