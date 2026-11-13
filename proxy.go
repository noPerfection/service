package service

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/log"
	protocolClient "github.com/noPerfection/protocol/client"
	"github.com/noPerfection/protocol/handler/npac"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/handlers"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/service/package_url"
	"github.com/noPerfection/service/zap"
	"github.com/noPerfection/topology"
	"github.com/noPerfection/topology/config"
)

// Proxy keeps the minimal proxy service state.
type Proxy struct {
	*handlers.ProxySetup
	*WithHardcodedTopology
	*TopologyConnection
	name                           string
	mushroomURL                    mushroom.TopologyURL
	blocker                        *sync.WaitGroup
	manager                        *manager.ProxyManager // manage this proxy from other parts
	aiClient                       *AiClient
	ipcStarted                     map[string]struct{}
	pendingHandshakeInterval       time.Duration
	pendingHandshakeRequestTimeout time.Duration
}

func (proxy *Proxy) dereference() string {
	if proxy.mushroomURL.String() == "" {
		return proxy.name
	}
	return proxy.mushroomURL.AsDereference().String()
}

// Follows pkg:golang/github.com/noPerfection/service?object=Service&root=no_perfection.go
func (proxy *Proxy) isService() {}

func (proxy *Proxy) AsIndependent() (*Independent, bool) {
	return nil, false
}

func (proxy *Proxy) AsProxy() (*Proxy, bool) {
	if proxy == nil {
		return nil, false
	}
	return proxy, true
}

func (proxy *Proxy) AsExtension() (*Extension, bool) {
	return nil, false
}

// NewProxy returns a new proxy service.
func NewProxy(name string) (*Proxy, error) {
	if name == "" {
		return nil, fmt.Errorf("name argument is required")
	}

	setup := handlers.NewProxyHandlers(name)

	proxy := Proxy{
		ProxySetup:                     setup,
		WithHardcodedTopology:          NewHardcodedTopologies(name),
		TopologyConnection:             newTopologyConnection(),
		name:                           name,
		pendingHandshakeInterval:       -1,
		pendingHandshakeRequestTimeout: -1,
	}

	return &proxy, nil
}

// EnableLogger toggles the optional proxy logger.
func (proxy *Proxy) EnableLogger(enable bool) error {
	if !enable {
		if err := proxy.ProxySetup.SetLogger(nil); err != nil {
			return fmt.Errorf("proxyHandlers.SetLogger: %w", err)
		}
		return nil
	}

	logger, err := log.New(proxy.name, true)
	if err != nil {
		return fmt.Errorf("log.New(%s): %w", proxy.name, err)
	}
	if err := proxy.ProxySetup.SetLogger(logger); err != nil {
		return fmt.Errorf("proxyHandlers.SetLogger: %w", err)
	}

	if proxy.manager != nil {
		if err := proxy.manager.SetLogger(logger); err != nil {
			return fmt.Errorf("manager.SetLogger: %w", err)
		}
	}

	return nil
}

// SetHandshakeInterval sets how often this proxy's background handshake runs.
// A given interval must be between 50ms and 5 minutes.
func (proxy *Proxy) SetHandshakeInterval(interval time.Duration) {
	proxy.pendingHandshakeInterval = interval
}

// SetHandshakeRequestTimeout sets the per-request timeout for handshake RPCs to dependency managers.
// Zero clears the override (protocol-based default applies).
func (proxy *Proxy) SetHandshakeRequestTimeout(timeout time.Duration) {
	proxy.pendingHandshakeRequestTimeout = timeout
}

// Type returns the configuration type for a proxy service.
func (proxy *Proxy) Type() config.Type {
	return config.ProxyType
}

func (proxy *Proxy) addDefaultServiceToTopology() error {
	tp := proxy.topology()
	serviceConfig, err := tp.Service(proxy.dereference())
	if err == nil {
		return nil
	}

	serviceConfig = config.Service{
		Type:     config.ProxyType,
		Name:     proxy.name,
		Handlers: []config.Handler{},
	}
	if serviceConfig.ModuleUrl == "" {
		moduleURL, err := package_url.FillDefaultModuleURL()
		if err != nil {
			return err
		}
		serviceConfig.ModuleUrl = moduleURL
	}

	if err := tp.AddService(serviceConfig); err != nil {
		return fmt.Errorf("topology.AddService('%s'): %w", proxy.name, err)
	}

	return nil
}

// ensureServiceManager creates the proxy manager from topology configuration.
// When the service record has a manager handler, that endpoint is used;
// otherwise manager.DefaultProxyManagerEndpoint is used.
func (proxy *Proxy) ensureServiceManager() error {
	tp := proxy.topology()
	serviceConfig, err := tp.Service(proxy.dereference())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", proxy.dereference(), err)
	}

	managerEndpoint := manager.DefaultProxyManagerEndpoint(serviceConfig.Name)
	currentManager, err := serviceConfig.HandlerByCategory(config.ServiceManagerCategory)
	if err == nil {
		handler, ok := currentManager.AsIndependentHandler()
		if ok {
			managerEndpoint = handler.Endpoint
		}
	}

	if proxy.manager != nil && proxy.manager.ServiceName() == serviceConfig.Name {
		proxy.manager.SetHandshakeInterval(proxy.pendingHandshakeInterval)
		proxy.manager.SetHandshakeRequestTimeout(proxy.pendingHandshakeRequestTimeout)
		return nil
	}

	var secretKey string
	if serviceConfig.Parameters != nil {
		if v, ok := serviceConfig.Parameters[ManagerSecretKeyParameter]; ok {
			secretKey, _ = v.(string)
		}
	}

	m, err := manager.NewProxyManager(serviceConfig.Name, managerEndpoint, secretKey)
	if err != nil {
		return fmt.Errorf("manager.NewProxyManager: %w", err)
	}

	proxy.manager = m
	proxy.manager.SetHandshakeInterval(proxy.pendingHandshakeInterval)
	proxy.manager.SetHandshakeRequestTimeout(proxy.pendingHandshakeRequestTimeout)
	if err := proxy.addAllowedManagerClients(serviceConfig); err != nil {
		return fmt.Errorf("addAllowedManagerClients: %w", err)
	}

	proxy.manager.RequireWhitelist()

	return nil
}

