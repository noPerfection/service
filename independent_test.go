package service

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/handlers"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/service/zap"
	"github.com/noPerfection/topology"
	topologyConfig "github.com/noPerfection/topology/config"
	"github.com/stretchr/testify/require"
)

const DefaultModuleUrl = "github.com/noPerfection/service"

var testEndpointSeq atomic.Uint64

func testEndpointID(t *testing.T, name string) string {
	t.Helper()
	seq := testEndpointSeq.Add(1)
	return fmt.Sprintf("%s_%s_%d", strings.ReplaceAll(t.Name(), "/", "_"), name, seq)
}

func testConfigPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "noPerfection.json")
}

func requireNewIndependent(t *testing.T, serviceName, configPath string) *Independent {
	t.Helper()
	independent, err := New(serviceName)
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)
	t.Cleanup(func() {
		closeTopologyHandler(t)
	})
	return independent
}

func requireTopologyFilepath(t *testing.T, setter interface{ SetTopologyParams(map[string]any) error }, configPath string) {
	t.Helper()
	if configPath == "" {
		return
	}
	require.NoError(t, setter.SetTopologyParams(map[string]any{TopologyParamFilepath: configPath}))
}

func setIndependentMushroomURL(t *testing.T, independent *Independent, configPath string) {
	t.Helper()
	abs, err := filepath.Abs(configPath)
	require.NoError(t, err)
	link := fmt.Sprintf(
		"pkg:json/%s#%s?var=services[name:%s]",
		filepath.Dir(abs),
		filepath.Base(abs),
		independent.rawMushroomURL,
	)
	independent.mushroomURL, err = mushroom.Parse(link)
	require.NoError(t, err)
}

func setProxyMushroomURL(t *testing.T, proxy *Proxy, configPath string) {
	t.Helper()
	abs, err := filepath.Abs(configPath)
	require.NoError(t, err)
	link := fmt.Sprintf(
		"pkg:json/%s#%s?var=services[name:%s]",
		filepath.Dir(abs),
		filepath.Base(abs),
		proxy.name,
	)
	proxy.mushroomURL, err = mushroom.Parse(link)
	require.NoError(t, err)
}

// topologyProbeUnavailable is true when the in-process topology handler is not reachable
// (stopped or never started). Probe errors use "request-timeout" in wrapped client errors.
func topologyProbeUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, message.ErrReqTimeout) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "timeout")
}

func closeTopologyHandler(t *testing.T) {
	t.Helper()

	// ZAP is process-wide and its topology client would keep pointing at the closed handler.
	zap.Stop()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		probe, err := topology.NewClient()
		if err != nil {
			return
		}
		probe.Timeout(50 * time.Millisecond)
		probe.Attempt(1)
		running, probeErr := probe.IsRunning()
		_ = probe.Close()
		if topologyProbeUnavailable(probeErr) {
			return
		}
		if probeErr == nil && !running {
			return
		}

		topologyClient, err := topology.NewClient()
		if err != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		topologyClient.Timeout(500 * time.Millisecond)
		topologyClient.Attempt(1)
		closeErr := topologyClient.CloseTopologyHandler()
		_ = topologyClient.Close()
		if closeErr != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}

		stopDeadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(stopDeadline) {
			probe, err := topology.NewClient()
			if err != nil {
				return
			}
			probe.Timeout(50 * time.Millisecond)
			probe.Attempt(1)
			running, probeErr := probe.IsRunning()
			_ = probe.Close()
			if topologyProbeUnavailable(probeErr) {
				return
			}
			if probeErr == nil && !running {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func requireIsolatedTopologyHandler(t *testing.T) {
	t.Helper()
	closeTopologyHandler(t)

	client, err := topology.NewClient()
	require.NoError(t, err)
	defer client.Close()
	client.Timeout(200 * time.Millisecond)
	client.Attempt(1)
	running, err := client.IsRunning()
	if err != nil {
		if topologyProbeUnavailable(err) {
			return
		}
		require.NoError(t, err)
	}
	require.False(t, running, "topology handler is still running after close")
}

func requireServiceHandler(t *testing.T, service topologyConfig.Service, category string) topologyConfig.IndependentHandler {
	t.Helper()

	handler, err := service.HandlerByCategory(category)
	require.NoError(t, err)
	independentHandler, ok := handler.AsIndependentHandler()
	require.True(t, ok)
	return independentHandler
}

func requireAddDefaultServiceToTopology(t *testing.T, independent *Independent, configPath string) {
	t.Helper()
	setIndependentMushroomURL(t, independent, configPath)
	tp := independent.topology()
	if _, err := tp.Service(independent.dereference()); err == nil {
		return
	}
	require.NoError(t, tp.AddService(topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      independent.rawMushroomURL,
		ModuleUrl: DefaultModuleUrl,
		Handlers:  []topologyConfig.Handler{},
	}))
}

func TestNewDefaultParamsLintDefaultTopologyCreatesDefaultService(t *testing.T) {
	configPath := testConfigPath(t)
	independent, err := New(nil)
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)
	require.Equal(t, DefaultName, independent.WithHardcodedTopology.mushroomURL)

	requireAddDefaultServiceToTopology(t, independent, configPath)

	serviceConfig, err := independent.topologyHandler.Service(DefaultName)
	require.NoError(t, err)
	require.Equal(t, topologyConfig.IndependentType, serviceConfig.Type)
	require.Empty(t, serviceConfig.Handlers)

	require.NoError(t, independent.addDefaultHandlerToTopology())

	serviceConfig, err = independent.topologyHandler.Service(DefaultName)
	require.NoError(t, err)
	require.Len(t, serviceConfig.Handlers, 1)

	defaultHandler, ok := serviceConfig.Handlers[0].AsIndependentHandler()
	require.True(t, ok)
	require.Equal(t, topologyConfig.ReplierType, defaultHandler.Type)
	require.Equal(t, handlers.DefaultHandlerCategory, defaultHandler.Category)
	require.Equal(t, handlers.DefaultHandlerEndpoint, defaultHandler.Endpoint)

	require.NoError(t, independent.addTopologyHandlersToHandlers())
	require.True(t, independent.Setup.IsHandlerExist(handlers.DefaultHandlerCategory))
}

func TestAddDefaultServiceToTopologyFillsModuleURL(t *testing.T) {
	configPath := testConfigPath(t)
	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)

	requireAddDefaultServiceToTopology(t, independent, configPath)

	serviceConfig, err := independent.topologyHandler.Service("custom-service")
	require.NoError(t, err)
	require.Equal(t, DefaultModuleUrl, serviceConfig.ModuleUrl)
}

