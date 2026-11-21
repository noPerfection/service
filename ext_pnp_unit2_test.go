package service

/*
PnP ext unit 2 — real Independent replaces the host imitator (unit 1).

Variant 1 (proxy): Independent + Proxy command dep, two commands (hello, greeting).
Variant 2 (extension): Independent + Extension command dep; Independent hello handleFunc
dials the extension via NPAC. Outside callers to the extension are denied.

Run:
  go test -count=1 -run TestPnPExtUnit2 -v .
*/

import (
	"fmt"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/message"
	"github.com/stretchr/testify/require"
)

func TestPnPExtUnit2RealIndependent(t *testing.T) {
	t.Run("variant_1_proxy", func(t *testing.T) {
		t.Log("=== PnP ext unit 2 variant 1: Independent + Proxy, two commands ===")
		closeTopologyHandler(t)
		t.Cleanup(func() { closeTopologyHandler(t) })

		configPath := testConfigPath(t)
		moduleURL := lifecycleHostModuleURL(t)
		proxyName := testEndpointID(t, "ext2-proxy")
		hostName := testEndpointID(t, "ext2-host")

		proxy, proxyEP := pnpUnit11NewProxy(t, proxyName, configPath, moduleURL,
			[]string{pnpCmdHello, extPnPCmdGreeting}, pnpHelloProxyHandler)
		host, _ := pnpUnit11NewIndependent(t, hostName, configPath, moduleURL, "", proxyName, pnpCmdHello)
		// Add greeting command dep on the same proxy for the two-command baseline.
		require.NoError(t, host.SetCommandDeps(Dependency{
			Name:    extPnPCmdGreeting,
			Proxies: []string{fmt.Sprintf("pkg:$?var=services[name:%s]", proxyName)},
		}))
		require.NoError(t, host.Route(pnpCmdHello, func(req message.RequestInterface) message.ReplyInterface {
			return req.Ok(datatype.New().Set("message", "host-hello"))
		}, DefaultHandlerCategory))
		require.NoError(t, host.Route(extPnPCmdGreeting, func(req message.RequestInterface) message.ReplyInterface {
			return req.Ok(datatype.New().Set("message", "host-greeting"))
		}, DefaultHandlerCategory))

		t.Cleanup(func() {
			_ = host.Stop()
			_ = proxy.Stop()
		})

		require.NoError(t, proxy.Start())
		require.NoError(t, host.Start())
		time.Sleep(extPnPHandshakeSettle)

		pnpUnit11RequireMessage(t, proxyEP, pnpCmdHello, "host-hello")
		pnpUnit11RequireMessage(t, proxyEP, extPnPCmdGreeting, "host-greeting")
	})

	t.Run("variant_2_extension", func(t *testing.T) {
		t.Log("=== PnP ext unit 2 variant 2: Independent + Extension via handleFunc ===")
		closeTopologyHandler(t)
		t.Cleanup(func() { closeTopologyHandler(t) })

		configPath := testConfigPath(t)
		moduleURL := lifecycleHostModuleURL(t)
		extName := testEndpointID(t, "ext2-ext")
		hostName := testEndpointID(t, "ext2-host")

		ext, extEP, _, _ := extPnPNewExtension(t, extName, configPath, moduleURL, map[string]string{
			pnpCmdHello:      "ext-hello",
			extPnPCmdGreeting: "ext-greeting",
		})
		host, hostEP := extPnPNewIndependent(t, hostName, configPath, moduleURL, nil, map[string][]string{
			pnpCmdHello: {extName},
		})
		require.NoError(t, host.Route(pnpCmdHello, extPnPCallExtFromHandleFunc(extEP, pnpCmdHello, "via-host:"), DefaultHandlerCategory))
		require.NoError(t, host.Route(extPnPCmdGreeting, func(req message.RequestInterface) message.ReplyInterface {
			return req.Ok(datatype.New().Set("message", "host-greeting-local"))
		}, DefaultHandlerCategory))

		t.Cleanup(func() {
			_ = host.Stop()
			_ = ext.Stop()
		})

		require.NoError(t, ext.Start())
		require.NoError(t, host.Start())
		time.Sleep(extPnPHandshakeSettle)

		pnpUnit11RequireMessage(t, hostEP, pnpCmdHello, "via-host:ext-hello")
		pnpUnit11RequireMessage(t, hostEP, extPnPCmdGreeting, "host-greeting-local")

		// Outside the independent: knows the extension public key but is not the host
		// (no HMAC whitelist / not the secured caller). Must not succeed.
		extPub := extPnPMainPublicKey(t, extEP)
		extPnPRequireOutsideDenied(t, ext, extEP, extPub, pnpCmdHello)
	})
}