// Start starts the proxy and its service manager.
func (proxy *Proxy) Start() error {
	var err error
	var inprocServices int
	var needToStart []config.Service
	var topologySnapshot string
	var serviceLink string
	var tp topology.TopologyInterface
	var npacAnyContextPushed bool

	if err = npac.New().Start(); err != nil {
		err = fmt.Errorf("npac.Start: %w", err)
		goto errOccurred
	}
	if err = zap.Start(); err != nil {
		err = fmt.Errorf("zap.Start: %w", err)
		goto errOccurred
	}
	if err = proxy.TopologyConnection.setupTopologyConnection(); err != nil {
		err = fmt.Errorf("setupTopologyConnection: %w", err)
		goto errOccurred
	}

	topologySnapshot, err = proxy.topology().Snapshot()
	if err != nil {
		err = fmt.Errorf("topology.Snapshot: %w", err)
		goto errOccurred
	}
	if err = proxy.WithHardcodedTopology.addHardcodedServicesToTopology(proxy.topology()); err != nil {
		err = fmt.Errorf("addHardcodedServicesToTopology: %w", err)
		goto errOccurred
	}
	if err = proxy.addDefaultServiceToTopology(); err != nil {
		err = fmt.Errorf("addDefaultServiceToTopology: %w", err)
		goto errOccurred
	}
	if err = proxy.WithHardcodedTopology.addHardcodedHandlersToTopology(proxy.topology()); err != nil {
		err = fmt.Errorf("addHardcodedHandlersToTopology: %w", err)
		goto errOccurred
	}
	if err = proxy.WithHardcodedTopology.addHardcodedHandlerDepsToTopology(proxy.topology()); err != nil {
		err = fmt.Errorf("addHardcodedHandlerDepsToTopology: %w", err)
		goto errOccurred
	}
	if err = proxy.WithHardcodedTopology.addHardcodedEndpointsToTopology(proxy.topology()); err != nil {
		err = fmt.Errorf("addHardcodedEndpointsToTopology: %w", err)
		goto errOccurred
	}
	if err = proxy.WithHardcodedTopology.addHardcodedCommandDepsToTopology(proxy.topology()); err != nil {
		err = fmt.Errorf("addHardcodedCommandDepsToTopology: %w", err)
		goto errOccurred
	}
	if err = proxy.WithHardcodedTopology.addHardcodedServiceParamsToTopology(proxy.topology()); err != nil {
		err = fmt.Errorf("addHardcodedServiceParamsToTopology: %w", err)
		goto errOccurred
	}

	serviceLink, err = proxy.topology().GetLink(proxy.name)
	if err != nil {
		err = fmt.Errorf("topology.GetLink('%s'): %w", proxy.name, err)
		goto errOccurred
	}
	proxy.mushroomURL, err = mushroom.Parse(serviceLink)
	if err != nil {
		err = fmt.Errorf("mushroom.Parse('%s'): %w", serviceLink, err)
		goto errOccurred
	}

	if err = proxy.ensureServiceManager(); err != nil {
		err = fmt.Errorf("ensureServiceManager: %w", err)
		goto errOccurred
	}

	// Managers must have the public keys
	if proxy.manager.PublicKey() == "" {
		err = fmt.Errorf("manager.PublicKey() is empty")
		goto errOccurred
	}

	if err = proxy.allowServiceManager(); err != nil {
		err = fmt.Errorf("allowServiceManager: %w", err)
		goto errOccurred
	}

	if proxy.TopologyConnection.topologyHandler != nil {
		if err = proxy.TopologyConnection.topologyHandler.Start(); err != nil {
			err = fmt.Errorf("topologyHandler.Start(): %w", err)
			goto errOccurred
		}
	}
	if err = proxy.TopologyConnection.ensureTopologyClient(); err != nil {
		err = fmt.Errorf("ensureTopologyClient: %w", err)
		goto errOccurred
	}
	if err = proxy.ProxySetup.Start(serviceLink); err != nil {
		err = fmt.Errorf("proxyHandlers.Start: %w", err)
		goto errOccurred
	}

	proxy.blocker = &sync.WaitGroup{}
	proxy.blocker.Add(1)
	proxy.manager.SetSharedBlocker(&proxy.blocker)

	if err = proxy.manager.Start(); err != nil {
		err = fmt.Errorf("proxy.manager.Start: %w", err)
		goto errOccurred
	}

	if err = proxy.manager.NpacPushAnyContext(proxy.Start); err != nil {
		err = fmt.Errorf("manager.NpacPushAnyContext: %w", err)
		goto errOccurred
	}
	npacAnyContextPushed = true
	defer func() {
		if npacAnyContextPushed && proxy.manager != nil {
			_ = proxy.manager.NpacPopAnyContext(proxy.Start)
		}
	}()

	if err = proxy.syncCommandOutbounds(); err != nil {
		err = fmt.Errorf("syncCommandOutbounds: %w", err)
		goto errOccurred
	}
	if err = proxy.syncHandlerDepOutbounds(); err != nil {
		err = fmt.Errorf("syncHandlerDepOutbounds: %w", err)
		goto errOccurred
	}

	tp = proxy.topology()
	if err = tp.ValidateProtocolOrder(proxy.dereference()); err != nil {
		err = fmt.Errorf("topology.ValidateProtocolOrder: %w", err)
		goto errOccurred
	}
	if err = tp.ValidateInprocServiceManagers(); err != nil {
		err = fmt.Errorf("topology.ValidateInprocServiceManagers: %w", err)
		goto errOccurred
	}
	if inprocServices, err = tp.InprocessDepNumber(proxy.dereference()); err != nil {
		err = fmt.Errorf("topology.InprocessDepNumber: %w", err)
		goto errOccurred
	}

	if inprocServices > 0 {
		needToStart, err = proxy.startInproc()
		if err != nil {
			err = fmt.Errorf("setupInproc: %w", err)
			goto errOccurred
		}
	}
	if err = proxy.cleanupInproc(needToStart); err != nil {
		err = fmt.Errorf("cleanupInproc: %w", err)
		goto errOccurred
	}
	if err = proxy.startIpcServices(); err != nil {
		err = fmt.Errorf("startIpcServices: %w", err)
		goto errOccurred
	}
	if err = proxy.registerOutbounds(); err != nil {
		err = fmt.Errorf("registerOutbounds: %w", err)
		goto errOccurred
	}

	if err = proxy.manager.Handshake(); err != nil {
		err = fmt.Errorf("manager.Handshake: %w", err)
		goto errOccurred
	}

errOccurred:
	if err != nil {
		if topologySnapshot != "" {
			if rollbackErr := proxy.topology().Rollback(topologySnapshot); rollbackErr != nil {
				err = fmt.Errorf("%w: topology.Rollback: %v", err, rollbackErr)
			}
		}
		if topologyCloseErr := proxy.TopologyConnection.closeTopologyClient(); topologyCloseErr != nil {
			err = fmt.Errorf("%w: closeTopologyClient: %w", err, topologyCloseErr)
		}
		if proxy.manager != nil && proxy.manager.Running() {
			closeErr := proxy.manager.StopService(proxy.name)
			if closeErr != nil {
				err = fmt.Errorf("%v: manager.StopService: %w", err, closeErr)
			}
		}
	}

	return err
}

