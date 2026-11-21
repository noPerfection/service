package service

/*
PnP ext unit 5 — Independent with four extensions (TODO step 6).

Two handler-dep extensions, two command-dep extensions. Independent has three commands.
Handler-dep A is available in handler-dep B and in the independent's second command.
Both command-dep extensions are available from the command-dep command's handleFunc.

Run:
  go test -count=1 -run TestPnPExtUnit5 -v .
*/

import (
	"fmt"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	protocolClient "github.com/noPerfection/protocol/client"
	"github.com/noPerfection/protocol/message"
	"github.com/stretchr/testify/require"
)

const extPnPCmdThird = "third"

func TestPnPExtUnit5FourExtensions(t *testing.T) {
	t.Log("=== PnP ext unit 5: two handler-dep + two command-dep extensions ===")
	closeTopologyHandler(t)
	t.Cleanup(func() { closeTopologyHandler(t) })

	configPath := testConfigPath(t)
	moduleURL := lifecycleHostModuleURL(t)
	h1Name := testEndpointID(t, "ext5-h1")
	h2Name := testEndpointID(t, "ext5-h2")
	c1Name := testEndpointID(t, "ext5-c1")
	c2Name := testEndpointID(t, "ext5-c2")
	hostName := testEndpointID(t, "ext5-host")

	h1, h1EP, _, _ := extPnPNewExtension(t, h1Name, configPath, moduleURL, map[string]string{
		extPnPCmdGreeting: "handler-1",
		pnpCmdHello:       "handler-1",
	})
	h2, h2EP, _, _ := extPnPNewExtension(t, h2Name, configPath, moduleURL, map[string]string{})
	// Handler-dep sibling: h2 dials h1.
	require.NoError(t, h2.Route(extPnPCmdGreeting, func(req message.RequestInterface) message.ReplyInterface {
		client, err := protocolClient.NewSyncReplier(h1EP.Id, h1EP.Port)
		if err != nil {
			return req.Fail(err.Error())
		}
		defer func() { _ = client.Close() }()
		client.Timeout(pnpClientTimeout)
		client.Attempt(pnpClientAttempt)
		reply, err := client.Request(&message.Request{Command: extPnPCmdGreeting, Parameters: datatype.New()})
		if err != nil {
			return req.Fail(err.Error())
		}
		if !reply.IsOK() {
			return req.Fail(reply.ErrorMessage())
		}
		msg, _ := reply.ReplyParameters().StringValue("message")
		return req.Ok(datatype.New().Set("message", "h2-saw:"+msg))
	}, DefaultHandlerCategory))

	c1, c1EP, _, _ := extPnPNewExtension(t, c1Name, configPath, moduleURL, map[string]string{
		pnpCmdHello: "cmd-1",
	})
	c2, c2EP, _, _ := extPnPNewExtension(t, c2Name, configPath, moduleURL, map[string]string{
		pnpCmdHello: "cmd-2",
	})

	host, hostEP := extPnPNewIndependent(t, hostName, configPath, moduleURL,
		[]string{h1Name, h2Name},
		map[string][]string{pnpCmdHello: {c1Name, c2Name}},
	)

	require.NoError(t, host.Route(pnpCmdHello, func(req message.RequestInterface) message.ReplyInterface {
		m1, err1 := dialExt(c1EP, pnpCmdHello)
		if err1 != nil {
			return req.Fail("c1: " + err1.Error())
		}
		m2, err2 := dialExt(c2EP, pnpCmdHello)
		if err2 != nil {
			return req.Fail("c2: " + err2.Error())
		}
		return req.Ok(datatype.New().Set("message", m1+"+"+m2))
	}, DefaultHandlerCategory))
	require.NoError(t, host.Route(extPnPCmdGreeting, extPnPCallExtFromHandleFunc(h2EP, extPnPCmdGreeting, ""), DefaultHandlerCategory))
	require.NoError(t, host.Route(extPnPCmdThird, func(req message.RequestInterface) message.ReplyInterface {
		return req.Ok(datatype.New().Set("message", "third-local"))
	}, DefaultHandlerCategory))

	t.Cleanup(func() {
		_ = host.Stop()
		_ = h1.Stop()
		_ = h2.Stop()
		_ = c1.Stop()
		_ = c2.Stop()
	})

	require.NoError(t, h1.Start())
	require.NoError(t, h2.Start())
	require.NoError(t, c1.Start())
	require.NoError(t, c2.Start())
	require.NoError(t, host.Start())
	time.Sleep(extPnPHandshakeSettle)

	// Both command-dep extensions available in the command-dep handleFunc.
	pnpUnit11RequireMessage(t, hostEP, pnpCmdHello, "cmd-1+cmd-2")
	// Handler-dep available in other handler-dep and in the second independent command.
	pnpUnit11RequireMessage(t, hostEP, extPnPCmdGreeting, "h2-saw:handler-1")
	pnpUnit11RequireMessage(t, hostEP, extPnPCmdThird, "third-local")
}

func dialExt(endpoint message.Endpoint, command string) (string, error) {
	client, err := protocolClient.NewSyncReplier(endpoint.Id, endpoint.Port)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()
	client.Timeout(pnpClientTimeout)
	client.Attempt(pnpClientAttempt)
	reply, err := client.Request(&message.Request{Command: command, Parameters: datatype.New()})
	if err != nil {
		return "", err
	}
	if !reply.IsOK() {
		return "", fmt.Errorf("%s", reply.ErrorMessage())
	}
	return reply.ReplyParameters().StringValue("message")
}
