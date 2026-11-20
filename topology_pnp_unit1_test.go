package service

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	// ahmetsonMushroom "github.com/ahmetson/mushroom"
	ahmetsonMushroom "github.com/ahmetson/mushroom"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/topology"
	"github.com/stretchr/testify/require"
)

/*
PnP topology unit 1 — one independent service with one command dependency.

The command dep names a proxy that is not in the topology.
Start() skips that proxy and succeeds. Nothing else is added yet.

TestPnPTopologyUnit1ProxyFile keeps that proxy in proxy.json and points the
command dep at that file. Topology dereferences the link when the dep is resolved.

TestPnPTopologyUnit1ManagerSubstrate keeps the independent and the proxy in
separate topology files. The command dep is a pkg:ara/noPerf#manager link.
After the proxy is running, the mycelium fetches that proxy through its manager.

TestPnPTopologyUnit1ManagerSubstrateSeparateProcess runs that independent and
proxy in different processes. Each process has its own topology handler.
The proxy's ara substrate reads the proxy's own topology when the ara link
names the proxy's manager endpoint, so the independent handshake secures the route.
Step 1:
	Defining an independent service works

Run:
    go test -count=1 -run 'TestPnPTopologyUnit1' -v .
*/

func TestPnPTopologyUnit1(t *testing.T) {
	t.Log("=== PnP topology unit 1: independent service, one command dep, target not added ===")

	closeTopologyHandler(t)
	requireIsolatedTopologyHandler(t)

	serviceName := testEndpointID(t, "pnp-topo-ind")
	missingProxy := testEndpointID(t, "pnp-topo-missing-proxy")
	mainEndpoint := protocolEndpoint(t, "pnp-topo-main", "tcp")
	managerEndpoint := protocolEndpoint(t, "pnp-topo-manager", "tcp")
	missingProxyEndpoint := protocolEndpoint(t, "pnp-topo-missing-proxy-main", "tcp")
	missingProxyManagerEndpoint := protocolEndpoint(t, "pnp-topo-missing-proxy-manager", "tcp")

	independent, err := New(serviceName)
	require.NoError(t, err)
	configPath := testConfigPath(t)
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
				CommandDeps: []Dependency{{
					Name:    "hello-world",
					Proxies: []string{fmt.Sprintf("pkg:$?var=services[name:%s]&category=main&command=forward", missingProxy)},
				}},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: managerEndpoint,
			},
		},
	}))
	require.NoError(t, independent.Route("hello-world", lifecycleHelloHandler, DefaultHandlerCategory))
	independent.SetHandshakeInterval(100 * time.Millisecond)
	independent.SetHandshakeRequestTimeout(time.Second)

	t.Cleanup(func() {
		_ = independent.Stop()
		closeTopologyHandler(t)
		requireIsolatedTopologyHandler(t)
	})

	t.Log("Only this independent service is defined. The command dep proxy is not in the topology.")
	err = independent.Start()
	require.NoError(t, err)
	t.Log("OK: Start skipped the missing proxy")

	time.Sleep(1200 * time.Millisecond)

	t.Log("Client to independent hello-world: missing proxy — expect no-curve-key.")
	client := pnpProxyClient(t, mainEndpoint, pnpClientTimeout)
	t.Cleanup(func() { _ = client.Close() })
	_, err = pnpRequest(t, client, "hello-world")
	requirePnPNoCurveKey(t, err)

	proxyPub, proxySec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	proxy, err := NewProxy(missingProxy)
	require.NoError(t, err)
	requireTopologyFilepath(t, proxy, configPath)
	setProxyMushroomURL(t, proxy, configPath)
	require.NoError(t, proxy.SetServiceConfig(newProxyConfig(
		missingProxy,
		missingProxyEndpoint,
		missingProxyManagerEndpoint,
		proxyPub,
		proxySec,
		lifecycleHostModuleURL(t),
	)))
	require.NoError(t, proxy.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))
	t.Cleanup(func() { _ = proxy.Stop() })

	t.Log("Launch the command dep proxy.")
	require.NoError(t, proxy.Start())
	time.Sleep(1200 * time.Millisecond)

	t.Log("Client to proxy forward: expect success.")
	proxyClient := pnpProxyClient(t, missingProxyEndpoint, pnpClientTimeout)
	t.Cleanup(func() { _ = proxyClient.Close() })
	reply, err := pnpRequest(t, proxyClient, pnpCmdForward)
	require.NoError(t, err)
	require.True(t, reply.IsOK(), reply.ErrorMessage())
}

