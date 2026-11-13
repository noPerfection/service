// Shared plug-and-play (PnP) helpers for proxy_pnp_unit{1,2,3,4,5,6,7}_test.go and pnp_chain_test.go.
package service

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	protocolClient "github.com/noPerfection/protocol/client"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/handlers"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/mushroom"
	topologyConfig "github.com/noPerfection/topology/config"
	"github.com/stretchr/testify/require"
)

const (
	pnpCmdHello   = "hello"
	pnpCmdForward = "forward"

	// Client → proxy main handler (REQ wait for reply).
	pnpClientTimeout = time.Second
	// Unit 1: proxy not started yet.
	pnpPreStartTimeout = 150 * time.Millisecond
	// Proxy Forward() → downstream handler (SetOutboundRequestOptions); keep short in PnP tests.
	pnpForwardOutboundTimeout = 150 * time.Millisecond
	pnpClientAttempt          = uint8(1)
)

func pnpHelloWorldHandler(req ProxyRequest) ProxyReply {
	return ProxyReply{Reply: *req.Ok(datatype.New().Set("message", "hello world")).(*Reply)}
}

func pnpChainMinimalProxyService(name string, mainEP, mgrEP message.Endpoint, mgrPub, mgrSec, moduleURL string) topologyConfig.Service {
	return topologyConfig.Service{
		Type:      topologyConfig.ProxyType,
		Name:      name,
		ModuleUrl: moduleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, mgrPub).
			Set(ManagerSecretKeyParameter, mgrSec),
		Handlers: []topologyConfig.Handler{
			topologyConfig.ProxyHandler{
				IndependentHandler: topologyConfig.IndependentHandler{
					Type:     topologyConfig.SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: mainEP,
				},
				Routes: []string{pnpCmdForward},
			},
			topologyConfig.IndependentHandler{
				Type:     topologyConfig.SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: mgrEP,
			},
		},
	}
}

func pnpChainHostStubService(hostName string, mgrEP message.Endpoint, mgrPub, mgrSec, moduleURL string) topologyConfig.Service {
	return topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      hostName,
		ModuleUrl: moduleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, mgrPub).
			Set(ManagerSecretKeyParameter, mgrSec),
		Handlers: []topologyConfig.Handler{
			topologyConfig.IndependentHandler{
				Type:     topologyConfig.SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: mgrEP,
			},
		},
	}
}

func newPnPHostImitatorFixture(t *testing.T, appConfig *topologyConfig.NoPerfection, moduleURL string) *pnpHostImitatorFixture {
	t.Helper()
	hostName := testEndpointID(t, "pnp-chain-host")
	hostMgr := protocolEndpoint(t, "pnp-chain-host-mgr", "tcp")
	hostMgrPub, hostMgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	require.NoError(t, appConfig.AddService(pnpChainHostStubService(hostName, hostMgr, hostMgrPub, hostMgrSec, moduleURL), rootServicesParent))
	hostManagerURL, err := mushroom.As("*pkg:$?var=services[name:"+hostName+"]", ServiceManagerCategory)
	require.NoError(t, err)
	return &pnpHostImitatorFixture{
		ManagerURL:    hostManagerURL,
		Mgr:           hostMgr,
		MgrPub:        hostMgrPub,
		MgrSec:        hostMgrSec,
		HMACSecret:    message.GenerateSecret(),
		InboundEdges:  map[string]manager.EdgeConnectionMsg{},
		OutboundEdges: map[string]manager.EdgeConnectionMsg{},
	}
}

func newPnPProxyFixture(
	t *testing.T,
	configPath string,
	appConfig *topologyConfig.NoPerfection,
	host *pnpHostImitatorFixture,
	label, mainID, mgrID string,
	moduleURL string,
	forwardRoute handlers.ProxyHandleFunc,
) *pnpProxyFixture {
	t.Helper()

	name := testEndpointID(t, label)
	main := protocolEndpoint(t, mainID, "tcp")
	mgr := protocolEndpoint(t, mgrID, "tcp")
	mgrPub, mgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	svc := pnpChainMinimalProxyService(name, main, mgr, mgrPub, mgrSec, moduleURL)
	require.NoError(t, appConfig.AddService(svc, rootServicesParent))

	proxy, err := NewProxy(name)
	require.NoError(t, err)
	proxy.SetOutboundRequestOptions(pnpForwardOutboundTimeout, pnpClientAttempt)
	requireTopologyFilepath(t, proxy, configPath)
	setProxyMushroomURL(t, proxy, configPath)
	require.NoError(t, proxy.SetServiceConfig(svc))
	require.NoError(t, proxy.Route(pnpCmdForward, forwardRoute, DefaultHandlerCategory))

	managerURL, err := mushroom.As("*pkg:$?var=services[name:"+name+"]", ServiceManagerCategory)
	require.NoError(t, err)

	fx := &pnpProxyFixture{
		Proxy:      proxy,
		Main:       main,
		Mgr:        mgr,
		Name:       name,
		MgrPub:     mgrPub,
		MgrSec:     mgrSec,
		ManagerURL: managerURL,
		ForwardURL: pnpRouteURL(t, name, DefaultHandlerCategory, pnpCmdForward),
	}
	fx.HostClient = pnpHostManagerClient(t, fx.Mgr, fx.MgrPub, host.MgrSec, host.HMACSecret, manager.EvaluateStatus, manager.SecureInboundCon)
	t.Cleanup(func() { _ = fx.HostClient.Close() })
	return fx
}