func (proxy *Proxy) allowServiceManager() error {
	tp := proxy.topology()
	serviceConfig, err := tp.Service(proxy.dereference())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", proxy.dereference(), err)
	}
	serviceLink := proxy.mushroomURL.String()

	managerLink, err := mushroom.As(serviceLink, config.ServiceManagerCategory)
	if err != nil {
		return fmt.Errorf("mushroom.As(%q, %q): %w", serviceLink, config.ServiceManagerCategory, err)
	}
	publicKey := proxy.manager.PublicKey()

	if serviceConfig.Parameters == nil {
		serviceConfig.Parameters = datatype.New()
	}
	if existing, _ := serviceConfig.Parameters[manager.ManagerPublicKeyParam].(string); existing != publicKey {
		serviceConfig.Parameters[manager.ManagerPublicKeyParam] = publicKey
		if err := tp.SetService(serviceConfig); err != nil {
			return fmt.Errorf("topology.SetService('%s') store public key: %w", proxy.name, err)
		}
	}

	depServiceURLs := make(map[string]struct{})

	for _, dep := range serviceConfig.HandlerDeps {
		for _, u := range dep.Proxies {
			link, err := tp.GetLink(u)
			if err != nil {
				return fmt.Errorf("topology.GetLink('%s'): %w", u, err)
			}
			depServiceURLs[link] = struct{}{}
		}
		for _, u := range dep.Extensions {
			link, err := tp.GetLink(u)
			if err != nil {
				return fmt.Errorf("topology.GetLink('%s'): %w", u, err)
			}
			depServiceURLs[link] = struct{}{}
		}
	}
	for _, variant := range serviceConfig.Handlers {
		handler, ok := variant.AsIndependentHandler()
		if !ok {
			continue
		}
		for _, dep := range handler.CommandDeps {
			for _, u := range dep.Proxies {
				link, err := tp.GetLink(u)
				if err != nil {
					return fmt.Errorf("topology.GetLink('%s'): %w", u, err)
				}
				depServiceURLs[link] = struct{}{}
			}
			for _, u := range dep.Extensions {
				link, err := tp.GetLink(u)
				if err != nil {
					return fmt.Errorf("topology.GetLink('%s'): %w", u, err)
				}
				depServiceURLs[link] = struct{}{}
			}
		}
	}

	for svcURL := range depServiceURLs {
		mushroomURL, err := mushroom.Parse(svcURL)
		if err != nil {
			return fmt.Errorf("mushroom.Parse('%s'): %w", svcURL, err)
		}
		depService, err := tp.Service(mushroomURL.AsDereference().String())
		if err != nil {
			return fmt.Errorf("topology.Service('%s'): %w", svcURL, err)
		}
		if !mushroom.IsAllowedPublicKeyMatch(&depService, managerLink, managerLink.ResourcePublicKey()) {
			continue
		}
		mushroom.AddAllowedPublicKey(&depService, managerLink, managerLink.ResourcePublicKey())
		if err := tp.SetService(depService); err != nil {
			return fmt.Errorf("topology.SetService('%s'): %w", depService.Name, err)
		}
	}

	return nil
}

func (proxy *Proxy) syncCommandOutbounds() error {
	tp := proxy.topology()
	serviceConfig, err := tp.Service(proxy.dereference())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", proxy.dereference(), err)
	}

	for handlerIndex := range serviceConfig.Handlers {
		handler, _ := serviceConfig.Handlers[handlerIndex].AsIndependentHandler()
		if handler.Category == config.ServiceManagerCategory || len(handler.CommandDeps) == 0 {
			continue
		}

		for depIndex := range handler.CommandDeps {
			dep := &handler.CommandDeps[depIndex]
			for proxyIndex := range dep.Proxies {
				proxyURL := dep.Proxies[proxyIndex]
				var outboundURL string
				if proxyIndex+1 < len(dep.Proxies) {
					proxyMushroomURL, err := mushroom.Parse(dep.Proxies[proxyIndex+1])
					if err != nil {
						return fmt.Errorf("mushroom.Parse(%q): %w", dep.Proxies[proxyIndex+1], err)
					}
					outboundURL, err = tp.GetFacade(proxyMushroomURL.AsDereference().String(), dep.Name)
					if err != nil {
						return fmt.Errorf("GetFacade(%q): %w", proxyMushroomURL.AsDereference().String(), err)
					}
				} else {
					outboundURL = proxy.mushroomURL.New(handler.Category).String()
				}
				if err := proxy.syncCommandProxyOutbound(dep.Name, proxyURL, outboundURL); err != nil {
					return fmt.Errorf("handler %q command %q proxy %q: %w", handler.Category, dep.Name, proxyURL, err)
				}
			}
		}
	}

	return nil
}

func (proxy *Proxy) syncCommandProxyOutbound(command string, proxyHandlerUrl string, outboundURL string) error {
	handler, err := proxy.resolveTopologyHandler(proxyHandlerUrl)
	if err != nil {
		return err
	}
	proxyHandler, ok := handler.AsProxyHandler()
	if !ok {
		return fmt.Errorf("dep %q is not a proxy handler", proxyHandlerUrl)
	}
	proxyHandler, ok = normalizeProxyHandlerOutbounds(proxyHandler).AsProxyHandler()
	if !ok {
		return fmt.Errorf("dep %q is not a proxy handler", proxyHandlerUrl)
	}
	updated := false
	if !containsString(proxyHandler.Routes, command) {
		proxyHandler.Routes = append(proxyHandler.Routes, command)
		updated = true
	}
	updatedOutbound := proxyHandler.SetOutbound(outboundURL)
	updated = updated || updatedOutbound
	var updatedForward bool
	proxyHandler, updatedForward = ensureProxyHandlerForward(proxyHandler, command, outboundURL)
	updated = updated || updatedForward

	if updated {
		proxyMushroomURL, err := mushroom.Parse(proxyHandlerUrl)
		if err != nil {
			return fmt.Errorf("mushroom.Parse(%q): %w", proxyHandlerUrl, err)
		}
		handlerURL := proxyMushroomURL.HandlerLink().AsDereference().String()
		if err := proxy.setTopologyHandler(proxyHandler, handlerURL); err != nil {
			return err
		}
	}
	return nil
}

