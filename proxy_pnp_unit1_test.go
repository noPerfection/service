package service

/*
PnP unit 1 — standalone proxy (depends on TestServiceLifecycle in service_lifecycle_test.go).
Each PnP unit builds on the previous one; unit 2 extends unit 1, unit 3 extends unit 2.

Purpose: proxy alone with no peer proxy or independent service (no real downstream; only local routes).

step_1_proxy_not_started: request before Start() — client times out (no listener).
step_2_after_start_local_hello: after Start(), local hello succeeds.
step_3_after_start_forward_without_outbounds: forward fails — no outbound targets configured.

Run:
go test -count=1 -run TestPnPProxyUnit1 -v ./...
*/

import (
	"testing"

	"github.com/noPerfection/protocol/message"
	"github.com/stretchr/testify/require"
)

type pnpProxyFixture1 struct {
	proxy        *Proxy
	mainEndpoint message.Endpoint
}

func newPnPProxyFixture1(t *testing.T) *pnpProxyFixture1 {
	t.Helper()
	closeTopologyHandler(t)
	requireIsolatedTopologyHandler(t)

	proxyName := testEndpointID(t, "pnp-proxy")
	mainEndpoint := protocolEndpoint(t, "pnp-main", "tcp")
	managerEndpoint := protocolEndpoint(t, "pnp-manager", "tcp")

	proxy, err := NewProxy(proxyName)
	require.NoError(t, err)
	proxy.SetOutboundRequestOptions(pnpClientTimeout, pnpClientAttempt)
	configPath := testConfigPath(t)
	requireTopologyFilepath(t, proxy, configPath)
	hostModuleURL := lifecycleHostModuleURL(t)

	require.NoError(t, proxy.SetServiceConfig(Config{
		Type:      ProxyType,
		Name:      proxyName,
		ModuleUrl: hostModuleURL,
		Handlers: []Handler{
			ProxyHandler{
				IndependentHandler: IndependentHandler{
					Type:     SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: mainEndpoint,
				},
				Routes: []string{pnpCmdHello, pnpCmdForward},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: managerEndpoint,
			},
		},
	}))

	require.NoError(t, proxy.Route(pnpCmdHello, pnpHelloWorldHandler, DefaultHandlerCategory))
	require.NoError(t, proxy.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))

	t.Cleanup(func() {
		if proxy != nil {
			_ = proxy.Stop()
		}
		closeTopologyHandler(t)
		requireIsolatedTopologyHandler(t)
	})

	return &pnpProxyFixture1{
		proxy:        proxy,
		mainEndpoint: mainEndpoint,
	}
}

func TestPnPProxyUnit1LifecycleWithoutOutbounds(t *testing.T) {
	t.Log("=== PnP unit 1: lifecycle without outbounds ===")

	fixture := newPnPProxyFixture1(t)

	t.Run("step_1_proxy_not_started", func(t *testing.T) {
		t.Log("Proxy is configured and routes are registered, but Start() has not been called.")
		t.Log("Nothing is listening on the main TCP endpoint yet — the client must time out.")

		client := pnpProxyClient(t, fixture.mainEndpoint, pnpPreStartTimeout)
		t.Cleanup(func() { _ = client.Close() })

		_, err := pnpRequest(t, client, pnpCmdHello)
		requirePnPRequestTimeout(t, err)
		t.Log("OK: hello timed out as expected (no listener).")
	})

	t.Log("--- Starting proxy ---")
	require.NoError(t, fixture.proxy.Start())
	t.Log("Proxy started; proxified main handler is listening.")

	startedClient := pnpProxyClient(t, fixture.mainEndpoint, pnpClientTimeout)
	t.Cleanup(func() { _ = startedClient.Close() })

	t.Run("step_2_after_start_local_hello", func(t *testing.T) {
		t.Log("Service is up. Sending hello (local handler, no forward/outbounds needed).")

		reply, err := pnpRequest(t, startedClient, pnpCmdHello)
		require.NoError(t, err)
		require.True(t, reply.IsOK(), reply.ErrorMessage())
		msg, err := reply.ReplyParameters().StringValue("message")
		require.NoError(t, err)
		require.Equal(t, "hello world", msg)

		t.Logf("OK: hello replied %q.", msg)
	})

	t.Run("step_3_after_start_forward_without_outbounds", func(t *testing.T) {
		t.Log("Sending forward — handler calls Forward(); no outbound targets are configured.")

		forwardReply, err := pnpRequest(t, startedClient, pnpCmdForward)
		require.NoError(t, err)
		require.False(t, forwardReply.IsOK())
		require.Contains(t, forwardReply.ErrorMessage(), "no outbounds")

		t.Logf("OK: forward failed as expected: %s", forwardReply.ErrorMessage())
	})
}