// pnpRenewProxy reinstantiates a crashed proxy: same service name and endpoints, new manager keys, SetService (not AddService).
func pnpRenewProxy(
	t *testing.T,
	configPath string,
	appConfig *topologyConfig.NoPerfection,
	host *pnpHostImitatorFixture,
	prev *pnpProxyFixture,
	moduleURL string,
	forwardRoute handlers.ProxyHandleFunc,
) *pnpProxyFixture {
	t.Helper()
	if prev.HostClient != nil {
		_ = prev.HostClient.Close()
	}
	mgrPub, mgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	svc := pnpChainMinimalProxyService(prev.Name, prev.Main, prev.Mgr, mgrPub, mgrSec, moduleURL)
	require.NoError(t, appConfig.SetService(svc, rootServicesParent))

	proxy, err := NewProxy(prev.Name)
	require.NoError(t, err)
	proxy.SetOutboundRequestOptions(pnpForwardOutboundTimeout, pnpClientAttempt)
	requireTopologyFilepath(t, proxy, configPath)
	setProxyMushroomURL(t, proxy, configPath)
	require.NoError(t, proxy.SetServiceConfig(svc))
	require.NoError(t, proxy.Route(pnpCmdForward, forwardRoute, DefaultHandlerCategory))

	fx := &pnpProxyFixture{
		Proxy:      proxy,
		Main:       prev.Main,
		Mgr:        prev.Mgr,
		Name:       prev.Name,
		MgrPub:     mgrPub,
		MgrSec:     mgrSec,
		ManagerURL: prev.ManagerURL,
		ForwardURL: prev.ForwardURL,
	}
	fx.HostClient = pnpHostManagerClient(t, fx.Mgr, fx.MgrPub, host.MgrSec, host.HMACSecret, manager.EvaluateStatus, manager.SecureInboundCon)
	return fx
}

func pnpHelloProxyHandler(req ProxyRequest) ProxyReply {
	reply, err := req.Forward()
	if err != nil {
		return ProxyReply{Reply: *req.Fail(err.Error()).(*Reply)}
	}
	return reply
}

func pnpProxyClient(t *testing.T, endpoint message.Endpoint, timeout time.Duration) *protocolClient.SyncReplierClient {
	t.Helper()
	client, err := protocolClient.NewSyncReplier(endpoint.Id, endpoint.Port)
	require.NoError(t, err)
	client.Timeout(timeout)
	client.Attempt(pnpClientAttempt)
	return client
}

func pnpRequest(t *testing.T, client *protocolClient.SyncReplierClient, command string) (message.ReplyInterface, error) {
	t.Helper()
	return client.Request(&message.Request{
		Command:    command,
		Parameters: datatype.New(),
	})
}

func requirePnPNoCurveKey(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "no-curve-key",
		"expected no-curve-key (npac outbound unset)")
}

func requirePnPForwardReplyNotWhitelisted(t *testing.T, reply message.ReplyInterface) {
	t.Helper()
	require.False(t, reply.IsOK())
	lower := strings.ToLower(reply.ErrorMessage())
	require.True(t, strings.Contains(lower, "whitelist") || strings.Contains(lower, "access-denied"),
		"expected not-whitelisted / access-denied error, got: %s", reply.ErrorMessage())
}

func requirePnPForwardReplyNoOutbounds(t *testing.T, reply message.ReplyInterface) {
	t.Helper()
	require.False(t, reply.IsOK())
	require.Contains(t, reply.ErrorMessage(), "no outbounds")
}

// pnpRequireForwardNoOutbounds sends forward and requires a failed reply: proxified handler has no outbounds.
func pnpRequireForwardNoOutbounds(t *testing.T, client *protocolClient.SyncReplierClient) string {
	t.Helper()
	reply, err := pnpRequest(t, client, pnpCmdForward)
	require.NoError(t, err)
	requirePnPForwardReplyNoOutbounds(t, reply)
	return reply.ErrorMessage()
}

// pnpRequireForwardClientTimeout sends forward and requires a client-side request timeout.
func pnpRequireForwardClientTimeout(t *testing.T, client *protocolClient.SyncReplierClient) {
	t.Helper()
	_, err := pnpRequest(t, client, pnpCmdForward)
	requirePnPRequestTimeout(t, err)
}

func requirePnPForwardReplyRequestTimeout(t *testing.T, reply message.ReplyInterface) {
	t.Helper()
	require.False(t, reply.IsOK())
	lower := strings.ToLower(reply.ErrorMessage())
	require.Contains(t, lower, "request-timeout")
	require.True(t,
		strings.Contains(lower, "request-timeout"),
		"expected downstream hop timeout detail, got: %s", reply.ErrorMessage())
}

// pnpRequireForwardOutboundRequestTimeout sends forward and requires a failed reply from a timed-out outbound hop.
func pnpRequireForwardOutboundRequestTimeout(t *testing.T, client *protocolClient.SyncReplierClient) string {
	t.Helper()
	reply, err := pnpRequest(t, client, pnpCmdForward)
	require.NoError(t, err)
	requirePnPForwardReplyRequestTimeout(t, reply)
	return reply.ErrorMessage()
}

// pnpRequireForwardRequestOK sends forward once and requires success with the given reply message field.
func pnpRequireForwardRequestOK(t *testing.T, client *protocolClient.SyncReplierClient, expectMessage string) string {
	t.Helper()
	reply, err := pnpRequest(t, client, pnpCmdForward)
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())
	msg, err := reply.ReplyParameters().StringValue("message")
	require.NoError(t, err)
	require.Equal(t, expectMessage, msg)
	return msg
}

func requirePnPRequestTimeout(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	if errors.Is(err, message.ErrReqTimeout) {
		return
	}
	lower := strings.ToLower(err.Error())
	require.True(t, strings.Contains(lower, "timeout"), "expected timeout error, got: %v", err)
}