// PnP topology unit 1 — command dep dereferences a proxy that lives in another JSON file.
//
// proxy.json holds the proxy service. noPerfection.json holds the independent.
// The command dep stores a link to that file. Topology turns the link into a
// dereference (*pkg:json/…#proxy.json?var=services[name:…]) when the dependency
// is resolved. A leading '*' written into the proxies list would be inlined by
// Fruit into the proxy object, and that field has to stay a URL string.
//
// The read works. Start does not: allowServiceManager writes the caller's public
// key onto the dependency with SetService, and SetService looks the proxy up by
// name in noPerfection.json. The proxy object is only in proxy.json.
func TestPnPTopologyUnit1ProxyFile(t *testing.T) {
	t.Log("=== PnP topology unit 1: independent command dep dereferences proxy.json ===")

	closeTopologyHandler(t)
	requireIsolatedTopologyHandler(t)

	serviceName := testEndpointID(t, "pnp-topo-ind")
	proxyName := testEndpointID(t, "pnp-topo-proxy-file")
	mainEndpoint := protocolEndpoint(t, "pnp-topo-main", "tcp")
	managerEndpoint := protocolEndpoint(t, "pnp-topo-manager", "tcp")
	proxyEndpoint := protocolEndpoint(t, "pnp-topo-proxy-main", "tcp")
	proxyManagerEndpoint := protocolEndpoint(t, "pnp-topo-proxy-manager", "tcp")

	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "noPerfection.json")
	proxyPath := filepath.Join(configDir, "proxy.json")
	proxyDir, err := filepath.Abs(configDir)
	require.NoError(t, err)

	proxyPub, proxySec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	proxyCfg := newProxyConfig(proxyName, proxyEndpoint, proxyManagerEndpoint, proxyPub, proxySec, lifecycleHostModuleURL(t))
	for i, handler := range proxyCfg.Handlers {
		proxyHandler, ok := handler.AsProxyHandler()
		if !ok {
			continue
		}
		if proxyHandler.Outbounds == nil {
			proxyHandler.Outbounds = []string{}
		}
		proxyCfg.Handlers[i] = proxyHandler
	}
	// Owner read/write only. The file holds the proxy manager secret key.
	writeTopologyServices(t, proxyPath, 0o600, proxyCfg)
	proxyInfo, err := os.Stat(proxyPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), proxyInfo.Mode().Perm())

	// Link, not *pkg. ResolveDep / Service call AsDereference before Spore.
	proxyLink := fmt.Sprintf(
		"pkg:json/%s#proxy.json?var=services[name:%s]&category=%s&command=%s",
		proxyDir, proxyName, DefaultHandlerCategory, pnpCmdForward,
	)
	writeTopologyServices(t, configPath, 0o600, Config{
		Type:      IndependentType,
		Name:      serviceName,
		ModuleUrl: lifecycleHostModuleURL(t),
		Handlers: []Handler{
			IndependentHandler{
				Type:     SyncReplierType,
				Category: DefaultHandlerCategory,
				Endpoint: mainEndpoint,
				CommandDeps: []Dependency{{
					Name:    "hello-world",
					Proxies: []string{proxyLink},
				}},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: managerEndpoint,
			},
		},
	})

	handler, err := topology.NewHandler(configPath, substratesForTopology()...)
	require.NoError(t, err)

	loaded, err := handler.Service(serviceName)
	require.NoError(t, err)
	mainHandler, err := loaded.HandlerByCategory(DefaultHandlerCategory)
	require.NoError(t, err)
	mainIndependent, ok := mainHandler.AsIndependentHandler()
	require.True(t, ok)
	require.Len(t, mainIndependent.CommandDeps, 1)
	require.Equal(t, proxyLink, mainIndependent.CommandDeps[0].Proxies[0])

	depURL, err := mushroom.Parse(mainIndependent.CommandDeps[0].Proxies[0])
	require.NoError(t, err)
	t.Logf("dereference: %s", depURL.AsDereference().String())

	resolved, err := handler.Service(depURL.AsDereference().String())
	require.NoError(t, err)
	require.Equal(t, proxyName, resolved.Name)
	require.Equal(t, ProxyType, resolved.Type)
	resolvedMain, err := resolved.HandlerByCategory(DefaultHandlerCategory)
	require.NoError(t, err)
	resolvedProxy, ok := resolvedMain.AsProxyHandler()
	require.True(t, ok)
	require.Equal(t, proxyEndpoint, resolvedProxy.Endpoint)
	t.Log("OK: command dep dereference loaded the proxy from proxy.json")

	require.NoError(t, os.Chmod(proxyPath, 0o000))
	t.Cleanup(func() { _ = os.Chmod(proxyPath, 0o600) })

	t.Log("proxy.json has no read permission. Loading the independent again must fail on that link.")
	_, err = topology.NewHandler(configPath, substratesForTopology()...)
	fmt.Printf("Error when trying to read a file: %q\n", err)
	require.ErrorIs(t, err, os.ErrPermission)

	// pkg:ara/noPerf#manager?var=services[name:pnp-topo-proxy-file]&endpoint=(id:id,port:0)&public-key=pub-key
	// Then if we want to read the proxy we do following:

	independent, err := New(serviceName)
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, independent.Route("hello-world", lifecycleHelloHandler, DefaultHandlerCategory))
	independent.SetHandshakeInterval(100 * time.Millisecond)
	independent.SetHandshakeRequestTimeout(time.Second)
	t.Cleanup(func() {
		_ = independent.Stop()
		closeTopologyHandler(t)
		requireIsolatedTopologyHandler(t)
	})

	t.Log("Start reads the command dep and hits the same permission denial.")
	err = independent.Start()
	require.ErrorIs(t, err, os.ErrPermission)
}