func TestEnsureServiceManagerUsesEndpointFromConfig(t *testing.T) {
	t.Run("default endpoint when topology has no manager", func(t *testing.T) {
		configPath := testConfigPath(t)
		existingService := topologyConfig.Service{
			Type:      topologyConfig.IndependentType,
			Name:      "custom-service",
			ModuleUrl: DefaultModuleUrl,
		}
		appConfig, err := topologyConfig.Load(configPath)
		require.NoError(t, err)
		require.NoError(t, appConfig.AddService(existingService, rootServicesParent))
		require.NoError(t, appConfig.Save())

		independent, err := New("custom-service")
		require.NoError(t, err)
		requireTopologyFilepath(t, independent, configPath)
		setIndependentMushroomURL(t, independent, configPath)
		require.NoError(t, independent.ensureServiceManager())
		require.Equal(t, DefaultServiceManagerEndpoint, independent.manager.Endpoint())
	})

	t.Run("configured endpoint from topology manager handler", func(t *testing.T) {
		configPath := testConfigPath(t)
		configuredEndpoint := message.NewEndpoint(testEndpointID(t, "configured-manager"), 0)
		existingService := topologyConfig.Service{
			Type:      topologyConfig.IndependentType,
			Name:      "custom-service",
			ModuleUrl: DefaultModuleUrl,
			Handlers: testHandlers(topologyConfig.IndependentHandler{
				Type:     topologyConfig.SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: configuredEndpoint,
			}),
		}
		appConfig, err := topologyConfig.Load(configPath)
		require.NoError(t, err)
		require.NoError(t, appConfig.AddService(existingService, rootServicesParent))
		require.NoError(t, appConfig.Save())

		independent, err := New("custom-service")
		require.NoError(t, err)
		requireTopologyFilepath(t, independent, configPath)
		setIndependentMushroomURL(t, independent, configPath)
		require.NoError(t, independent.ensureServiceManager())
		require.Equal(t, configuredEndpoint, independent.manager.Endpoint())
	})
}

func TestEnsureServiceManagerUsesExistingManagerFromTopology(t *testing.T) {
	configPath := testConfigPath(t)
	existingManager := topologyConfig.IndependentHandler{
		Type:     topologyConfig.SyncReplierType,
		Category: ServiceManagerCategory,
		Endpoint: DefaultServiceManagerEndpoint,
	}
	existingService := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      "custom-service",
		ModuleUrl: DefaultModuleUrl,
		Handlers: testHandlers(
			topologyConfig.IndependentHandler{
				Type:     topologyConfig.ReplierType,
				Category: handlers.DefaultHandlerCategory,
				Endpoint: handlers.DefaultHandlerEndpoint,
			},
			existingManager,
		),
	}
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	require.NoError(t, appConfig.AddService(existingService, rootServicesParent))
	require.NoError(t, appConfig.Save())

	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)
	setIndependentMushroomURL(t, independent, configPath)

	require.NoError(t, independent.ensureServiceManager())

	serviceConfig, err := independent.topologyHandler.Service("custom-service")
	require.NoError(t, err)
	managerHandler := requireServiceHandler(t, serviceConfig, ServiceManagerCategory)
	require.Equal(t, topologyConfig.SyncReplierType, managerHandler.Type)
	require.Equal(t, DefaultServiceManagerEndpoint, managerHandler.Endpoint)
	require.Equal(t, DefaultServiceManagerEndpoint, independent.manager.Endpoint())
}

func TestLintDefaultTopologyKeepsExistingDefaultHandlerConfig(t *testing.T) {
	configPath := testConfigPath(t)
	existingMain := topologyConfig.IndependentHandler{
		Type:     topologyConfig.SyncReplierType,
		Category: handlers.DefaultHandlerCategory,
		Endpoint: message.NewEndpoint(testEndpointID(t, "existing-main"), 0),
	}
	existingService := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      "custom-service",
		ModuleUrl: DefaultModuleUrl,
		Handlers:  testHandlers(existingMain),
	}
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	require.NoError(t, appConfig.AddService(existingService, rootServicesParent))
	require.NoError(t, appConfig.Save())

	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, err)

	requireAddDefaultServiceToTopology(t, independent, configPath)
	require.NoError(t, independent.addDefaultHandlerToTopology())

	serviceConfig, err := independent.topologyHandler.Service("custom-service")
	require.NoError(t, err)
	mainHandler := requireServiceHandler(t, serviceConfig, handlers.DefaultHandlerCategory)
	require.Equal(t, existingMain.Type, mainHandler.Type)
	require.Equal(t, existingMain.Endpoint, mainHandler.Endpoint)
}

func TestAddDefaultHandlerToTopologySkipsWhenHardcodedHandlersWereAdded(t *testing.T) {
	hardcodedMain := topologyConfig.IndependentHandler{
		Type:     topologyConfig.ReplierType,
		Category: handlers.DefaultHandlerCategory,
		Endpoint: message.NewEndpoint(testEndpointID(t, "hardcoded-main"), 0),
	}
	configPath := testConfigPath(t)
	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, err)
	require.NoError(t, independent.SetHandlerConfig(hardcodedMain))

	requireAddDefaultServiceToTopology(t, independent, configPath)
	require.NoError(t, independent.addHardcodedHandlersToTopology(independent.topology()))
	require.NoError(t, independent.addDefaultHandlerToTopology())

	serviceConfig, err := independent.topologyHandler.Service("custom-service")
	require.NoError(t, err)
	require.Equal(t, testHandlers(hardcodedMain), serviceConfig.Handlers)
}

func TestAddHardcodedServicesToTopologyAddsProxyService(t *testing.T) {
	proxyConfig := topologyConfig.Service{
		Type:      topologyConfig.ProxyType,
		Name:      "default-name-proxy",
		ModuleUrl: DefaultModuleUrl,
		Handlers: []topologyConfig.Handler{
			topologyConfig.ProxyHandler{
				IndependentHandler: topologyConfig.IndependentHandler{
					Type:     topologyConfig.SyncReplierType,
					Category: "default-name",
					Endpoint: message.NewEndpoint(testEndpointID(t, "proxy"), 8001),
				},
				Outbounds: []string{outboundLink("hello-world", handlers.DefaultHandlerCategory)},
			},
		},
	}
	independent, err := New("hello-world")
	require.NoError(t, err)
	configPath := testConfigPath(t)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, err)
	require.NoError(t, independent.SetServiceConfig(proxyConfig))

	require.NoError(t, independent.addHardcodedServicesToTopology(independent.topology()))
	requireAddDefaultServiceToTopology(t, independent, configPath)

	actual, err := independent.topologyHandler.Service("default-name-proxy")
	require.NoError(t, err)
	requireEqualPersistedService(t, proxyConfig, actual)
}