func (proxy *Proxy) syncHandlerDepOutbounds() error {
	tp := proxy.topology()
	serviceConfig, err := tp.Service(proxy.dereference())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", proxy.dereference(), err)
	}
	if len(serviceConfig.HandlerDeps) == 0 {
		return nil
	}

	for depIndex := range serviceConfig.HandlerDeps {
		dep := &serviceConfig.HandlerDeps[depIndex]
		if len(dep.Proxies) == 0 {
			continue
		}

		handlerVariant, err := serviceConfig.HandlerByCategory(dep.Name)
		if err != nil {
			return fmt.Errorf("handler dep %q: %w", dep.Name, err)
		}
		if _, ok := handlerIndependentForDeps(handlerVariant); !ok {
			return fmt.Errorf("handler dep %q is not a proxy handler", dep.Name)
		}
		routes, err := proxy.handlerDepRoutes(handlerVariant)
		if err != nil {
			return fmt.Errorf("handler dep %q route commands: %w", dep.Name, err)
		}
		if len(routes) == 0 {
			continue
		}

		for proxyIndex := range dep.Proxies {
			proxyURL := dep.Proxies[proxyIndex]
			outbound, commandOutbounds, err := proxy.handlerDepProxyOutboundTargets(handlerVariant, dep.Proxies, proxyIndex, routes)
			if err != nil {
				return fmt.Errorf("handler %q proxy %q outbound: %w", dep.Name, proxyURL, err)
			}
			if err := proxy.syncHandlerDepProxyOutbounds(routes, proxyURL, outbound, commandOutbounds); err != nil {
				return fmt.Errorf("handler %q proxy %q: %w", dep.Name, proxyURL, err)
			}
		}
	}

	return nil
}

func (proxy *Proxy) handlerDepRoutes(handlerVariant config.Handler) ([]string, error) {
	if proxyHandler, ok := handlerVariant.AsProxyHandler(); ok && len(proxyHandler.Routes) > 0 {
		return append([]string(nil), proxyHandler.Routes...), nil
	}
	if ind, ok := handlerVariant.AsIndependentHandler(); ok {
		_ = ind
	}
	return nil, nil
}

func (proxy *Proxy) handlerDepProxyOutboundTargets(handlerConfig config.Handler, proxies []string, proxyIndex int, routes []string) (string, map[string]string, error) {
	tp := proxy.topology()
	if proxyIndex+1 < len(proxies) {
		proxyMushroomURL, err := mushroom.Parse(proxies[proxyIndex+1])
		if err != nil {
			return "", nil, fmt.Errorf("mushroom.Parse(%q): %w", proxies[proxyIndex+1], err)
		}
		outboundURL, err := tp.GetFacade(proxyMushroomURL.AsDereference().String())
		return outboundURL, nil, err
	}

	commandOutbounds := make(map[string]string)
	for _, route := range routes {
		commandDep, ok := commandDepByName(handlerConfig, route)
		if !ok || len(commandDep.Proxies) == 0 {
			continue
		}
		proxyMushroomURL, err := mushroom.Parse(commandDep.Proxies[0])
		if err != nil {
			return "", nil, fmt.Errorf("mushroom.Parse(%q): %w", commandDep.Proxies[0], err)
		}
		outboundURL, err := tp.GetFacade(proxyMushroomURL.AsDereference().String(), route)
		if err != nil {
			return "", nil, fmt.Errorf("command %q first proxy: %w", route, err)
		}
		commandOutbounds[route] = outboundURL
	}

	handler, ok := handlerIndependentForDeps(handlerConfig)
	if !ok {
		return "", nil, fmt.Errorf("handler is not a proxy handler")
	}
	outboundURL := proxy.mushroomURL.New(handler.Category).String()
	return outboundURL, commandOutbounds, nil
}

func (proxy *Proxy) syncHandlerDepProxyOutbounds(routes []string, proxyHandlerUrl string, outboundURL string, commandOutbounds map[string]string) error {
	handler, err := proxy.resolveTopologyHandler(proxyHandlerUrl)
	if err != nil {
		return err
	}
	proxyHandler, ok := handler.AsProxyHandler()
	if !ok {
		return fmt.Errorf("dep %q is not a proxy handler", proxyHandlerUrl)
	}
	proxyHandler, ok = normalizeProxyHandlerOutbounds(proxyHandler).AsProxyHandler()
	if !ok {
		return fmt.Errorf("dep %q is not a proxy handler", proxyHandlerUrl)
	}
	updated := false
	if !stringSlicesEqual(proxyHandler.Routes, routes) {
		proxyHandler.Routes = append([]string(nil), routes...)
		updated = true
	}
	outbounds := append([]string(nil), proxyHandler.Outbounds...)
	if outboundURL != "" {
		outbounds = appendUnique(outbounds, outboundURL)
	}
	for command, commandOutboundURL := range commandOutbounds {
		outbounds = appendUnique(outbounds, commandOutboundURL)
		var updatedForward bool
		proxyHandler, updatedForward = ensureProxyHandlerForward(proxyHandler, command, commandOutboundURL)
		updated = updated || updatedForward
	}
	for _, forwardURL := range proxyHandler.Forward {
		outbounds = appendUnique(outbounds, forwardURL)
	}
	if !stringSlicesEqual(proxyHandler.Outbounds, outbounds) {
		proxyHandler.Outbounds = outbounds
		updated = true
	}
	if updated {
		proxyMushroomURL, err := mushroom.Parse(proxyHandlerUrl)
		if err != nil {
			return fmt.Errorf("mushroom.Parse(%q): %w", proxyHandlerUrl, err)
		}
		handlerURL := proxyMushroomURL.HandlerLink().AsDereference().String()
		if err := proxy.setTopologyHandler(proxyHandler, handlerURL); err != nil {
			return err
		}
	}
	return nil
}

func (proxy *Proxy) startIpcServices() error {
	tp := proxy.topology()
	serviceConfig, err := tp.Service(proxy.dereference())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", proxy.dereference(), err)
	}

	startedRefs := make(map[string]struct{})
	return proxy.startIpcServicesFor(serviceConfig, startedRefs)
}