func writeTopologyServices(t *testing.T, path string, perm os.FileMode, services ...Config) {
	t.Helper()
	data, err := json.MarshalIndent(map[string]any{"services": services}, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append(data, '\n'), perm))
}

// Independent and proxy do not share a topology file. The independent's command
// dep is an ara manager link. Once the proxy is up, sporulating that link asks
// the proxy manager for the proxy service.
func TestPnPTopologyUnit1ManagerSubstrate(t *testing.T) {
	t.Log("=== PnP topology unit 1: fetch proxy config through the manager substrate ===")

	closeTopologyHandler(t)
	requireIsolatedTopologyHandler(t)

	serviceName := testEndpointID(t, "pnp-topo-ara-ind")
	proxyName := testEndpointID(t, "pnp-topo-ara-proxy")
	mainEndpoint := protocolEndpoint(t, "pnp-topo-ara-main", "tcp")
	managerEndpoint := protocolEndpoint(t, "pnp-topo-ara-manager", "tcp")
	proxyEndpoint := protocolEndpoint(t, "pnp-topo-ara-proxy-main", "tcp")
	proxyManagerEndpoint := protocolEndpoint(t, "pnp-topo-ara-proxy-manager", "tcp")

	proxyPub, proxySec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	indMgrPub, indMgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	araLink := fmt.Sprintf(
		"pkg:ara/noPerf#manager?var=services[name:%s]&endpoint.id=%s&endpoint.port=%d&public-key=%s",
		proxyName, url.QueryEscape(proxyManagerEndpoint.Id), proxyManagerEndpoint.Port, url.QueryEscape(proxyPub),
	)

	indPath := filepath.Join(t.TempDir(), "noPerfection.json")
	proxyPath := filepath.Join(t.TempDir(), "noPerfection.json")
	require.NotEqual(t, indPath, proxyPath)

	independent, err := New(serviceName)
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, indPath)
	require.NoError(t, independent.SetServiceConfig(Config{
		Type:      IndependentType,
		Name:      serviceName,
		ModuleUrl: lifecycleHostModuleURL(t),
		Parameters: NewKeyValue().
			Set(manager.ManagerPublicKeyParam, indMgrPub).
			Set(ManagerSecretKeyParameter, indMgrSec),
		Handlers: []Handler{
			IndependentHandler{
				Type:     SyncReplierType,
				Category: DefaultHandlerCategory,
				Endpoint: mainEndpoint,
				CommandDeps: []Dependency{{
					Name:    "hello-world",
					Proxies: []string{araLink},
				}},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: managerEndpoint,
			},
		},
	}))
	require.NoError(t, independent.Route("hello-world", lifecycleHelloHandler, DefaultHandlerCategory))
	independent.SetHandshakeInterval(100 * time.Millisecond)
	independent.SetHandshakeRequestTimeout(time.Second)
	t.Cleanup(func() {
		_ = independent.Stop()
		closeTopologyHandler(t)
		requireIsolatedTopologyHandler(t)
	})

	t.Log("Independent starts. The proxy is not in this topology file.")
	require.NoError(t, independent.Start())
	require.Equal(t, indMgrPub, independent.manager.PublicKey())

	services, err := independent.topology().Services()
	require.NoError(t, err)
	for _, service := range services {
		require.NotEqual(t, proxyName, service.Name)
	}
	loaded, err := independent.topology().Service(serviceName)
	require.NoError(t, err)
	mainHandler, err := loaded.HandlerByCategory(DefaultHandlerCategory)
	require.NoError(t, err)
	mainIndependent, ok := mainHandler.AsIndependentHandler()
	require.True(t, ok)
	require.Equal(t, []string{araLink}, mainIndependent.CommandDeps[0].Proxies)

	t.Log("Proxy is not running. Dereferencing the ara link fails.")
	earlySubstrate := independent.manager.GetSubstrate()
	var earlySoil ahmetsonMushroom.Soil
	require.NoError(t, earlySoil.AddSubstrate(earlySubstrate))
	earlyLink, err := earlySoil.Hypha(araLink)
	require.NoError(t, err)
	earlyColony, err := earlySoil.Germinate(earlyLink, earlySubstrate)
	require.NoError(t, err)
	_, err = earlyColony.Fruit("*" + araLink)
	require.Error(t, err)

	proxy, err := NewProxy(proxyName)
	require.NoError(t, err)
	requireTopologyFilepath(t, proxy, proxyPath)
	proxyCfg := newProxyConfig(proxyName, proxyEndpoint, proxyManagerEndpoint, proxyPub, proxySec, lifecycleHostModuleURL(t))
	callerService, err := mushroom.Parse("*pkg:$?var=services[name:" + serviceName + "]")
	require.NoError(t, err)
	callerLink := callerService.New(ServiceManagerCategory)
	mushroom.AddAllowedPublicKey(&proxyCfg, callerLink, callerService.ResourcePublicKey())
	if allowed, ok := proxyCfg.Parameters["allowed"].(map[string]any); ok {
		if managerAllowed, ok := allowed[ServiceManagerCategory].(map[string]any); ok {
			managerAllowed[callerLink.String()] = indMgrPub
		}
	}
	for i, handler := range proxyCfg.Handlers {
		proxyHandler, ok := handler.AsProxyHandler()
		if !ok {
			continue
		}
		if proxyHandler.Outbounds == nil {
			proxyHandler.Outbounds = []string{}
		}
		proxyCfg.Handlers[i] = proxyHandler
	}
	require.NoError(t, proxy.SetServiceConfig(proxyCfg))
	require.NoError(t, proxy.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))
	proxy.SetHandshakeInterval(100 * time.Millisecond)
	proxy.SetHandshakeRequestTimeout(time.Second)
	t.Cleanup(func() { _ = proxy.Stop() })

	t.Log("Proxy starts from its own topology file.")
	require.NoError(t, proxy.Start())
	time.Sleep(2 * time.Second)

	t.Log("Mycelium dereferences the ara link and reads the proxy from its manager.")
	substrate := independent.manager.GetSubstrate()
	var soil ahmetsonMushroom.Soil
	require.NoError(t, soil.AddSubstrate(substrate))
	link, err := soil.Hypha(araLink)
	require.NoError(t, err)
	colony, err := soil.Germinate(link, substrate)
	require.NoError(t, err)
	value, err := colony.Fruit("*" + araLink)
	require.NoError(t, err)
	fetched, ok := value.(Config)
	require.True(t, ok)
	require.Equal(t, proxyName, fetched.Name)
	require.Equal(t, ProxyType, fetched.Type)
}