func TestAddHardcodedServicesToTopologyAddsServiceBeforeDefault(t *testing.T) {
	hardcodedMain := topologyConfig.IndependentHandler{
		Type:     topologyConfig.SyncReplierType,
		Category: handlers.DefaultHandlerCategory,
		Endpoint: message.NewEndpoint(testEndpointID(t, "hardcoded-main"), 0),
	}
	serviceConfig := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      "custom-service",
		ModuleUrl: "github.com/noPerfection/custom-service",
		Handlers:  testHandlers(hardcodedMain),
	}
	independent, err := New("custom-service")
	require.NoError(t, err)
	configPath := testConfigPath(t)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, err)
	require.NoError(t, independent.SetServiceConfig(serviceConfig))

	require.NoError(t, independent.addHardcodedServicesToTopology(independent.topology()))
	requireAddDefaultServiceToTopology(t, independent, configPath)

	actual, err := independent.topologyHandler.Service("custom-service")
	require.NoError(t, err)
	requireEqualPersistedService(t, serviceConfig, actual)
}

func TestAddHardcodedServicesToTopologyAllowsHardcodedHandlersForOtherService(t *testing.T) {
	hardcodedHandler := topologyConfig.IndependentHandler{
		Type:     topologyConfig.ReplierType,
		Category: "api",
		Endpoint: message.NewEndpoint(testEndpointID(t, "api"), 0),
	}
	serviceConfig := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      "other-service",
		ModuleUrl: DefaultModuleUrl,
	}
	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, testConfigPath(t))
	require.NoError(t, err)
	require.NoError(t, independent.SetServiceConfig(serviceConfig))
	require.NoError(t, independent.SetHandlerConfig(hardcodedHandler, "other-service"))

	require.NoError(t, independent.addHardcodedServicesToTopology(independent.topology()))
	require.NoError(t, independent.addHardcodedHandlersToTopology(independent.topology()))

	actual, err := independent.topologyHandler.Service("other-service")
	require.NoError(t, err)
	require.Equal(t, testHandlers(hardcodedHandler), actual.Handlers)
}

func TestAddHardcodedCommandDepsToTopologyAddsDepsToDefaultHandler(t *testing.T) {
	dep := topologyConfig.DepService{
		Name:    "account",
		Proxies: []string{linkTarget("account-proxy")},
	}
	independent, err := New("custom-service")
	require.NoError(t, err)
	configPath := testConfigPath(t)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, err)
	require.NoError(t, independent.SetCommandDeps(dep))

	requireAddDefaultServiceToTopology(t, independent, configPath)
	require.NoError(t, independent.addDefaultHandlerToTopology())
	require.NoError(t, independent.addHardcodedCommandDepsToTopology(independent.topology()))

	serviceConfig, err := independent.topologyHandler.Service("custom-service")
	require.NoError(t, err)
	mainHandler := requireServiceHandler(t, serviceConfig, handlers.DefaultHandlerCategory)
	require.Equal(t, []topologyConfig.DepService{dep}, mainHandler.CommandDeps)
}

func TestAddHardcodedEndpointsToTopologyUpdatesDefaultHandlerEndpoint(t *testing.T) {
	configPath := testConfigPath(t)
	endpoint := message.NewEndpoint(testEndpointID(t, "main"), 0)
	existingService := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      "custom-service",
		ModuleUrl: DefaultModuleUrl,
		Handlers: testHandlers(topologyConfig.IndependentHandler{
			Type:     topologyConfig.ReplierType,
			Category: handlers.DefaultHandlerCategory,
			Endpoint: handlers.DefaultHandlerEndpoint,
		}),
	}
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	require.NoError(t, appConfig.AddService(existingService, rootServicesParent))
	require.NoError(t, appConfig.Save())

	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, err)
	require.NoError(t, independent.SetEndpoint(endpoint))
	require.NoError(t, independent.addHardcodedEndpointsToTopology(independent.topology()))

	serviceConfig, err := independent.topologyHandler.Service("custom-service")
	require.NoError(t, err)
	mainHandler := requireServiceHandler(t, serviceConfig, handlers.DefaultHandlerCategory)
	require.Equal(t, endpoint, mainHandler.Endpoint)
}

func TestAddHardcodedEndpointsToTopologyUpdatesExplicitHandlerAndService(t *testing.T) {
	handler := topologyConfig.IndependentHandler{
		Type:     topologyConfig.ReplierType,
		Category: topologyConfig.ServiceManagerCategory,
		Endpoint: message.NewEndpoint(testEndpointID(t, "old-manager"), 0),
	}
	endpoint := message.NewEndpoint(testEndpointID(t, "manager"), 0)
	serviceConfig := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      "other-service",
		ModuleUrl: DefaultModuleUrl,
		Handlers:  testHandlers(handler),
	}
	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, testConfigPath(t))
	require.NoError(t, err)
	require.NoError(t, independent.SetServiceConfig(serviceConfig))
	require.NoError(t, independent.SetEndpoint(endpoint, topologyConfig.ServiceManagerCategory, "other-service"))

	require.NoError(t, independent.addHardcodedServicesToTopology(independent.topology()))
	require.NoError(t, independent.addHardcodedEndpointsToTopology(independent.topology()))

	actual, err := independent.topologyHandler.Service("other-service")
	require.NoError(t, err)
	managerHandler := requireServiceHandler(t, actual, topologyConfig.ServiceManagerCategory)
	require.Equal(t, endpoint, managerHandler.Endpoint)
}

func TestAddHardcodedEndpointsToTopologyCreatesDefaultManagerHandler(t *testing.T) {
	configPath := testConfigPath(t)
	endpoint := message.NewEndpoint(testEndpointID(t, "manager"), 4100)
	existingService := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      "custom-service",
		ModuleUrl: DefaultModuleUrl,
		Handlers: testHandlers(topologyConfig.IndependentHandler{
			Type:     topologyConfig.ReplierType,
			Category: handlers.DefaultHandlerCategory,
			Endpoint: handlers.DefaultHandlerEndpoint,
		}),
	}
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	require.NoError(t, appConfig.AddService(existingService, rootServicesParent))
	require.NoError(t, appConfig.Save())

	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, independent.SetEndpoint(endpoint, topologyConfig.ServiceManagerCategory))
	require.NoError(t, independent.addHardcodedEndpointsToTopology(independent.topology()))

	serviceConfig, err := independent.topologyHandler.Service("custom-service")
	require.NoError(t, err)
	managerHandler := requireServiceHandler(t, serviceConfig, topologyConfig.ServiceManagerCategory)
	require.Equal(t, endpoint, managerHandler.Endpoint)
	require.Equal(t, topologyConfig.SyncReplierType, managerHandler.Type)
}

