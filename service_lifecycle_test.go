package service

/*
TestServiceLifecycle is the foundation for the plug-and-play (PnP) unit tests in proxy_pnp_unit{1,2,3}_test.go.
Those suites assume Proxy and Independent can Stop and Start cleanly in-process without wedging handlers or topology.

Purpose: exercise Stop → Start for both service types on a shared topology JSON path (same pattern as PnP fixtures).

proxy_lifecycle/start:
  Start proxy, hello succeeds, Stop, hello times out (nothing listening), Start again, hello succeeds.

independent_lifecycle/start:
  Same sequence for Independent with a local hello route (no proxy forwarding).


Run:
go test -count=1 -run TestServiceLifecycle -v ./...
*/

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/message"
	"github.com/stretchr/testify/require"
)

func lifecycleHelloHandler(req message.RequestInterface) message.ReplyInterface {
	return req.Ok(datatype.New().Set("message", "hello world"))
}

// lifecycleHostModuleURL is a pkg:golang main link for cleanupInproc/getInprocServices.
// DefaultModuleUrl ("github.com/noPerfection/service") is symbolic and cannot be parsed.
func lifecycleHostModuleURL(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module lifecycle.testhost\n\ngo 1.25\n"), 0o644))
	mainDir := filepath.Join(dir, "cmd", "host")
	require.NoError(t, os.MkdirAll(mainDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(mainDir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644))
	return fmt.Sprintf("pkg:golang/lifecycle.testhost#/cmd/host?root=%s&main=true", dir)
}

func newLifecycleProxy(t *testing.T, configPath string) (*Proxy, message.Endpoint) {
	t.Helper()

	proxyName := testEndpointID(t, "lifecycle-proxy")
	mainEndpoint := protocolEndpoint(t, "lifecycle-main", "tcp")
	managerEndpoint := protocolEndpoint(t, "lifecycle-manager", "tcp")

	proxy, err := NewProxy(proxyName)
	require.NoError(t, err)
	requireTopologyFilepath(t, proxy, configPath)

	require.NoError(t, proxy.SetServiceConfig(Config{
		Type:      ProxyType,
		Name:      proxyName,
		ModuleUrl: DefaultModuleUrl,
		Handlers: []Handler{
			ProxyHandler{
				IndependentHandler: IndependentHandler{
					Type:     SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: mainEndpoint,
				},
				Routes: []string{pnpCmdHello},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: managerEndpoint,
			},
		},
	}))
	require.NoError(t, proxy.Route(pnpCmdHello, pnpHelloWorldHandler, DefaultHandlerCategory))

	return proxy, mainEndpoint
}

func newLifecycleIndependent(t *testing.T, configPath string) (*Independent, message.Endpoint) {
	t.Helper()

	serviceName := testEndpointID(t, "lifecycle-independent")
	mainEndpoint := protocolEndpoint(t, "lifecycle-ind-main", "tcp")
	managerEndpoint := protocolEndpoint(t, "lifecycle-ind-manager", "tcp")

	independent, err := New(serviceName)
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)

	require.NoError(t, independent.SetServiceConfig(Config{
		Type:      IndependentType,
		Name:      serviceName,
		ModuleUrl: lifecycleHostModuleURL(t),
		Handlers: []Handler{
			IndependentHandler{
				Type:     SyncReplierType,
				Category: DefaultHandlerCategory,
				Endpoint: mainEndpoint,
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: managerEndpoint,
			},
		},
	}))
	require.NoError(t, independent.Route(pnpCmdHello, lifecycleHelloHandler, DefaultHandlerCategory))

	return independent, mainEndpoint
}

// TestServiceLifecycle runs proxy and independent lifecycle in one test so the shared
// inproc topology handler keeps a valid on-disk JSON path (see testConfigPath below).
func TestServiceLifecycle(t *testing.T) {
	configPath := testConfigPath(t)

	t.Run("proxy_lifecycle/start", func(t *testing.T) {
		proxy, mainEndpoint := newLifecycleProxy(t, configPath)
		t.Cleanup(func() { _ = proxy.Stop() })

		require.NoError(t, proxy.Start())

		client := pnpProxyClient(t, mainEndpoint, pnpClientTimeout)
		reply, err := pnpRequest(t, client, pnpCmdHello)
		require.NoError(t, err)
		require.True(t, reply.IsOK(), reply.ErrorMessage())
		msg, err := reply.ReplyParameters().StringValue("message")
		require.NoError(t, err)
		require.Equal(t, "hello world", msg)
		_ = client.Close()

		require.NoError(t, proxy.Stop())

		clientAfterStop := pnpProxyClient(t, mainEndpoint, pnpPreStartTimeout)
		_, err = pnpRequest(t, clientAfterStop, pnpCmdHello)
		requirePnPRequestTimeout(t, err)
		_ = clientAfterStop.Close()

		require.NoError(t, proxy.Start())

		clientAfterRestart := pnpProxyClient(t, mainEndpoint, pnpClientTimeout)
		reply, err = pnpRequest(t, clientAfterRestart, pnpCmdHello)
		require.NoError(t, err)
		require.True(t, reply.IsOK(), reply.ErrorMessage())
		msg, err = reply.ReplyParameters().StringValue("message")
		require.NoError(t, err)
		require.Equal(t, "hello world", msg)
		_ = clientAfterRestart.Close()
	})

	t.Run("independent_lifecycle/start", func(t *testing.T) {
		independent, mainEndpoint := newLifecycleIndependent(t, configPath)
		var started bool
		t.Cleanup(func() {
			if started {
				fmt.Printf("Stopping independent in cleanup\n")
				_ = independent.Stop()
			}
		})

		require.NoError(t, independent.Route(pnpCmdHello, lifecycleHelloHandler, DefaultHandlerCategory))
		require.NoError(t, independent.Start())
		started = true

		client := pnpProxyClient(t, mainEndpoint, pnpClientTimeout)
		reply, err := pnpRequest(t, client, pnpCmdHello)
		require.NoError(t, err)
		require.True(t, reply.IsOK(), reply.ErrorMessage())
		msg, err := reply.ReplyParameters().StringValue("message")
		require.NoError(t, err)
		require.Equal(t, "hello world", msg)
		_ = client.Close()

		fmt.Printf("Stopping independent\n")
		require.NoError(t, independent.Stop())
		fmt.Printf("Independent stopped\n\n")

		clientAfterStop := pnpProxyClient(t, mainEndpoint, pnpPreStartTimeout)
		_, err = pnpRequest(t, clientAfterStop, pnpCmdHello)
		requirePnPRequestTimeout(t, err)
		_ = clientAfterStop.Close()

		require.NoError(t, independent.Start())

		clientAfterRestart := pnpProxyClient(t, mainEndpoint, pnpClientTimeout)
		reply, err = pnpRequest(t, clientAfterRestart, pnpCmdHello)
		require.NoError(t, err)
		require.True(t, reply.IsOK(), reply.ErrorMessage())
		msg, err = reply.ReplyParameters().StringValue("message")
		require.NoError(t, err)
		require.Equal(t, "hello world", msg)
		_ = clientAfterRestart.Close()
	})
}
