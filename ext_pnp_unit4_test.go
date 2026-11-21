package service

/*
PnP ext unit 4 — Independent with one handler-dep extension and one command-dep extension.

Independent has hello (command dep) and greeting (no command dep).

- Command-dep ext available for hello, not for greeting.
- Handler-dep ext available for greeting, not for hello (command-dep command).
- Handler-dep ext available inside the command-dep extension's handleFunc.

Run:
  go test -count=1 -run TestPnPExtUnit4 -v .
*/

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	protocolClient "github.com/noPerfection/protocol/client"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/topology"
	"github.com/stretchr/testify/require"
)

func TestPnPExtUnit4HandlerAndCommandDep(t *testing.T) {
	t.Log("=== PnP ext unit 4: handler-dep + command-dep availability ===")
	closeTopologyHandler(t)
	t.Cleanup(func() { closeTopologyHandler(t) })

	configPath := testConfigPath(t)
	moduleURL := lifecycleHostModuleURL(t)
	cmdExtName := testEndpointID(t, "ext4-cmd")
	handlerExtName := testEndpointID(t, "ext4-handler")
	hostName := testEndpointID(t, "ext4-host")

	handlerExt, handlerExtEP, _, _ := extPnPNewExtension(t, handlerExtName, configPath, moduleURL, map[string]string{
		pnpCmdHello:       "handler-ext",
		extPnPCmdGreeting: "handler-ext",
	})

	// Command-dep extension dials the handler-dep extension from its hello route
	// (proves handler-dep is available inside the command-dep extension).
	cmdExt, cmdExtEP, _, _ := extPnPNewExtension(t, cmdExtName, configPath, moduleURL, map[string]string{})
	require.NoError(t, cmdExt.Route(pnpCmdHello, func(req message.RequestInterface) message.ReplyInterface {
		client, err := protocolClient.NewSyncReplier(handlerExtEP.Id, handlerExtEP.Port)
		if err != nil {
			return req.Fail(fmt.Sprintf("dial handler-ext: %v", err))
		}
		defer func() { _ = client.Close() }()
		client.Timeout(pnpClientTimeout)
		client.Attempt(pnpClientAttempt)
		reply, err := client.Request(&message.Request{Command: pnpCmdHello, Parameters: datatype.New()})
		if err != nil {
			return req.Fail(fmt.Sprintf("handler-ext request: %v", err))
		}
		if !reply.IsOK() {
			return req.Fail(reply.ErrorMessage())
		}
		msg, _ := reply.ReplyParameters().StringValue("message")
		return req.Ok(datatype.New().Set("message", "cmd-ext-saw:"+msg))
	}, DefaultHandlerCategory))

	host, hostEP := extPnPNewIndependent(t, hostName, configPath, moduleURL,
		[]string{handlerExtName},
		map[string][]string{pnpCmdHello: {cmdExtName}},
	)

	require.NoError(t, host.Route(pnpCmdHello, extPnPCallExtFromHandleFunc(cmdExtEP, pnpCmdHello, ""), DefaultHandlerCategory))
	require.NoError(t, host.Route(extPnPCmdGreeting, extPnPCallExtFromHandleFunc(handlerExtEP, extPnPCmdGreeting, ""), DefaultHandlerCategory))

	t.Cleanup(func() {
		_ = host.Stop()
		_ = cmdExt.Stop()
		_ = handlerExt.Stop()
	})

	require.NoError(t, handlerExt.Start())
	require.NoError(t, cmdExt.Start())
	require.NoError(t, host.Start())
	time.Sleep(extPnPHandshakeSettle)

	tp, err := topology.NewClient()
	require.NoError(t, err)
	t.Cleanup(func() { _ = tp.Close() })
	hostDeref := "*pkg:$?var=services[name:" + hostName + "]&category=" + DefaultHandlerCategory

	helloFacades, err := tp.GetExtensionFacades(hostDeref, pnpCmdHello)
	require.NoError(t, err)
	require.Len(t, helloFacades, 1)
	require.Contains(t, helloFacades[0], "services[name:"+cmdExtName+"]")
	require.False(t, strings.Contains(strings.Join(helloFacades, "\n"), handlerExtName),
		"handler-dep must not be in the hello command-dep list")

	greetingFacades, err := tp.GetExtensionFacades(hostDeref, extPnPCmdGreeting)
	require.NoError(t, err)
	require.Len(t, greetingFacades, 1)
	require.Contains(t, greetingFacades[0], "services[name:"+handlerExtName+"]")

	// Command dep available for hello; handler-dep visible inside command-dep extension.
	pnpUnit11RequireMessage(t, hostEP, pnpCmdHello, "cmd-ext-saw:handler-ext")
	// Handler dep available for greeting.
	pnpUnit11RequireMessage(t, hostEP, extPnPCmdGreeting, "handler-ext")
}