func TestAddHardcodedCommandDepsToTopologyAddsDepsToExplicitHandlerAndService(t *testing.T) {
	handler := topologyConfig.IndependentHandler{
		Type:     topologyConfig.ReplierType,
		Category: "api",
		Endpoint: message.NewEndpoint(testEndpointID(t, "api"), 0),
	}
	dep := topologyConfig.DepService{
		Name:       "metrics",
		Extensions: []string{linkTarget("metrics-extension")},
	}
	serviceConfig := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      "other-service",
		ModuleUrl: DefaultModuleUrl,
		Handlers:  testHandlers(handler),
	}
	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, testConfigPath(t))
	require.NoError(t, err)
	require.NoError(t, independent.SetServiceConfig(serviceConfig))
	require.NoError(t, independent.SetCommandDeps(dep, "api", "other-service"))

	require.NoError(t, independent.addHardcodedServicesToTopology(independent.topology()))
	require.NoError(t, independent.addHardcodedCommandDepsToTopology(independent.topology()))

	actual, err := independent.topologyHandler.Service("other-service")
	require.NoError(t, err)
	apiHandler := requireServiceHandler(t, actual, "api")
	require.Equal(t, []topologyConfig.DepService{dep}, apiHandler.CommandDeps)
}

func TestAddHardcodedCommandDepsToTopologyRejectsMissingHandler(t *testing.T) {
	dep := topologyConfig.DepService{Name: "account"}
	independent, err := New("custom-service")
	require.NoError(t, err)
	configPath := testConfigPath(t)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, err)
	require.NoError(t, independent.SetCommandDeps(dep, "missing-handler"))

	requireAddDefaultServiceToTopology(t, independent, configPath)

	err = independent.addHardcodedCommandDepsToTopology(independent.topology())
	require.Error(t, err)
	require.Contains(t, err.Error(), `HandlerByCategory("missing-handler")`)
}

func TestEnsureProxyHandlerOutboundAddsRouteAndOutboundURL(t *testing.T) {
	existingOutbound := outboundLink("custom-service", "api")
	proxyConfig := topologyConfig.ProxyHandler{
		IndependentHandler: topologyConfig.IndependentHandler{
			Type:     topologyConfig.SyncReplierType,
			Category: handlers.DefaultHandlerCategory,
			Endpoint: message.NewEndpoint(testEndpointID(t, "proxy"), 0),
		},
		Routes:    []string{"existing"},
		Outbounds: []string{existingOutbound},
	}
	newOutbound := outboundLink("custom-service", "web")

	proxyConfig.Routes = appendUnique(proxyConfig.Routes, "hello")
	changed := proxyConfig.SetOutbound(newOutbound)
	require.True(t, changed)
	require.ElementsMatch(t, []string{"existing", "hello"}, proxyConfig.Routes)
	require.Len(t, proxyConfig.Outbounds, 2)
	require.Contains(t, proxyConfig.Outbounds, existingOutbound)
	require.Contains(t, proxyConfig.Outbounds, newOutbound)

	changed = proxyConfig.SetOutbound(newOutbound)
	require.False(t, changed)
	require.Len(t, proxyConfig.Outbounds, 2)
}

func TestCommandOutboundTargetUsesFacadeURL(t *testing.T) {
	configPath := testConfigPath(t)
	apiHandler := topologyConfig.IndependentHandler{
		Type:     topologyConfig.SyncReplierType,
		Category: "api",
		Endpoint: message.NewEndpoint(testEndpointID(t, "api"), 0),
	}
	serviceConfig := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      "custom-service",
		ModuleUrl: DefaultModuleUrl,
		Handlers:  testHandlers(apiHandler),
	}
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	require.NoError(t, appConfig.AddService(serviceConfig, rootServicesParent))
	require.NoError(t, appConfig.Save())

	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, err)
	serviceLink, err := independent.topology().GetLink(independent.rawMushroomURL)
	require.NoError(t, err)
	outboundURL, err := mushroom.As(serviceLink, "api")
	require.NoError(t, err)
	require.Contains(t, outboundURL.String(), "services[name:custom-service]&category=api")
}

func TestHandlerDepProxyOutboundTargetsUsesNextProxyThenCommandProxyForwards(t *testing.T) {
	configPath := testConfigPath(t)
	proxyService := func(name, endpointID string) topologyConfig.Service {
		return topologyConfig.Service{
			Type:      topologyConfig.ProxyType,
			Name:      name,
			ModuleUrl: DefaultModuleUrl,
			Handlers: []topologyConfig.Handler{
				topologyConfig.ProxyHandler{
					IndependentHandler: topologyConfig.IndependentHandler{
						Type:     topologyConfig.SyncReplierType,
						Category: handlers.DefaultHandlerCategory,
						Endpoint: message.NewEndpoint(testEndpointID(t, endpointID), 0),
					},
				},
			},
		}
	}
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	for _, svc := range []topologyConfig.Service{
		proxyService("entrypoint", "entrypoint"),
		proxyService("audit", "audit"),
		proxyService("default-name-proxy", "default-name-proxy"),
	} {
		require.NoError(t, appConfig.AddService(svc, rootServicesParent))
	}

	apiHandler := topologyConfig.IndependentHandler{
		Type:     topologyConfig.SyncReplierType,
		Category: "api",
		Endpoint: message.NewEndpoint(testEndpointID(t, "api"), 0),
		CommandDeps: []topologyConfig.DepService{
			{
				Name:    "hello",
				Proxies: []string{linkTarget("default-name-proxy")},
			},
		},
	}
	serviceConfig := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      "custom-service",
		ModuleUrl: DefaultModuleUrl,
		Handlers:  testHandlers(apiHandler),
	}
	require.NoError(t, appConfig.AddService(serviceConfig, rootServicesParent))
	require.NoError(t, appConfig.Save())

	proxies := []string{linkTarget("entrypoint"), linkTarget("audit")}

	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)
	setIndependentMushroomURL(t, independent, configPath)
	outboundURL, commandOutbounds, err := handlerDepProxyOutboundTargets(independent.topology(), independent.mushroomURL, apiHandler, proxies, 0, []string{"age-verification", "hello"})
	require.NoError(t, err)
	require.Contains(t, outboundURL, "services[name:audit]&category="+handlers.DefaultHandlerCategory)
	require.Empty(t, commandOutbounds)

	outboundURL, commandOutbounds, err = handlerDepProxyOutboundTargets(independent.topology(), independent.mushroomURL, apiHandler, proxies, 1, []string{"age-verification", "hello"})
	require.NoError(t, err)
	require.Contains(t, outboundURL, "services[name:custom-service]&category=api")
	require.Len(t, commandOutbounds, 1)
	require.Contains(t, commandOutbounds["hello"], "services[name:default-name-proxy]")
}

