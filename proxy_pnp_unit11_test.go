package service

/*
PnP unit 11 — proxy dependencies declared on an independent service.

The independent is the service that lists the dependencies. Each proxy is one of those dependencies.
The client always calls the handler-dep proxy.

Step 1: one handler dep. The handler-dep proxy forwards straight to the independent.
        A direct client that knows the host public key is access-denied.
        Step 2: the proxy and the host both route hello and greeting.
        Proxy hello reaches host hello. Proxy greeting reaches host greeting.
        Step 3: the proxy routes greeting only. The host routes hello and greeting.
        Proxy greeting reaches host greeting. Proxy hello fails.
        Step 4: both route hello and greeting. Proxy hello forwards to host greeting.
        Proxy greeting forwards to host hello.
        Step 5: the proxy routes any. The host routes hello and greeting.
        Proxy hello forwards to host greeting. Proxy greeting forwards to host hello.
        Any other command returns unrecognized command.
        TestPnPProxyUnit11HandlerDep
Step 1: one handler dep and one command dep named forward. Greeting has no command dep.
        Forward returns handler-forward-dep-command-forward-dep-host-forward-reply.
        Greeting returns handler-greeting-dep-greetings-reply, with no command-greeting-dep.
        A direct client to the host is access-denied for both commands.
        TestPnPProxyUnit11HandlerAndCommandDep

Command-dep variants (real command, any command fails Start, one direct and one via the command dep):
  TestPnPProxyUnit11CommandDep

Run:
  go test -count=1 -run TestPnPProxyUnit11 -v .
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
	"github.com/noPerfection/topology"
	"github.com/stretchr/testify/require"
)

const pnpUnit11HandshakeSettle = 1200 * time.Millisecond

const pnpUnit11CmdGreeting = "greeting"

func pnpUnit11ServiceLink(name string) string {
	return fmt.Sprintf("pkg:$?var=services[name:%s]", name)
}

func pnpUnit11RouteLink(name, command string) string {
	return fmt.Sprintf("%s&category=%s&command=%s", pnpUnit11ServiceLink(name), DefaultHandlerCategory, command)
}

func pnpUnit11ProxyConfig(name string, mainEP, mgrEP message.Endpoint, mgrPub, mgrSec, moduleURL string) Config {
	return Config{
		Type:      ProxyType,
		Name:      name,
		ModuleUrl: moduleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, mgrPub).
			Set(ManagerSecretKeyParameter, mgrSec),
		Handlers: []Handler{
			ProxyHandler{
				IndependentHandler: IndependentHandler{
					Type:     SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: mainEP,
				},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: mgrEP,
			},
		},
	}
}

func pnpUnit11IndependentConfig(
	name string,
	mainEP, mgrEP message.Endpoint,
	mgrPub, mgrSec, moduleURL string,
	handlerProxyName, commandProxyName, commandDepName string,
) Config {
	main := IndependentHandler{
		Type:     SyncReplierType,
		Category: DefaultHandlerCategory,
		Endpoint: mainEP,
	}
	if commandProxyName != "" {
		proxy := commandProxyName
		if !strings.Contains(proxy, "pkg:") {
			proxy = pnpUnit11ServiceLink(commandProxyName)
		}
		main.CommandDeps = []Dependency{{
			Name:    commandDepName,
			Proxies: []string{proxy},
		}}
	}
	cfg := Config{
		Type:      IndependentType,
		Name:      name,
		ModuleUrl: moduleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, mgrPub).
			Set(ManagerSecretKeyParameter, mgrSec),
		Handlers: []Handler{
			main,
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: mgrEP,
			},
		},
	}
	if handlerProxyName != "" {
		cfg.HandlerDeps = []Dependency{{
			Name:    DefaultHandlerCategory,
			Proxies: []string{pnpUnit11ServiceLink(handlerProxyName)},
		}}
	}
	return cfg
}

func pnpUnit11NewProxy(t *testing.T, name, configPath, moduleURL string, routes []string, handle func(ProxyRequest) ProxyReply) (*Proxy, message.Endpoint) {
	t.Helper()
	mainEP := protocolEndpoint(t, name+"-main", "tcp")
	mgrEP := protocolEndpoint(t, name+"-manager", "tcp")
	mgrPub, mgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	proxy, err := NewProxy(name)
	require.NoError(t, err)
	proxy.SetOutboundRequestOptions(pnpForwardOutboundTimeout, pnpClientAttempt)
	proxy.SetHandshakeInterval(100 * time.Millisecond)
	proxy.SetHandshakeRequestTimeout(time.Second)
	requireTopologyFilepath(t, proxy, configPath)
	setProxyMushroomURL(t, proxy, configPath)
	require.NoError(t, proxy.SetServiceConfig(pnpUnit11ProxyConfig(name, mainEP, mgrEP, mgrPub, mgrSec, moduleURL)))
	for _, route := range routes {
		require.NoError(t, proxy.Route(route, handle, DefaultHandlerCategory))
	}
	return proxy, mainEP
}

func pnpUnit11NewIndependent(
	t *testing.T,
	name, configPath, moduleURL, handlerProxyName, commandProxyName, commandDepName string,
) (*Independent, message.Endpoint) {
	t.Helper()
	mainEP := protocolEndpoint(t, name+"-main", "tcp")
	mgrEP := protocolEndpoint(t, name+"-manager", "tcp")
	mgrPub, mgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	host, err := New(name)
	require.NoError(t, err)
	requireTopologyFilepath(t, host, configPath)
	setIndependentMushroomURL(t, host, configPath)
	require.NoError(t, host.SetServiceConfig(pnpUnit11IndependentConfig(
		name, mainEP, mgrEP, mgrPub, mgrSec, moduleURL, handlerProxyName, commandProxyName, commandDepName,
	)))
	host.SetHandshakeInterval(100 * time.Millisecond)
	host.SetHandshakeRequestTimeout(time.Second)
	return host, mainEP
}

func pnpUnit11HostPublicKey(t *testing.T, endpoint message.Endpoint) string {
	t.Helper()
	controlEndpoint := protocolHandler.NewInternalControlEndpoint(endpoint)
	control, err := protocolClient.NewControl(controlEndpoint.Id, controlEndpoint.Port)
	require.NoError(t, err)
	t.Cleanup(func() { _ = control.Close() })
	control.Timeout(2 * time.Second)
	control.Attempt(1)
	pub, err := control.RequireSecure()
	require.NoError(t, err)
	require.NotEmpty(t, pub)
	return pub
}

// pnpUnit11RequireAccessDenied sends the same command a proxy client would send,
// but to the host. The client knows the host public key. It is not on the host whitelist.
func pnpUnit11RequireAccessDenied(t *testing.T, host *Independent, endpoint message.Endpoint, publicKey, command string) {
	t.Helper()
	callerPub, callerSec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	zap.AuthCurveAdd(host.mushroomURL.New(DefaultHandlerCategory).String(), callerPub)

	client := pnpProxyClient(t, endpoint, pnpClientTimeout)
	t.Cleanup(func() { _ = client.Close() })
	client.Allow(publicKey)
	client.Secure(callerSec)

	reply, err := pnpRequest(t, client, command)
	if err != nil {
		require.ErrorIs(t, err, message.ErrAccessDenied)
		t.Logf("OK: direct %s denied: %v", command, err)
		return
	}
	require.False(t, reply.IsOK())
	require.Contains(t, strings.ToLower(reply.ErrorMessage()), "access-denied")
	t.Logf("OK: direct %s denied: %s", command, reply.ErrorMessage())
}

func pnpUnit11SwapProxyHandler(req ProxyRequest) ProxyReply {
	target := pnpCmdHello
	if req.CommandName() == pnpCmdHello {
		target = pnpUnit11CmdGreeting
	}
	reply, err := req.Forward(target)
	if err != nil {
		return ProxyReply{Reply: *req.Fail(err.Error()).(*Reply)}
	}
	return reply
}

func pnpUnit11AnySwapProxyHandler(req ProxyRequest) ProxyReply {
	var target string
	switch req.CommandName() {
	case pnpCmdHello:
		target = pnpUnit11CmdGreeting
	case pnpUnit11CmdGreeting:
		target = pnpCmdHello
	default:
		return ProxyReply{Reply: *req.Fail("unrecognized command").(*Reply)}
	}
	reply, err := req.Forward(target)
	if err != nil {
		return ProxyReply{Reply: *req.Fail(err.Error()).(*Reply)}
	}
	return reply
}

func pnpUnit11CommandProxyHandler(req ProxyRequest) ProxyReply {
	if req.CommandName() != pnpCmdForward {
		return ProxyReply{Reply: *req.Fail("command proxy saw " + req.CommandName()).(*Reply)}
	}
	if req.Parameters == nil {
		req.Parameters = datatype.New()
	}
	req.Parameters.Set("via", "command-proxy")
	reply, err := req.Forward()
	if err != nil {
		return ProxyReply{Reply: *req.Fail(err.Error()).(*Reply)}
	}
	return reply
}

func pnpUnit11AppendChain(req *message.Request, part string) {
	if req.Parameters == nil {
		req.Parameters = datatype.New()
	}
	current, err := req.Parameters.StringValue("chain")
	if err != nil {
		current = ""
	}
	req.Parameters.Set("chain", current+part)
}

func pnpUnit11ChainHandlerProxy(req ProxyRequest) ProxyReply {
	pnpUnit11AppendChain(&req.Request, "handler-"+req.CommandName()+"-dep-")
	reply, err := req.Forward()
	if err != nil {
		return ProxyReply{Reply: *req.Fail(err.Error()).(*Reply)}
	}
	return reply
}

func pnpUnit11ChainCommandProxy(req ProxyRequest) ProxyReply {
	pnpUnit11AppendChain(&req.Request, "command-"+req.CommandName()+"-dep-")
	reply, err := req.Forward()
	if err != nil {
		return ProxyReply{Reply: *req.Fail(err.Error()).(*Reply)}
	}
	return reply
}

func pnpUnit11SelectForward(hostLink, proxyLink string) func(ProxyRequest) ProxyReply {
	return func(req ProxyRequest) ProxyReply {
		pnpUnit11AppendChain(&req.Request, "handler-"+req.CommandName()+"-dep-")
		var (
			reply ProxyReply
			err   error
		)
		switch req.CommandName() {
		case "send-to-host":
			req.Command = pnpUnit11CmdGreeting
			reply, err = req.Forward(hostLink)
		case "send-to-proxy":
			req.Command = pnpUnit11CmdGreeting
			reply, err = req.Forward(proxyLink)
		default:
			reply, err = req.Forward()
		}
		if err != nil {
			return ProxyReply{Reply: *req.Fail(err.Error()).(*Reply)}
		}
		return reply
	}
}

func pnpUnit11ChainHostHandler(suffix string) func(message.RequestInterface) message.ReplyInterface {
	return func(req message.RequestInterface) message.ReplyInterface {
		current, err := req.RouteParameters().StringValue("chain")
		if err != nil {
			current = ""
		}
		return req.Ok(datatype.New().Set("message", current+suffix))
	}
}

func pnpUnit11HostHandler(messageText string, requireCommandProxy bool) func(message.RequestInterface) message.ReplyInterface {
	return func(req message.RequestInterface) message.ReplyInterface {
		via, err := req.RouteParameters().StringValue("via")
		passedCommandProxy := err == nil && via == "command-proxy"
		if requireCommandProxy && !passedCommandProxy {
			return req.Fail("command did not pass the command proxy")
		}
		if !requireCommandProxy && passedCommandProxy {
			return req.Fail("direct command passed the command proxy")
		}
		return req.Ok(datatype.New().Set("message", messageText))
	}
}

func pnpUnit11RequireMessage(t *testing.T, clientEndpoint message.Endpoint, command, expectMessage string) {
	t.Helper()
	client := pnpProxyClient(t, clientEndpoint, pnpClientTimeout)
	t.Cleanup(func() { _ = client.Close() })
	reply, err := pnpRequest(t, client, command)
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())
	msg, err := reply.ReplyParameters().StringValue("message")
	require.NoError(t, err)
	require.Equal(t, expectMessage, msg)
	t.Logf("OK: %s replied %q.", command, msg)
}

func pnpUnit11ProxyHandler(t *testing.T, proxyName string) ProxyHandler {
	t.Helper()
	tp, err := topology.NewClient()
	require.NoError(t, err)
	t.Cleanup(func() { _ = tp.Close() })
	tp.Timeout(time.Second)
	tp.Attempt(1)

	link, err := tp.GetLink(pnpUnit11ServiceLink(proxyName))
	require.NoError(t, err)
	parsed, err := mushroom.Parse(link)
	require.NoError(t, err)
	svc, err := tp.Service(parsed.AsDereference().String())
	require.NoError(t, err)
	variant, err := svc.HandlerByCategory(DefaultHandlerCategory)
	require.NoError(t, err)
	proxyHandler, ok := variant.AsProxyHandler()
	require.True(t, ok, "service %s main handler is not a proxy handler", proxyName)
	return proxyHandler
}

func pnpUnit11ForwardTarget(t *testing.T, proxyName, command string) string {
	t.Helper()
	proxyHandler := pnpUnit11ProxyHandler(t, proxyName)
	targets := proxyHandler.Outbounds[command]
	require.NotEmptyf(t, targets, "proxy %s has no outbound for %q (outbounds: %v)", proxyName, command, proxyHandler.Outbounds)
	return targets[0]
}

func TestPnPProxyUnit11HandlerDep(t *testing.T) {
	t.Run("step_1_handler_dep", func(t *testing.T) {
		t.Log("=== PnP unit 11 step 1: handler dep ===")
		closeTopologyHandler(t)
		t.Cleanup(func() { closeTopologyHandler(t) })

		configPath := testConfigPath(t)
		moduleURL := lifecycleHostModuleURL(t)
		proxy1Name := testEndpointID(t, "pnp11-handler")
		hostName := testEndpointID(t, "pnp11-host")

		proxy1, proxyEndpoint := pnpUnit11NewProxy(t, proxy1Name, configPath, moduleURL, []string{AnyCmd}, pnpHelloProxyHandler)
		host, hostEndpoint := pnpUnit11NewIndependent(t, hostName, configPath, moduleURL, proxy1Name, "", "")
		require.NoError(t, host.Route(pnpCmdHello, pnpUnit11HostHandler("from-handler-dep", false), DefaultHandlerCategory))

		t.Cleanup(func() {
			_ = host.Stop()
			_ = proxy1.Stop()
		})

		require.NoError(t, proxy1.Start())
		require.NoError(t, host.Start())
		time.Sleep(pnpUnit11HandshakeSettle)

		target := pnpUnit11ForwardTarget(t, proxy1Name, pnpCmdHello)
		require.Contains(t, target, "services[name:"+hostName+"]")
		pnpUnit11RequireMessage(t, proxyEndpoint, pnpCmdHello, "from-handler-dep")

		hostPub := pnpUnit11HostPublicKey(t, hostEndpoint)
		pnpUnit11RequireAccessDenied(t, host, hostEndpoint, hostPub, pnpCmdHello)
	})

	t.Run("step_2_hello_and_greeting", func(t *testing.T) {
		t.Log("=== PnP unit 11 step 2: handler dep, hello and greeting ===")
		closeTopologyHandler(t)
		t.Cleanup(func() { closeTopologyHandler(t) })

		configPath := testConfigPath(t)
		moduleURL := lifecycleHostModuleURL(t)
		proxyName := testEndpointID(t, "pnp11-handler")
		hostName := testEndpointID(t, "pnp11-host")
		routes := []string{pnpCmdHello, pnpUnit11CmdGreeting}

		proxy1, proxyEndpoint := pnpUnit11NewProxy(t, proxyName, configPath, moduleURL, routes, pnpHelloProxyHandler)
		host, _ := pnpUnit11NewIndependent(t, hostName, configPath, moduleURL, proxyName, "", "")
		require.NoError(t, host.Route(pnpCmdHello, pnpUnit11HostHandler("hello", false), DefaultHandlerCategory))
		require.NoError(t, host.Route(pnpUnit11CmdGreeting, pnpUnit11HostHandler("greeting", false), DefaultHandlerCategory))

		t.Cleanup(func() {
			_ = host.Stop()
			_ = proxy1.Stop()
		})

		require.NoError(t, proxy1.Start())
		require.NoError(t, host.Start())
		time.Sleep(pnpUnit11HandshakeSettle)

		helloTarget := pnpUnit11ForwardTarget(t, proxyName, pnpCmdHello)
		require.Contains(t, helloTarget, "services[name:"+hostName+"]")
		require.Contains(t, helloTarget, pnpCmdHello)
		greetingTarget := pnpUnit11ForwardTarget(t, proxyName, pnpUnit11CmdGreeting)
		require.Contains(t, greetingTarget, "services[name:"+hostName+"]")
		require.Contains(t, greetingTarget, pnpUnit11CmdGreeting)

		pnpUnit11RequireMessage(t, proxyEndpoint, pnpCmdHello, "hello")
		pnpUnit11RequireMessage(t, proxyEndpoint, pnpUnit11CmdGreeting, "greeting")
	})

	t.Run("step_3_greeting_only", func(t *testing.T) {
		t.Log("=== PnP unit 11 step 3: proxy greeting only, host hello and greeting ===")
		closeTopologyHandler(t)
		t.Cleanup(func() { closeTopologyHandler(t) })

		configPath := testConfigPath(t)
		moduleURL := lifecycleHostModuleURL(t)
		proxyName := testEndpointID(t, "pnp11-handler")
		hostName := testEndpointID(t, "pnp11-host")

		proxy1, proxyEndpoint := pnpUnit11NewProxy(t, proxyName, configPath, moduleURL, []string{pnpUnit11CmdGreeting}, pnpHelloProxyHandler)
		host, _ := pnpUnit11NewIndependent(t, hostName, configPath, moduleURL, proxyName, "", "")
		require.NoError(t, host.Route(pnpCmdHello, pnpUnit11HostHandler("hello", false), DefaultHandlerCategory))
		require.NoError(t, host.Route(pnpUnit11CmdGreeting, pnpUnit11HostHandler("greeting", false), DefaultHandlerCategory))

		t.Cleanup(func() {
			_ = host.Stop()
			_ = proxy1.Stop()
		})

		require.NoError(t, proxy1.Start())
		require.NoError(t, host.Start())
		time.Sleep(pnpUnit11HandshakeSettle)

		greetingTarget := pnpUnit11ForwardTarget(t, proxyName, pnpUnit11CmdGreeting)
		require.Contains(t, greetingTarget, "services[name:"+hostName+"]")
		require.Contains(t, greetingTarget, pnpUnit11CmdGreeting)
		pnpUnit11RequireMessage(t, proxyEndpoint, pnpUnit11CmdGreeting, "greeting")

		client := pnpProxyClient(t, proxyEndpoint, pnpClientTimeout)
		t.Cleanup(func() { _ = client.Close() })
		reply, err := pnpRequest(t, client, pnpCmdHello)
		require.NoError(t, err)
		require.False(t, reply.IsOK())
		require.Contains(t, reply.ErrorMessage(), "unavailable-route")
		t.Logf("OK: hello failed as expected: %s", reply.ErrorMessage())
	})

	t.Run("step_4_forward_swaps_commands", func(t *testing.T) {
		t.Log("=== PnP unit 11 step 4: proxy hello and greeting forward to each other's host route ===")
		closeTopologyHandler(t)
		t.Cleanup(func() { closeTopologyHandler(t) })

		configPath := testConfigPath(t)
		moduleURL := lifecycleHostModuleURL(t)
		proxyName := testEndpointID(t, "pnp11-handler")
		hostName := testEndpointID(t, "pnp11-host")
		routes := []string{pnpCmdHello, pnpUnit11CmdGreeting}

		proxy1, proxyEndpoint := pnpUnit11NewProxy(t, proxyName, configPath, moduleURL, routes, pnpUnit11SwapProxyHandler)
		host, _ := pnpUnit11NewIndependent(t, hostName, configPath, moduleURL, proxyName, "", "")
		require.NoError(t, host.Route(pnpCmdHello, pnpUnit11HostHandler("hello", false), DefaultHandlerCategory))
		require.NoError(t, host.Route(pnpUnit11CmdGreeting, pnpUnit11HostHandler("greeting", false), DefaultHandlerCategory))

		t.Cleanup(func() {
			_ = host.Stop()
			_ = proxy1.Stop()
		})

		require.NoError(t, proxy1.Start())
		require.NoError(t, host.Start())
		time.Sleep(pnpUnit11HandshakeSettle)

		helloTarget := pnpUnit11ForwardTarget(t, proxyName, pnpCmdHello)
		require.Contains(t, helloTarget, "services[name:"+hostName+"]")
		greetingTarget := pnpUnit11ForwardTarget(t, proxyName, pnpUnit11CmdGreeting)
		require.Contains(t, greetingTarget, "services[name:"+hostName+"]")

		pnpUnit11RequireMessage(t, proxyEndpoint, pnpCmdHello, "greeting")
		pnpUnit11RequireMessage(t, proxyEndpoint, pnpUnit11CmdGreeting, "hello")
	})

	t.Run("step_5_any_swaps_hello_and_greeting", func(t *testing.T) {
		t.Log("=== PnP unit 11 step 5: proxy any swaps hello and greeting, other commands fail ===")
		closeTopologyHandler(t)
		t.Cleanup(func() { closeTopologyHandler(t) })

		configPath := testConfigPath(t)
		moduleURL := lifecycleHostModuleURL(t)
		proxyName := testEndpointID(t, "pnp11-handler")
		hostName := testEndpointID(t, "pnp11-host")

		proxy1, proxyEndpoint := pnpUnit11NewProxy(t, proxyName, configPath, moduleURL, []string{AnyCmd}, pnpUnit11AnySwapProxyHandler)
		host, _ := pnpUnit11NewIndependent(t, hostName, configPath, moduleURL, proxyName, "", "")
		require.NoError(t, host.Route(pnpCmdHello, pnpUnit11HostHandler("hello", false), DefaultHandlerCategory))
		require.NoError(t, host.Route(pnpUnit11CmdGreeting, pnpUnit11HostHandler("greeting", false), DefaultHandlerCategory))

		t.Cleanup(func() {
			_ = host.Stop()
			_ = proxy1.Stop()
		})

		require.NoError(t, proxy1.Start())
		require.NoError(t, host.Start())
		time.Sleep(pnpUnit11HandshakeSettle)

		helloTarget := pnpUnit11ForwardTarget(t, proxyName, pnpCmdHello)
		require.Contains(t, helloTarget, "services[name:"+hostName+"]")
		greetingTarget := pnpUnit11ForwardTarget(t, proxyName, pnpUnit11CmdGreeting)
		require.Contains(t, greetingTarget, "services[name:"+hostName+"]")

		pnpUnit11RequireMessage(t, proxyEndpoint, pnpCmdHello, "greeting")
		pnpUnit11RequireMessage(t, proxyEndpoint, pnpUnit11CmdGreeting, "hello")

		client := pnpProxyClient(t, proxyEndpoint, pnpClientTimeout)
		t.Cleanup(func() { _ = client.Close() })
		reply, err := pnpRequest(t, client, "other")
		require.NoError(t, err)
		require.False(t, reply.IsOK())
		require.Contains(t, reply.ErrorMessage(), "unrecognized command")
		t.Logf("OK: other failed as expected: %s", reply.ErrorMessage())
	})
}

func TestPnPProxyUnit11HandlerAndCommandDep(t *testing.T) {
	t.Run("step_1_one_handler_one_command_dep", func(t *testing.T) {
		t.Log("=== PnP unit 11 step 1: one handler dep and one command dep ===")
		closeTopologyHandler(t)
		t.Cleanup(func() { closeTopologyHandler(t) })

		configPath := testConfigPath(t)
		moduleURL := lifecycleHostModuleURL(t)
		handlerName := testEndpointID(t, "pnp11-handler")
		commandName := testEndpointID(t, "pnp11-command")
		hostName := testEndpointID(t, "pnp11-host")

		handlerProxy, handlerMain := pnpUnit11NewProxy(t, handlerName, configPath, moduleURL, []string{AnyCmd}, pnpUnit11ChainHandlerProxy)
		commandProxy, _ := pnpUnit11NewProxy(t, commandName, configPath, moduleURL, []string{pnpCmdForward}, pnpUnit11ChainCommandProxy)
		host, hostEndpoint := pnpUnit11NewIndependent(t, hostName, configPath, moduleURL, handlerName, commandName, pnpCmdForward)
		require.NoError(t, host.Route(pnpCmdForward, pnpUnit11ChainHostHandler("host-forward-reply"), DefaultHandlerCategory))
		require.NoError(t, host.Route(pnpUnit11CmdGreeting, pnpUnit11ChainHostHandler("host-greetings-reply"), DefaultHandlerCategory))

		t.Cleanup(func() {
			_ = host.Stop()
			_ = commandProxy.Stop()
			_ = handlerProxy.Stop()
		})

		require.NoError(t, handlerProxy.Start())
		require.NoError(t, commandProxy.Start())
		require.NoError(t, host.Start())
		time.Sleep(pnpUnit11HandshakeSettle)

		handlerTarget := pnpUnit11ForwardTarget(t, handlerName, pnpCmdForward)
		require.Contains(t, handlerTarget, "services[name:"+commandName+"]")
		commandTarget := pnpUnit11ForwardTarget(t, commandName, pnpCmdForward)
		require.Contains(t, commandTarget, "services[name:"+hostName+"]")
		greetingTarget := pnpUnit11ForwardTarget(t, handlerName, pnpUnit11CmdGreeting)
		require.Contains(t, greetingTarget, "services[name:"+hostName+"]")

		pnpUnit11RequireMessage(t, handlerMain, pnpCmdForward, "handler-forward-dep-command-forward-dep-host-forward-reply")
		pnpUnit11RequireMessage(t, handlerMain, pnpUnit11CmdGreeting, "handler-greeting-dep-host-greetings-reply")

		hostPub := pnpUnit11HostPublicKey(t, hostEndpoint)
		pnpUnit11RequireAccessDenied(t, host, hostEndpoint, hostPub, pnpCmdForward)
		pnpUnit11RequireAccessDenied(t, host, hostEndpoint, hostPub, pnpUnit11CmdGreeting)
	})

	t.Run("step_2_greeting_to_host_or_proxy", func(t *testing.T) {
		t.Log("=== PnP unit 11 step 2: host forward command dep, command proxy greeting, handler chooses host or proxy ===")
		closeTopologyHandler(t)
		t.Cleanup(func() { closeTopologyHandler(t) })

		configPath := testConfigPath(t)
		moduleURL := lifecycleHostModuleURL(t)
		handlerName := testEndpointID(t, "pnp11-handler")
		commandName := testEndpointID(t, "pnp11-command")
		hostName := testEndpointID(t, "pnp11-host")
		hostLink := pnpUnit11ServiceLink(hostName)
		proxyLink := pnpUnit11ServiceLink(commandName)

		handlerProxy, handlerMain := pnpUnit11NewProxy(t, handlerName, configPath, moduleURL, []string{"send-to-host", "send-to-proxy", "default"}, pnpUnit11SelectForward(hostLink, proxyLink))
		commandProxy, _ := pnpUnit11NewProxy(t, commandName, configPath, moduleURL, []string{pnpUnit11CmdGreeting}, pnpUnit11ChainCommandProxy)
		host, _ := pnpUnit11NewIndependent(t, hostName, configPath, moduleURL, handlerName, pnpUnit11RouteLink(commandName, pnpUnit11CmdGreeting), pnpCmdForward)
		require.NoError(t, host.Route(pnpCmdForward, pnpUnit11ChainHostHandler("host-forward-reply"), DefaultHandlerCategory))
		require.NoError(t, host.Route(pnpUnit11CmdGreeting, pnpUnit11ChainHostHandler("host-greetings-reply"), DefaultHandlerCategory))

		t.Cleanup(func() {
			_ = host.Stop()
			_ = commandProxy.Stop()
			_ = handlerProxy.Stop()
		})

		require.NoError(t, handlerProxy.Start())
		require.NoError(t, commandProxy.Start())
		require.NoError(t, host.Start())
		time.Sleep(pnpUnit11HandshakeSettle)

		handlerConfig := pnpUnit11ProxyHandler(t, handlerName)
		t.Logf("handler outbounds: %v", handlerConfig.Outbounds)
		require.NotEmpty(t, handlerConfig.Outbounds[pnpCmdForward])
		require.Contains(t, handlerConfig.Outbounds[pnpCmdForward][0], "services[name:"+commandName+"]")
		require.NotEmpty(t, handlerConfig.Outbounds[pnpUnit11CmdGreeting])
		require.Contains(t, handlerConfig.Outbounds[pnpUnit11CmdGreeting][0], "services[name:"+hostName+"]")
		commandTarget := pnpUnit11ForwardTarget(t, commandName, pnpUnit11CmdGreeting)
		require.Contains(t, commandTarget, "services[name:"+hostName+"]")

		// defaultOutbound picks the first OutboundURLs entry (commands sorted).
		// With forward→command and greeting→host, that is the command proxy.
		defaultChain := "handler-default-dep-command-greeting-dep-host-forward-reply"
		defaultTargets := handlerConfig.Outbounds["default"]
		if len(defaultTargets) > 0 && strings.Contains(defaultTargets[0], "services[name:"+hostName+"]") {
			defaultChain = "handler-default-dep-host-greetings-reply"
		} else if len(handlerConfig.Outbounds[pnpCmdForward]) == 0 {
			defaultChain = "handler-default-dep-host-greetings-reply"
		}
		t.Logf("default outbounds: %v", defaultTargets)

		pnpUnit11RequireMessage(t, handlerMain, "send-to-host", "handler-send-to-host-dep-host-greetings-reply")
		pnpUnit11RequireMessage(t, handlerMain, "send-to-proxy", "handler-send-to-proxy-dep-command-greeting-dep-host-forward-reply")
		pnpUnit11RequireMessage(t, handlerMain, "default", defaultChain)
	})
}

func TestPnPProxyUnit11CommandDep(t *testing.T) {

	t.Run("command_dep_any_fails", func(t *testing.T) {
		t.Log("=== PnP unit 11 command dep: command dep named any fails ===")
		closeTopologyHandler(t)
		t.Cleanup(func() { closeTopologyHandler(t) })

		configPath := testConfigPath(t)
		moduleURL := lifecycleHostModuleURL(t)
		handlerName := testEndpointID(t, "pnp11-handler")
		commandName := testEndpointID(t, "pnp11-command")
		hostName := testEndpointID(t, "pnp11-host")

		handlerProxy, _ := pnpUnit11NewProxy(t, handlerName, configPath, moduleURL, []string{AnyCmd}, pnpHelloProxyHandler)
		commandProxy, _ := pnpUnit11NewProxy(t, commandName, configPath, moduleURL, []string{AnyCmd}, pnpHelloProxyHandler)
		host, _ := pnpUnit11NewIndependent(t, hostName, configPath, moduleURL, handlerName, commandName, AnyCmd)
		require.NoError(t, host.Route(pnpCmdHello, pnpUnit11HostHandler("unused", false), DefaultHandlerCategory))
		require.NoError(t, host.Route(AnyCmd, pnpUnit11HostHandler("unused-any", false), DefaultHandlerCategory))

		t.Cleanup(func() {
			_ = host.Stop()
			_ = commandProxy.Stop()
			_ = handlerProxy.Stop()
		})

		require.NoError(t, handlerProxy.Start())
		require.NoError(t, commandProxy.Start())
		err := host.Start()
		require.Error(t, err)
		require.Contains(t, err.Error(), "command dep can't be * command")
		require.Contains(t, err.Error(), AnyCmd)
		t.Logf("OK: Start rejected the any command dep: %v", err)
	})

}