func (proxy *Proxy) startIpcServicesFor(serviceConfig config.Service, startedRefs map[string]struct{}) error {
	tp := proxy.topology()
	for _, dep := range serviceConfig.HandlerDeps {
		for _, proxyDep := range dep.Proxies {
			link, err := tp.GetLink(proxyDep)
			if err != nil {
				return fmt.Errorf("topology.GetLink('%s'): %w", proxyDep, err)
			}
			if err := proxy.startIpcService(link, startedRefs); err != nil {
				return fmt.Errorf("handler dep %q proxy %q: %w", dep.Name, proxyDep, err)
			}
		}
		for _, extension := range dep.Extensions {
			link, err := tp.GetLink(extension)
			if err != nil {
				return fmt.Errorf("topology.GetLink('%s'): %w", extension, err)
			}
			if err := proxy.startIpcService(link, startedRefs); err != nil {
				return fmt.Errorf("handler dep %q extension %q: %w", dep.Name, extension, err)
			}
		}
	}

	for _, variant := range serviceConfig.Handlers {
		handler, ok := variant.AsIndependentHandler()
		if !ok {
			continue
		}
		for _, dep := range handler.CommandDeps {
			for _, proxyDep := range dep.Proxies {
				link, err := tp.GetLink(proxyDep)
				if err != nil {
					return fmt.Errorf("topology.GetLink('%s'): %w", proxyDep, err)
				}
				if err := proxy.startIpcService(link, startedRefs); err != nil {
					return fmt.Errorf("handler %q command %q proxy %q: %w", handler.Category, dep.Name, proxyDep, err)
				}
			}
			for _, extension := range dep.Extensions {
				link, err := tp.GetLink(extension)
				if err != nil {
					return fmt.Errorf("topology.GetLink('%s'): %w", extension, err)
				}
				if err := proxy.startIpcService(link, startedRefs); err != nil {
					return fmt.Errorf("handler %q command %q extension %q: %w", handler.Category, dep.Name, extension, err)
				}
			}
		}
	}

	return nil
}

func (proxy *Proxy) startIpcService(url string, startedRefs map[string]struct{}) error {
	if url == "" {
		return fmt.Errorf("dep mushroom url is empty")
	}
	mushroomURL, err := mushroom.Parse(url)
	if err != nil {
		return fmt.Errorf("mushroom.Parse('%s'): %w", url, err)
	}

	depService, err := proxy.topology().Service(mushroomURL.AsDereference().String())
	if err != nil {
		return err
	}
	if _, done := startedRefs[depService.Name]; done {
		return nil
	}
	startedRefs[depService.Name] = struct{}{}

	if err := proxy.startIpcServicesFor(depService, startedRefs); err != nil {
		return fmt.Errorf("service %q ipc deps: %w", depService.Name, err)
	}
	if !depService.IsIpc() {
		return nil
	}
	if len(depService.StartCommand) == 0 {
		return fmt.Errorf("service '%s' has no start command given", depService.Name)
	}

	derefURL := mushroomURL.AsDereference().String()
	running, err := proxy.manager.IsServiceRunning(derefURL)
	if err != nil {
		if errors.Is(err, message.ErrAccessDenied) {
			return nil
		}
		return fmt.Errorf("manager.IsServiceRunning('%s'): %w", depService.Name, err)
	}
	if running {
		return nil
	}
	if _, err := proxy.manager.StartService(depService.Name); err != nil {
		return fmt.Errorf("manager.StartService('%s'): %w", depService.Name, err)
	}
	proxy.ipcStarted = markIpcStarted(proxy.ipcStarted, depService.Name)
	running, err = proxy.manager.IsServiceRunning(derefURL, 10)
	if err != nil {
		if errors.Is(err, message.ErrAccessDenied) {
			return nil
		}
		return fmt.Errorf("manager.IsServiceRunning('%s'): %w", depService.Name, err)
	}
	if !running {
		return fmt.Errorf("service %q did not become running after start", depService.Name)
	}
	return nil
}

func (proxy *Proxy) registerOutbounds() error {
	tp := proxy.topology()
	serviceConfig, err := tp.Service(proxy.dereference())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", proxy.dereference(), err)
	}

	autocontext := protocolClient.NewAutocontext()
	if autocontext == nil {
		return fmt.Errorf("failed to create npac autocontext")
	}
	defer func() { _ = autocontext.Close() }()

	registered := make(map[string]struct{})
	registerFacade := func(facadeURL string) error {
		if facadeURL == "" {
			return nil
		}
		if _, done := registered[facadeURL]; done {
			return nil
		}
		endpoint, publicKey, err := proxy.getEndpointAndPublicKey(facadeURL)
		if err != nil {
			return err
		}
		if err := autocontext.RegisterOutbound(endpoint, facadeURL, publicKey); err != nil {
			return fmt.Errorf("npac.RegisterOutbound(%q): %w", facadeURL, err)
		}
		registered[facadeURL] = struct{}{}
		return nil
	}

	registerDepManager := func(facadeURL string) error {
		managerMushroomURL, err := mushroom.As(facadeURL, config.ServiceManagerCategory)
		if err != nil {
			return fmt.Errorf("mushroom.As(%q): %w", facadeURL, err)
		}
		return registerFacade(managerMushroomURL.String())
	}

	for _, dep := range serviceConfig.HandlerDeps {
		for _, proxyDep := range dep.Proxies {
			link, err := tp.GetLink(proxyDep)
			if err != nil {
				return fmt.Errorf("topology.GetLink('%s'): %w", proxyDep, err)
			}
			proxyMushroomURL, err := mushroom.Parse(link)
			if err != nil {
				return fmt.Errorf("mushroom.Parse(%q): %w", link, err)
			}
			facadeURL, err := tp.GetFacade(proxyMushroomURL.AsDereference().String())
			if err != nil {
				return fmt.Errorf("HandlerDeps[name: %q].Proxies[%q]: %w", dep.Name, proxyDep, err)
			}
			if err := registerFacade(facadeURL); err != nil {
				return fmt.Errorf("HandlerDeps[name: %q].Proxies[%q]: %w", dep.Name, proxyDep, err)
			}
			if err := registerDepManager(facadeURL); err != nil {
				return fmt.Errorf("HandlerDeps[name: %q].Proxies[%q] manager: %w", dep.Name, proxyDep, err)
			}
		}
		for _, extension := range dep.Extensions {
			link, err := tp.GetLink(extension)
			if err != nil {
				return fmt.Errorf("topology.GetLink('%s'): %w", extension, err)
			}
			extensionMushroomURL, err := mushroom.Parse(link)
			if err != nil {
				return fmt.Errorf("mushroom.Parse(%q): %w", link, err)
			}
			facadeURL, err := tp.GetFacade(extensionMushroomURL.AsDereference().String())
			if err != nil {
				return fmt.Errorf("HandlerDeps[name: %q].Extensions[%q]: %w", dep.Name, extension, err)
			}
			if err := registerFacade(facadeURL); err != nil {
				return fmt.Errorf("HandlerDeps[name: %q].Extensions[%q]: %w", dep.Name, extension, err)
			}
			if err := registerDepManager(facadeURL); err != nil {
				return fmt.Errorf("HandlerDeps[name: %q].Extensions[%q] manager: %w", dep.Name, extension, err)
			}
		}
	}

	for _, variant := range serviceConfig.Handlers {
		handler, ok := handlerIndependentForDeps(variant)
		if !ok || handler.Category == config.ServiceManagerCategory {
			continue
		}
		for _, dep := range handler.CommandDeps {
			for _, proxyDep := range dep.Proxies {
				link, err := tp.GetLink(proxyDep)
				if err != nil {
					return fmt.Errorf("topology.GetLink('%s'): %w", proxyDep, err)
				}
				proxyMushroomURL, err := mushroom.Parse(link)
				if err != nil {
					return fmt.Errorf("mushroom.Parse(%q): %w", link, err)
				}
				facadeURL, err := tp.GetFacade(proxyMushroomURL.AsDereference().String(), dep.Name)
				if err != nil {
					return fmt.Errorf("GetFacade(%q): %w", proxyMushroomURL.AsDereference().String(), err)
				}
				if err := registerFacade(facadeURL); err != nil {
					return fmt.Errorf("Handlers[category: %q].CommandDeps[name: %q].Proxies[%q]: %w", handler.Category, dep.Name, proxyDep, err)
				}
				if err := registerDepManager(facadeURL); err != nil {
					return fmt.Errorf("Handlers[category: %q].CommandDeps[name: %q].Proxies[%q] manager: %w", handler.Category, dep.Name, proxyDep, err)
				}
			}
			for _, extension := range dep.Extensions {
				link, err := tp.GetLink(extension)
				if err != nil {
					return fmt.Errorf("topology.GetLink('%s'): %w", extension, err)
				}
				extensionMushroomURL, err := mushroom.Parse(link)
				if err != nil {
					return fmt.Errorf("mushroom.Parse(%q): %w", link, err)
				}
				facadeURL, err := tp.GetFacade(extensionMushroomURL.AsDereference().String(), dep.Name)
				if err != nil {
					return fmt.Errorf("Handlers[category: %q].CommandDeps[name: %q].Extensions[%q]: %w", handler.Category, dep.Name, extension, err)
				}
				if err := registerFacade(facadeURL); err != nil {
					return fmt.Errorf("Handlers[category: %q].CommandDeps[name: %q].Extensions[%q]: %w", handler.Category, dep.Name, extension, err)
				}
				if err := registerDepManager(facadeURL); err != nil {
					return fmt.Errorf("Handlers[category: %q].CommandDeps[name: %q].Extensions[%q] manager: %w", handler.Category, dep.Name, extension, err)
				}
			}
		}
	}

	return nil
}