func TestEnsureProxyHandlerForwardSetsCommandOutboundURL(t *testing.T) {
	proxyConfig := topologyConfig.ProxyHandler{}
	outboundURL := outboundLink("next-proxy", "proxy-api")

	proxyConfig, changed := ensureProxyHandlerForward(proxyConfig, "hello", outboundURL)
	require.True(t, changed)
	require.Equal(t, map[string]string{"hello": outboundURL}, proxyConfig.Forward)

	proxyConfig, changed = ensureProxyHandlerForward(proxyConfig, "hello", outboundURL)
	require.False(t, changed)
}

func TestValidateProtocolOrders(t *testing.T) {
	serviceTCP := func(t *testing.T) topologyConfig.Service {
		return protocolOutboundService(t, "service", topologyConfig.IndependentType, "tcp")
	}
	serviceInproc := func(t *testing.T) topologyConfig.Service {
		return protocolOutboundService(t, "service", topologyConfig.IndependentType, "inproc")
	}
	serviceIPC := func(t *testing.T) topologyConfig.Service {
		return protocolOutboundService(t, "service", topologyConfig.IndependentType, "ipc")
	}
	commandProxyIPC := func(t *testing.T) topologyConfig.Service {
		return protocolProxyService(t, "command-proxy", "ipc")
	}
	commandProxyInproc := func(t *testing.T) topologyConfig.Service {
		return protocolProxyService(t, "command-proxy", "inproc")
	}

	tests := []struct {
		name    string
		service topologyConfig.Service
		fixture func(t *testing.T) []topologyConfig.Service
		wantErr string
	}{
		{
			name: "inproc proxy to default tcp service passes",
			service: protocolProxyService(
				t,
				"proxy",
				"inproc",
				protocolOutboundLink("service"),
			),
			fixture: func(t *testing.T) []topologyConfig.Service { return []topologyConfig.Service{serviceTCP(t)} },
		},
		{
			name: "ipc proxy to default tcp service passes",
			service: protocolProxyService(
				t,
				"proxy",
				"ipc",
				protocolOutboundLink("service"),
			),
			fixture: func(t *testing.T) []topologyConfig.Service { return []topologyConfig.Service{serviceTCP(t)} },
		},
		{
			name: "ipc proxy to inproc service fails",
			service: protocolProxyService(
				t,
				"proxy",
				"ipc",
				protocolOutboundLink("service"),
			),
			fixture: func(t *testing.T) []topologyConfig.Service { return []topologyConfig.Service{serviceInproc(t)} },
			wantErr: "can not access from ipc to inproc",
		},
		{
			name: "inproc proxy to inproc service passes",
			service: protocolProxyService(
				t,
				"proxy",
				"inproc",
				protocolOutboundLink("service"),
			),
			fixture: func(t *testing.T) []topologyConfig.Service { return []topologyConfig.Service{serviceInproc(t)} },
		},
		{
			name: "inproc proxy to ipc proxy to tcp service passes",
			service: protocolProxyService(
				t,
				"proxy-a",
				"inproc",
				protocolOutboundLink("proxy-b"),
			),
			fixture: func(t *testing.T) []topologyConfig.Service {
				return []topologyConfig.Service{
					protocolProxyService(t, "proxy-b", "ipc", protocolOutboundLink("service")),
					serviceTCP(t),
				}
			},
		},
		{
			name: "tcp proxy to inproc proxy to ipc service fails",
			service: protocolProxyService(
				t,
				"proxy-a",
				"tcp",
				protocolOutboundLink("proxy-b"),
			),
			fixture: func(t *testing.T) []topologyConfig.Service {
				return []topologyConfig.Service{
					protocolProxyService(t, "proxy-b", "inproc", protocolOutboundLink("service")),
					serviceIPC(t),
				}
			},
			wantErr: "can not access from tcp to inproc",
		},
		{
			name: "inproc handler proxy with ipc command proxy and ipc service passes",
			service: protocolProxyService(
				t,
				"handler-proxy",
				"inproc",
				protocolOutboundLink("command-proxy"),
				protocolOutboundLink("service"),
			),
			fixture: func(t *testing.T) []topologyConfig.Service {
				return []topologyConfig.Service{commandProxyIPC(t), serviceIPC(t)}
			},
		},
		{
			name: "tcp handler proxy with ipc command proxy and inproc service fails at command proxy",
			service: protocolProxyService(
				t,
				"handler-proxy",
				"tcp",
				protocolOutboundLink("command-proxy"),
				protocolOutboundLink("service"),
			),
			fixture: func(t *testing.T) []topologyConfig.Service {
				return []topologyConfig.Service{commandProxyIPC(t), serviceInproc(t)}
			},
			wantErr: "can not access from tcp to ipc",
		},
		{
			name: "ipc handler proxy with ipc command proxy and inproc service fails at service",
			service: protocolProxyService(
				t,
				"handler-proxy",
				"ipc",
				protocolOutboundLink("command-proxy"),
				protocolOutboundLink("service"),
			),
			fixture: func(t *testing.T) []topologyConfig.Service {
				return []topologyConfig.Service{commandProxyIPC(t), serviceInproc(t)}
			},
			wantErr: "can not access from ipc to inproc",
		},
		{
			name: "tcp handler proxy with inproc command proxy and inproc service fails at command proxy",
			service: protocolProxyService(
				t,
				"handler-proxy",
				"tcp",
				protocolOutboundLink("command-proxy"),
				protocolOutboundLink("service"),
			),
			fixture: func(t *testing.T) []topologyConfig.Service {
				return []topologyConfig.Service{commandProxyInproc(t), serviceInproc(t)}
			},
			wantErr: "can not access from tcp to inproc",
		},
		{
			name: "tcp handler marked inproc can access inproc command proxy and service",
			service: protocolProxyServiceWithInprocHandlers(
				t,
				"handler-proxy",
				"tcp",
				[]string{handlers.DefaultHandlerCategory},
				protocolOutboundLink("command-proxy"),
				protocolOutboundLink("service"),
			),
			fixture: func(t *testing.T) []topologyConfig.Service {
				return []topologyConfig.Service{commandProxyInproc(t), serviceInproc(t)}
			},
		},
		{
			name: "tcp handler marked ipc can access ipc command proxy and ipc service",
			service: protocolProxyServiceWithIpcHandlers(
				t,
				"handler-proxy",
				"tcp",
				[]string{handlers.DefaultHandlerCategory},
				protocolOutboundLink("command-proxy"),
				protocolOutboundLink("service"),
			),
			fixture: func(t *testing.T) []topologyConfig.Service {
				return []topologyConfig.Service{commandProxyIPC(t), serviceIPC(t)}
			},
		},
		{
			name: "tcp handler marked ipc fails when accessing inproc service",
			service: protocolProxyServiceWithIpcHandlers(
				t,
				"handler-proxy",
				"tcp",
				[]string{handlers.DefaultHandlerCategory},
				protocolOutboundLink("command-proxy"),
				protocolOutboundLink("service"),
			),
			fixture: func(t *testing.T) []topologyConfig.Service {
				return []topologyConfig.Service{commandProxyIPC(t), serviceInproc(t)}
			},
			wantErr: "can not access from ipc to inproc",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			services := append(tt.fixture(t), tt.service)
			cfg := setupProtocolValidationConfig(t, services...)
			err := cfg.ValidateProtocolOrdersFor(tt.service)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func protocolProxyService(t *testing.T, name string, protocol string, outbounds ...string) topologyConfig.Service {
	t.Helper()
	return protocolProxyServiceWithInprocHandlers(t, name, protocol, nil, outbounds...)
}

func protocolProxyServiceWithInprocHandlers(t *testing.T, name string, protocol string, inprocHandlers []string, outbounds ...string) topologyConfig.Service {
	t.Helper()
	return protocolProxyLikeServiceWithHandlerParameters(t, name, topologyConfig.ProxyType, protocol, inprocHandlers, nil, outbounds...)
}

func protocolProxyServiceWithIpcHandlers(t *testing.T, name string, protocol string, ipcHandlers []string, outbounds ...string) topologyConfig.Service {
	t.Helper()
	return protocolProxyLikeServiceWithHandlerParameters(t, name, topologyConfig.ProxyType, protocol, nil, ipcHandlers, outbounds...)
}

func protocolProxyLikeServiceWithInprocHandlers(t *testing.T, name string, serviceType topologyConfig.Type, protocol string, inprocHandlers []string, outbounds ...string) topologyConfig.Service {
	t.Helper()
	return protocolProxyLikeServiceWithHandlerParameters(t, name, serviceType, protocol, inprocHandlers, nil, outbounds...)
}

func protocolProxyLikeServiceWithHandlerParameters(t *testing.T, name string, serviceType topologyConfig.Type, protocol string, inprocHandlers, ipcHandlers []string, outbounds ...string) topologyConfig.Service {
	t.Helper()
	proxyHandler := topologyConfig.ProxyHandler{
		IndependentHandler: topologyConfig.IndependentHandler{
			Type:     topologyConfig.SyncReplierType,
			Category: handlers.DefaultHandlerCategory,
			Endpoint: protocolEndpoint(t, name, protocol),
		},
		Routes:    []string{message.Any},
		Outbounds: append([]string(nil), outbounds...),
	}
	return topologyConfig.Service{
		Type:      serviceType,
		Name:      name,
		ModuleUrl: DefaultModuleUrl,
		StartCommand: func() string {
			if protocol == "ipc" {
				return "/bin/true"
			}
			if len(ipcHandlers) > 0 {
				return "/bin/true"
			}
			return ""
		}(),
		Parameters: func() datatype.KeyValue {
			if len(inprocHandlers) == 0 && len(ipcHandlers) == 0 {
				return nil
			}
			params := datatype.New()
			if len(inprocHandlers) > 0 {
				params = params.Set(topologyConfig.InprocHandlersParameter, inprocHandlers)
			}
			if len(ipcHandlers) > 0 {
				params = params.Set(topologyConfig.IpcHandlersParameter, ipcHandlers)
			}
			return params
		}(),
		Handlers: []topologyConfig.Handler{
			proxyHandler,
		},
	}
}

func protocolOutboundLink(name string) string {
	return outboundLink(name, handlers.DefaultHandlerCategory)
}

func protocolOutboundService(t *testing.T, name string, serviceType topologyConfig.Type, protocol string) topologyConfig.Service {
	t.Helper()
	service := topologyConfig.Service{
		Type:      serviceType,
		Name:      name,
		ModuleUrl: DefaultModuleUrl,
		Handlers: []topologyConfig.Handler{
			topologyConfig.IndependentHandler{
				Type:     topologyConfig.SyncReplierType,
				Category: handlers.DefaultHandlerCategory,
				Endpoint: protocolEndpoint(t, name, protocol),
			},
		},
	}
	if protocol == "ipc" {
		service.StartCommand = "/bin/true"
	}
	return service
}

func requireEqualPersistedService(t *testing.T, expected, actual topologyConfig.Service) {
	t.Helper()
	require.Equal(t, expected.Type, actual.Type)
	require.Equal(t, expected.Name, actual.Name)
	require.Equal(t, expected.ModuleUrl, actual.ModuleUrl)
	require.Equal(t, expected.StartCommand, actual.StartCommand)
	require.Equal(t, expected.HandlerDeps, actual.HandlerDeps)
	require.Equal(t, expected.Parameters, actual.Parameters)
	require.Equal(t, len(expected.Handlers), len(actual.Handlers))
	for i := range expected.Handlers {
		require.Equal(t, expected.Handlers[i], actual.Handlers[i])
	}
}

func setupProtocolValidationConfig(t *testing.T, fixtures ...topologyConfig.Service) *topologyConfig.NoPerfection {
	t.Helper()
	configPath := testConfigPath(t)
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	for _, svc := range fixtures {
		require.NoError(t, appConfig.AddService(svc, rootServicesParent))
	}
	require.NoError(t, appConfig.Save())

	reloaded, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	return &reloaded
}

func setupProtocolValidationIndependent(t *testing.T, fixtures ...topologyConfig.Service) *Independent {
	t.Helper()
	configPath := testConfigPath(t)
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	for _, svc := range fixtures {
		require.NoError(t, appConfig.AddService(svc, rootServicesParent))
	}
	require.NoError(t, appConfig.Save())
	return requireNewIndependent(t, "protocol-test", configPath)
}

func protocolEndpoint(t *testing.T, name string, protocol string) message.Endpoint {
	t.Helper()
	switch protocol {
	case "inproc":
		return message.NewEndpoint(testEndpointID(t, name), 0)
	case "ipc":
		return message.NewEndpoint("tmp/"+testEndpointID(t, name), 0)
	case "tcp":
		// Ports held by other programs on the machine are skipped; services bind on all interfaces.
		for {
			port := 8000 + testEndpointSeq.Add(1)
			listener, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
			if err != nil {
				continue
			}
			_ = listener.Close()
			return message.NewEndpoint("localhost", port)
		}
	default:
		t.Fatalf("unknown protocol %q", protocol)
		return message.Endpoint{}
	}
}

func TestAddHardcodedHandlerDepsToTopologyAddsDepsToDefaultService(t *testing.T) {
	dep := topologyConfig.DepService{
		Name:    "account",
		Proxies: []string{linkTarget("account-proxy")},
	}
	independent, err := New("custom-service")
	require.NoError(t, err)
	configPath := testConfigPath(t)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, err)
	require.NoError(t, independent.SetHandlerDeps(dep))

	requireAddDefaultServiceToTopology(t, independent, configPath)
	require.NoError(t, independent.addHardcodedHandlerDepsToTopology(independent.topology()))

	serviceConfig, err := independent.topologyHandler.Service("custom-service")
	require.NoError(t, err)
	require.Equal(t, []topologyConfig.DepService{dep}, serviceConfig.HandlerDeps)
}

func TestAddHardcodedServiceParamsToTopologyMergesParams(t *testing.T) {
	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, testConfigPath(t))
	require.NoError(t, err)
	require.NoError(t, independent.SetServiceConfig(topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      "custom-service",
		ModuleUrl: DefaultModuleUrl,
	}))
	require.NoError(t, independent.SetServiceParams(datatype.New().Set("mode", "tutorial")))

	require.NoError(t, independent.addHardcodedServicesToTopology(independent.topology()))
	require.NoError(t, independent.addHardcodedServiceParamsToTopology(independent.topology()))

	serviceConfig, err := independent.topologyHandler.Service("custom-service")
	require.NoError(t, err)
	require.Equal(t, "tutorial", serviceConfig.Parameters["mode"])
}

func TestAddHardcodedHandlerDepsToTopologyAddsDepsToExplicitService(t *testing.T) {
	dep := topologyConfig.DepService{
		Name:       "metrics",
		Extensions: []string{linkTarget("metrics-extension")},
	}
	serviceConfig := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      "other-service",
		ModuleUrl: DefaultModuleUrl,
	}
	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, testConfigPath(t))
	require.NoError(t, err)
	require.NoError(t, independent.SetServiceConfig(serviceConfig))
	require.NoError(t, independent.SetHandlerDeps(dep, "other-service"))

	require.NoError(t, independent.addHardcodedServicesToTopology(independent.topology()))
	require.NoError(t, independent.addHardcodedHandlerDepsToTopology(independent.topology()))

	actual, err := independent.topologyHandler.Service("other-service")
	require.NoError(t, err)
	require.Equal(t, []topologyConfig.DepService{dep}, actual.HandlerDeps)
}

func TestAddHardcodedHandlerDepsToTopologyRejectsMissingService(t *testing.T) {
	dep := topologyConfig.DepService{Name: "account"}
	independent, err := New("custom-service")
	require.NoError(t, err)
	configPath := testConfigPath(t)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, err)
	require.NoError(t, independent.SetHandlerDeps(dep, "missing-service"))

	requireAddDefaultServiceToTopology(t, independent, configPath)

	err = independent.addHardcodedHandlerDepsToTopology(independent.topology())
	require.Error(t, err)
	require.Contains(t, err.Error(), `topology.Service("missing-service")`)
}