func (proxy *Proxy) getEndpointAndPublicKey(facadeURL string) (message.Endpoint, string, error) {
	handlerConfig, err := proxy.resolveTopologyHandler(facadeURL)
	if err != nil {
		return message.Endpoint{}, "", fmt.Errorf("resolveTopologyHandler(%q): %w", facadeURL, err)
	}
	ind, ok := handlerConfig.AsIndependentHandler()
	if !ok {
		proxyH, ok := handlerConfig.AsProxyHandler()
		if !ok {
			return message.Endpoint{}, "", fmt.Errorf("facade %q is not an independent or proxy handler", facadeURL)
		}
		ind = proxyH.IndependentHandler
	}

	publicKey := ""
	mushroomURL, err := mushroom.Parse(facadeURL)
	if err != nil {
		return message.Endpoint{}, "", fmt.Errorf("mushroom.Parse(%q): %w", facadeURL, err)
	}
	depService, err := proxy.topology().Service(mushroomURL.As(mushroom.SERVICE).AsDereference().String())
	if err == nil && depService.Parameters != nil {
		if pk, ok := depService.Parameters[manager.ManagerPublicKeyParam].(string); ok {
			publicKey = pk
		}
	}

	return ind.Endpoint, publicKey, nil
}

// ensureAiExtension ensures that the ai extension is running and connected.
// If so, it sets the proxy.aiClient to connect to the ai extension.
func (proxy *Proxy) ensureAiExtension(serviceConfig config.Service) error {
	if proxy.aiClient != nil {
		return nil
	}
	aiServiceConfig, hasAiDep := proxy.getAiExtensionFromConfig(serviceConfig)
	if !hasAiDep {
		return fmt.Errorf("ai extension is not linked: call the SetHandlerDeps(service.Dependency{Name: service.ServiceManagerCategory, Extensions: []string{%q}})", AiServiceName)
	}

	running, err := proxy.manager.IsServiceRunning(aiServiceConfig.Name)
	if err != nil {
		return fmt.Errorf("manager.IsServiceRunning(%q): %w", aiServiceConfig.Name, err)
	}
	if !running {
		return fmt.Errorf("ai extension is not running: add ai, _ := service.NewAiService() in your main(), then call ai.Start()")
	}

	handler, err := aiServiceConfig.HandlerByCategory(DefaultHandlerCategory)
	if err != nil {
		return fmt.Errorf("ai handler: %w", err)
	}
	indHandler, ok := handler.AsIndependentHandler()
	if !ok {
		return fmt.Errorf("ai handler is not an independent handler")
	}

	client, err := NewAiClient(indHandler.Endpoint)
	if err != nil {
		return err
	}
	proxy.aiClient = client
	return nil
}

func (proxy *Proxy) getAiExtensionFromConfig(serviceConfig config.Service) (config.Service, bool) {
	for _, dep := range serviceConfig.HandlerDeps {
		if dep.Name != config.ServiceManagerCategory {
			continue
		}
		for _, link := range dep.Extensions {
			service, err := proxy.topology().Service(link)
			if err != nil {
				continue
			}
			if service.Name == AiServiceName {
				return service, true
			}
		}
		return config.Service{}, false
	}
	return config.Service{}, false
}