func TestAddHardcodedHandlersToTopologyAddsHandlersToDefaultService(t *testing.T) {
	hardcodedMain := topologyConfig.IndependentHandler{
		Type:     topologyConfig.SyncReplierType,
		Category: handlers.DefaultHandlerCategory,
		Endpoint: message.NewEndpoint(testEndpointID(t, "hardcoded-main"), 0),
	}
	independent, err := New("custom-service")
	require.NoError(t, err)
	configPath := testConfigPath(t)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, err)
	require.NoError(t, independent.SetHandlerConfig(hardcodedMain))

	requireAddDefaultServiceToTopology(t, independent, configPath)
	require.NoError(t, independent.addHardcodedHandlersToTopology(independent.topology()))
	require.NoError(t, independent.addDefaultHandlerToTopology())

	serviceConfig, err := independent.topologyHandler.Service("custom-service")
	require.NoError(t, err)
	require.Equal(t, testHandlers(hardcodedMain), serviceConfig.Handlers)
}

func TestAddHardcodedHandlersToTopologyOverwritesExistingCategory(t *testing.T) {
	configPath := testConfigPath(t)
	existingMain := topologyConfig.IndependentHandler{
		Type:     topologyConfig.ReplierType,
		Category: handlers.DefaultHandlerCategory,
		Endpoint: message.NewEndpoint(testEndpointID(t, "existing-main"), 0),
	}
	hardcodedMain := topologyConfig.IndependentHandler{
		Type:     topologyConfig.SyncReplierType,
		Category: handlers.DefaultHandlerCategory,
		Endpoint: message.NewEndpoint(testEndpointID(t, "hardcoded-main"), 0),
	}
	existingService := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      "custom-service",
		ModuleUrl: DefaultModuleUrl,
		Handlers:  testHandlers(existingMain),
	}
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	require.NoError(t, appConfig.AddService(existingService, rootServicesParent))
	require.NoError(t, appConfig.Save())

	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, err)
	require.NoError(t, independent.SetHandlerConfig(hardcodedMain))

	require.NoError(t, independent.addHardcodedHandlersToTopology(independent.topology()))

	serviceConfig, err := independent.topologyHandler.Service("custom-service")
	require.NoError(t, err)
	require.Equal(t, testHandlers(hardcodedMain), serviceConfig.Handlers)
}

func TestAddHardcodedHandlersToTopologyRejectsMissingService(t *testing.T) {
	independent, err := New("custom-service")
	require.NoError(t, err)
	configPath := testConfigPath(t)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, err)
	require.NoError(t, independent.SetHandlerConfig(topologyConfig.IndependentHandler{
		Type:     topologyConfig.ReplierType,
		Category: handlers.DefaultHandlerCategory,
		Endpoint: message.NewEndpoint(testEndpointID(t, "missing-service-main"), 0),
	}, "missing-service"))

	requireAddDefaultServiceToTopology(t, independent, configPath)

	err = independent.addHardcodedHandlersToTopology(independent.topology())
	require.Error(t, err)
	require.Contains(t, err.Error(), `topology.Service("missing-service")`)
}

func TestAddTopologyHandlersRegistersServiceHandlersExceptManager(t *testing.T) {
	configPath := testConfigPath(t)
	mainHandler := topologyConfig.IndependentHandler{
		Type:     topologyConfig.ReplierType,
		Category: handlers.DefaultHandlerCategory,
		Endpoint: message.NewEndpoint(testEndpointID(t, "main"), 0),
	}
	managerHandler := topologyConfig.IndependentHandler{
		Type:     topologyConfig.SyncReplierType,
		Category: ServiceManagerCategory,
		Endpoint: message.NewEndpoint(testEndpointID(t, "manager"), 0),
	}
	existingService := topologyConfig.Service{
		Type:      topologyConfig.IndependentType,
		Name:      "custom-service",
		ModuleUrl: DefaultModuleUrl,
		Handlers:  testHandlers(mainHandler, managerHandler),
	}
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	require.NoError(t, appConfig.AddService(existingService, rootServicesParent))
	require.NoError(t, appConfig.Save())

	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)
	require.NoError(t, err)

	requireAddDefaultServiceToTopology(t, independent, configPath)
	require.NoError(t, independent.addTopologyHandlersToHandlers())

	require.True(t, independent.Setup.IsHandlerExist(handlers.DefaultHandlerCategory))
	require.False(t, independent.Setup.IsHandlerExist(ServiceManagerCategory))
}

func TestStartCreatesDefaultHandlerAndStartsManager(t *testing.T) {
	configPath := testConfigPath(t)
	independent, err := New("custom-service")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)

	requireAddDefaultServiceToTopology(t, independent, configPath)
	require.NoError(t, independent.addDefaultHandlerToTopology())

	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	serviceConfig, err := appConfig.GetService("custom-service")
	require.NoError(t, err)
	mainHandler := requireServiceHandler(t, serviceConfig, handlers.DefaultHandlerCategory)
	require.Equal(t, handlers.DefaultHandlerEndpoint, mainHandler.Endpoint)

	setIndependentMushroomURL(t, independent, configPath)
	require.NoError(t, independent.ensureServiceManager())
	require.NotNil(t, independent.manager)
	require.Equal(t, DefaultServiceManagerEndpoint, independent.manager.Endpoint())
}

func TestNewRejectsInvalidParams(t *testing.T) {
	_, err := New("service", testConfigPath(t), "extra")
	require.EqualError(t, err, "too many arguments, expected at most one service name")

	_, err = New(10)
	require.EqualError(t, err, "name argument must be string")
}

func TestSetTopologyParamsRejectsInvalidParams(t *testing.T) {
	independent, err := New("service")
	require.NoError(t, err)

	err = independent.SetTopologyParams(map[string]any{TopologyParamFilepath: 10})
	require.EqualError(t, err, `topology param "filepath" must be string`)

	err = independent.SetTopologyParams(map[string]any{"other": "x"})
	require.EqualError(t, err, `unsupported topology param "other"`)
}

func TestStartIpcServiceSkipsDuplicateRefs(t *testing.T) {
	urls := []string{
		linkTarget("entrypoint"),
		linkTarget("entrypoint"),
	}
	startedRefs := make(map[string]struct{})
	for _, url := range urls {
		const linkPrefix = "pkg:$?var=services[name:"
		serviceName := strings.TrimSuffix(strings.TrimPrefix(url, linkPrefix), "]")
		if _, done := startedRefs[serviceName]; done {
			continue
		}
		startedRefs[serviceName] = struct{}{}
	}
	require.Len(t, startedRefs, 1)
}

func TestStartIpcServiceRequiresStartCommand(t *testing.T) {
	service := topologyConfig.Service{Name: "ipc-proxy"}
	require.Empty(t, service.StartCommand)
	require.EqualError(
		t,
		fmt.Errorf("service '%s' has no start command given", service.Name),
		"service 'ipc-proxy' has no start command given",
	)
}

func Test004ServiceStartKeepsProxyPublicKeys(t *testing.T) {
	configPath := testConfigPath(t)
	proxyWithKey := func(name string) topologyConfig.Service {
		return topologyConfig.Service{
			Type:      topologyConfig.ProxyType,
			Name:      name,
			ModuleUrl: DefaultModuleUrl,
			Parameters: datatype.New().
				Set("public-key", name+"-manager-key").
				Set("allowed", map[string]any{"manager": map[string]any{}}),
			Handlers: []topologyConfig.Handler{
				topologyConfig.ProxyHandler{
					IndependentHandler: topologyConfig.IndependentHandler{
						Type:     topologyConfig.SyncReplierType,
						Category: "main",
						Endpoint: message.NewEndpoint(testEndpointID(t, name), 8000),
					},
					Routes: []string{"hello"},
				},
			},
		}
	}
	appConfig, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	for _, svc := range []topologyConfig.Service{
		proxyWithKey("default-name-proxy"),
		proxyWithKey("upper-case-names"),
		{
			Type:      topologyConfig.IndependentType,
			Name:      "hello-world",
			ModuleUrl: DefaultModuleUrl,
			Handlers:  testHandlers(topologyConfig.IndependentHandler{Type: topologyConfig.ReplierType, Category: "main", Endpoint: message.NewEndpoint(testEndpointID(t, "hw"), 8000)}),
		},
	} {
		require.NoError(t, appConfig.AddService(svc, rootServicesParent))
	}
	require.NoError(t, appConfig.Save())

	bareProxy := func(name string) topologyConfig.Service {
		return topologyConfig.Service{
			Type:      topologyConfig.ProxyType,
			Name:      name,
			ModuleUrl: "github.com/noPerfection/service/examples/006-multiple-proxies/cmd/proxy",
			Handlers: []topologyConfig.Handler{
				topologyConfig.ProxyHandler{
					IndependentHandler: topologyConfig.IndependentHandler{
						Type:     topologyConfig.SyncReplierType,
						Category: "main",
						Endpoint: message.NewEndpoint("localhost", 8001),
					},
					Routes: []string{"hello"},
				},
				topologyConfig.IndependentHandler{
					Type:     topologyConfig.SyncReplierType,
					Category: topologyConfig.ServiceManagerCategory,
					Endpoint: message.NewEndpoint("localhost", 8002),
				},
			},
		}
	}

	independent, err := New("hello-world")
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, configPath)
	// Same as tutorial/004-multiple-proxies/cmd/service/main.go — no per-proxy mushroomURL.
	// Only the last config is stored; it overwrites "mode" and leaves public-key in place.
	upper := bareProxy("upper-case-names")
	upper.Parameters = datatype.New().Set("mode", "tutorial")
	require.NoError(t, independent.SetServiceConfig(bareProxy("default-name-proxy")))
	require.NoError(t, independent.SetServiceConfig(upper))

	require.NoError(t, independent.setupTopologyConnection())
	require.NoError(t, independent.addHardcodedServicesToTopology(independent.topology()))

	reloaded, err := topologyConfig.Load(configPath)
	require.NoError(t, err)
	services, err := reloaded.GetServices(rootServicesParent)
	require.NoError(t, err)

	var defaultPK, upperPK, upperMode string
	for _, svc := range services {
		if svc.Parameters == nil {
			continue
		}
		pk, _ := svc.Parameters.StringValue("public-key")
		switch svc.Name {
		case "default-name-proxy":
			defaultPK = pk
		case "upper-case-names":
			upperPK = pk
			upperMode, _ = svc.Parameters.StringValue("mode")
		}
	}
	require.Equal(t, "default-name-proxy-manager-key", defaultPK, "default-name-proxy public-key must survive hello-world addHardcodedServicesToTopology")
	require.Equal(t, "upper-case-names-manager-key", upperPK, "upper-case-names public-key must survive a SetServiceConfig that does not set it")
	require.Equal(t, "tutorial", upperMode)
}