func (proxy *Proxy) cleanupInproc(needToStart []config.Service) error {
	tp := proxy.topology()
	serviceConfig, err := tp.Service(proxy.dereference())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", proxy.dereference(), err)
	}
	if serviceConfig.ModuleUrl == "" {
		return fmt.Errorf("no mushroom url for service %q", proxy.dereference())
	}

	registered, err := getInprocServices(serviceConfig.ModuleUrl)
	if err != nil {
		return fmt.Errorf("getInprocServices: %w", err)
	}

	wantNames := make(map[string]struct{}, len(needToStart))
	for _, svc := range needToStart {
		wantNames[svc.Name] = struct{}{}
	}

	needToRemove := make([]string, 0)
	for _, name := range registered {
		if name == "" {
			continue
		}
		svc, err := tp.Service(name)
		if err != nil {
			needToRemove = append(needToRemove, name)
			continue
		}
		if _, ok := wantNames[svc.Name]; !ok {
			needToRemove = append(needToRemove, svc.Name)
		}
	}

	if len(needToRemove) == 0 {
		return nil
	}

	inprocTopologyBackup, inprocTopologyFileExisted, err := readInprocTopologyFileContent(serviceConfig.ModuleUrl)
	if err != nil {
		return fmt.Errorf("readInprocTopologyFileContent: %w", err)
	}

	edited, err := RemoveInprocTopologyServices(serviceConfig.ModuleUrl, needToRemove)
	if err != nil {
		return fmt.Errorf("RemoveInprocTopologyServices: %w", err)
	}
	if !edited {
		return nil
	}

	remaining, err := getInprocServices(serviceConfig.ModuleUrl)
	if err != nil {
		return fmt.Errorf("getInprocServices: %w", err)
	}
	if len(remaining) == 0 {
		var failErr error

		topologyRunning, err := proxy.manager.IsServiceRunning(InprocTopologyServiceName)
		if err != nil {
			return fmt.Errorf("manager.IsServiceRunning(%q): %w", InprocTopologyServiceName, err)
		}
		if topologyRunning {
			if err := proxy.manager.StopService(InprocTopologyServiceName); err != nil {
				return fmt.Errorf("manager.StopService(%q): %w", InprocTopologyServiceName, err)
			}
		}

		if failErr = proxy.removeInprocTopologyExtension(&serviceConfig); failErr != nil {
			goto rollbackInprocTeardown
		}

		if failErr = tp.RemoveService(InprocTopologyServiceName); failErr != nil {
			goto rollbackInprocTeardown
		}

		if failErr = DeleteInprocTopologyFile(serviceConfig.ModuleUrl); failErr != nil {
			goto rollbackInprocTeardown
		}

		if _, failErr = RemoveStartInprocTopologyCall(serviceConfig.ModuleUrl); failErr != nil {
			goto rollbackInprocTeardown
		}
		return NeedToRerun("removed %s and inproc-topology wiring; please rebuild and re-run", inprocTopologyFilename)

	rollbackInprocTeardown:
		if err := restoreInprocTopologyFileContent(serviceConfig.ModuleUrl, inprocTopologyBackup, inprocTopologyFileExisted); err != nil {
			return fmt.Errorf("%w: rollback restoreInprocTopologyFileContent: %w", failErr, err)
		}
		return failErr
	}
	return NeedToRerun("reconciled %s; please rebuild and re-run", inprocTopologyFilename)
}

func (proxy *Proxy) startInproc() ([]config.Service, error) {
	tp := proxy.topology()
	// serviceConfig is used to ensure ai extension, or to find the path to the inproc_topology.go
	serviceConfig, err := tp.Service(proxy.dereference())
	if err != nil {
		return nil, fmt.Errorf("topology.Service('%s'): %w", proxy.dereference(), err)
	}
	if serviceConfig.ModuleUrl == "" {
		return nil, fmt.Errorf("no mushroom url for service %q", proxy.dereference())
	}

	needToImport := make([]config.Service, 0)
	needToStart := make([]config.Service, 0)
	services, err := tp.Services()
	if err != nil {
		return nil, fmt.Errorf("topology.Services: %w", err)
	}
	for _, service := range services {
		if service.Name == serviceConfig.Name {
			continue
		}
		if !service.IsInproc() {
			continue
		}
		if service.Name == AiServiceName || service.Name == InprocTopologyServiceName {
			continue
		}
		pkgInfo, err := package_url.New(service.ModuleUrl)
		if err != nil {
			return nil, fmt.Errorf("package_url.New(%s): %w", service.ModuleUrl, err)
		}
		if pkgInfo.IsMain() {
			if err := pkgInfo.EnsureEditable(); err != nil {
				if errors.Is(err, package_url.ErrThirdPartyNotEditable) {
					return nil, fmt.Errorf("%w: fork %q and add a replace directive in go.mod to edit it locally", err, pkgInfo.ImportClause())
				}
				return nil, err
			}
			asLibInfo, exists, err := MainPackageToLibraryPackage(pkgInfo)
			if err != nil {
				return nil, err
			}
			if !exists {
				if err := proxy.ensureAiExtension(serviceConfig); err != nil {
					return nil, err
				}
				if err := MainPackageToLibraryAI(proxy.aiClient, pkgInfo, asLibInfo); err != nil {
					return nil, fmt.Errorf("ai main package to library: %w", err)
				}
			}

			service.ModuleUrl = asLibInfo.String()
			if err := tp.SetService(service); err != nil {
				return nil, fmt.Errorf("topology.SetService(%q): %w", service.Name, err)
			}
			pkgInfo = asLibInfo

			// Find the main module, and update the hardcode module url to the library package url
			if err := SetHardcodedModuleURL(serviceConfig.ModuleUrl, service.Name, asLibInfo); err != nil {
				return nil, fmt.Errorf("SetHardcodedModuleURL(%q): %w: update module-url for %q to %q yourself in the host main package", service.Name, err, service.Name, asLibInfo.String())
			}
		}

		if importErr := IsInprocIncludedInMain(serviceConfig.ModuleUrl, pkgInfo); importErr != nil {
			if errors.Is(importErr, ErrNotImported) {
				needToImport = append(needToImport, service)
				continue
			}
			return nil, fmt.Errorf("IsInprocIncludedInMain(%q): %w", service.Name, importErr)
		}
		needToStart = append(needToStart, service)
	}
	if len(needToStart) == 0 && len(needToImport) == 0 {
		return nil, nil
	}

	if _, err := tp.Service(InprocTopologyServiceName); err != nil {
		if err := tp.AddService(defaultInprocTopologyExtensionServiceConfig()); err != nil {
			return needToStart, fmt.Errorf("topology.AddService(%q): %w", InprocTopologyServiceName, err)
		}
	}
	if err := proxy.addInprocTopologyExtension(&serviceConfig); err != nil {
		return needToStart, err
	}

	if len(needToImport) > 0 {
		if err := UpdateInprocTopology(serviceConfig.ModuleUrl, needToImport); err != nil {
			return needToStart, fmt.Errorf("UpdateInprocTopology: %w", err)
		}
	}

	topologyRunning, err := proxy.manager.IsServiceRunning(InprocTopologyServiceName)
	if err != nil {
		return needToStart, fmt.Errorf("manager.IsServiceRunning(%q): %w", InprocTopologyServiceName, err)
	}

	mainEdited := false
	if !topologyRunning {
		contains, err := HostMainSourceContains(serviceConfig.ModuleUrl, startInprocTopologyCall)
		if err != nil {
			return needToStart, fmt.Errorf("HostMainSourceContains: %w", err)
		}
		if contains {
			return needToStart, fmt.Errorf("%w: did you change %s?", ErrInprocTopologyPresentNotRunning, inprocTopologyFilename)
		}
		mainEdited, err = EnsureStartInprocTopologyCall(serviceConfig.ModuleUrl, serviceConfig.Name)
		if err != nil {
			return needToStart, fmt.Errorf("EnsureStartInprocTopologyCall: %w", err)
		}
	}

	switch {
	case mainEdited && len(needToImport) > 0:
		return needToStart, NeedToRerun("imported inproc services, generated %s, and added startInprocTopology() in %s; please rebuild and re-run", inprocTopologyFilename, serviceConfig.ModuleUrl)
	case mainEdited && len(needToImport) == 0:
		return needToStart, NeedToRerun("all inproc services are valid; added startInprocTopology() in %s; please rebuild and re-run", serviceConfig.ModuleUrl)
	case !mainEdited && len(needToImport) > 0:
		return needToStart, NeedToRerun("imported inproc services into %s / %s; please re-run the code", serviceConfig.ModuleUrl, inprocTopologyFilename)
	default:
		for _, service := range needToStart {
			if _, err := proxy.manager.StartService(service.Name); err != nil {
				return needToStart, fmt.Errorf("manager.StartService(%q): %w", service.Name, err)
			}
			running, err := proxy.manager.IsServiceRunning(service.Name, 10)
			if err != nil {
				return needToStart, fmt.Errorf("manager.IsServiceRunning(%q): %w", service.Name, err)
			}
			if !running {
				return needToStart, fmt.Errorf("inproc service %q is not running", service.Name)
			}
		}
		return needToStart, nil
	}
}

func (proxy *Proxy) removeInprocTopologyExtension(serviceConfig *config.Service) error {
	if serviceConfig == nil {
		return fmt.Errorf("service config is nil")
	}
	tp := proxy.topology()
	updated := false
	for i, dep := range serviceConfig.HandlerDeps {
		if dep.Name != config.ServiceManagerCategory {
			continue
		}
		filtered := make([]string, 0, len(dep.Extensions))
		for _, extension := range dep.Extensions {
			extensionLink, err := tp.GetLink(extension)
			if err != nil {
				return fmt.Errorf("topology.GetLink(%q): %w", extension, err)
			}
			extensionMushroomURL, err := mushroom.Parse(extensionLink)
			if err != nil {
				return fmt.Errorf("mushroom.Parse(%q): %w", extensionLink, err)
			}
			svc, err := tp.Service(extensionMushroomURL.AsDereference().String())
			if err != nil {
				filtered = append(filtered, extension)
				continue
			}
			if svc.Name == InprocTopologyServiceName {
				updated = true
				continue
			}
			filtered = append(filtered, extension)
		}
		if !updated {
			return nil
		}
		serviceConfig.HandlerDeps[i].Extensions = filtered
		if err := tp.SetService(*serviceConfig); err != nil {
			return fmt.Errorf("topology.SetService(%q): %w", serviceConfig.Name, err)
		}
		return nil
	}
	return nil
}

// addInprocTopologyExtension adds the inproc-topology handler dep when missing and saves topology.
func (proxy *Proxy) addInprocTopologyExtension(serviceConfig *config.Service) error {
	if serviceConfig == nil {
		return fmt.Errorf("service config is nil")
	}
	tp := proxy.topology()
	link := inprocTopologyExtensionServiceLink()
	for i, dep := range serviceConfig.HandlerDeps {
		if dep.Name != config.ServiceManagerCategory {
			continue
		}
		for _, extension := range dep.Extensions {
			extensionLink, err := tp.GetLink(extension)
			if err != nil {
				return fmt.Errorf("topology.GetLink(%q): %w", extension, err)
			}
			extensionMushroomURL, err := mushroom.Parse(extensionLink)
			if err != nil {
				return fmt.Errorf("mushroom.Parse(%q): %w", extensionLink, err)
			}
			svc, err := tp.Service(extensionMushroomURL.AsDereference().String())
			if err != nil {
				return fmt.Errorf("topology.Service(%q): %w", extension, err)
			}
			if svc.Name == InprocTopologyServiceName {
				return nil
			}
		}
		serviceConfig.HandlerDeps[i].Extensions = append(dep.Extensions, link)
		if err := tp.SetService(*serviceConfig); err != nil {
			return fmt.Errorf("topology.SetService(%q): %w", serviceConfig.Name, err)
		}
		return nil
	}

	serviceConfig.HandlerDeps = append(serviceConfig.HandlerDeps, config.DepService{
		Name:       config.ServiceManagerCategory,
		Extensions: []string{link},
	})
	if err := tp.SetService(*serviceConfig); err != nil {
		return fmt.Errorf("topology.SetService(%q): %w", serviceConfig.Name, err)
	}
	return nil
}

func (proxy *Proxy) addAllowedManagerClients(serviceConfig config.Service) error {
	entryMap := mushroom.AllowedKeyValues(&serviceConfig, config.ServiceManagerCategory)
	if entryMap == nil {
		return nil
	}

	for url, pubKeyVal := range entryMap {
		pubKey, ok := pubKeyVal.(string)
		if !ok || pubKey == "" {
			continue
		}
		mushroomURL, err := mushroom.Parse(url)
		if err != nil {
			return fmt.Errorf("entryMap.mushroom.Parse('%s'): %w", url, err)
		}
		managerHandlerURL := proxy.mushroomURL.New(config.ServiceManagerCategory)
		zap.AuthCurveAdd(managerHandlerURL.String(), pubKey, mushroomURL.As(mushroom.HANDLER))
	}

	return nil
}

func (proxy *Proxy) Stop() error {
	if proxy.manager != nil && !proxy.manager.Running() {
		return nil
	}

	var stopErr error
	if proxy.manager != nil {
		if err := proxy.manager.StopService(proxy.name); err != nil {
			stopErr = joinStopErrors(stopErr, fmt.Errorf("manager.StopService: %w", err))
		}
	}
	if err := proxy.TopologyConnection.closeTopologyClient(); err != nil {
		stopErr = joinStopErrors(stopErr, fmt.Errorf("topology connection closeTopologyClient: %w", err))
	}
	releaseBlocker(proxy.blocker)
	return stopErr
}

func (proxy *Proxy) Wait() {
	waitForShutdown(proxy.blocker, proxy.Stop)
}
