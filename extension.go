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

// Extension keeps all necessary parameters of the ext service.
type Extension struct {
	*handlers.Setup
	*WithHardcodedTopology
	*TopologyConnection
	rawMushroomURL                 string
	mushroomURL                    mushroom.TopologyURL
	blocker                        *sync.WaitGroup
	manager                        *manager.Manager // manage this service from other parts
	logger                         *log.Logger
	ipcStarted                     map[string]struct{}
	pendingHandshakeInterval       time.Duration
	pendingHandshakeRequestTimeout time.Duration
}

// Follows pkg:golang/github.com/noPerfection/service?object=Service&root=no_perfection.go
func (extension *Extension) isService() {}

func (extension *Extension) AsIndependent() (*Independent, bool) {
	return nil, false
}

func (extension *Extension) AsProxy() (*Proxy, bool) {
	return nil, false
}

func (extension *Extension) AsExtension() (*Extension, bool) {
	if extension == nil {
		return nil, false
	}
	return extension, true
}

// SetHandshakeInterval sets how often this extension's background handshake runs.
// A given interval must be between 50ms and 5 minutes.
func (extension *Extension) SetHandshakeInterval(interval time.Duration) {
	extension.pendingHandshakeInterval = interval
}

// SetHandshakeRequestTimeout sets the per-request timeout for handshake RPCs to dependency managers.
// Zero clears the override (protocol-based default applies).
func (extension *Extension) SetHandshakeRequestTimeout(timeout time.Duration) {
	extension.pendingHandshakeRequestTimeout = timeout
}

// NewExt returns an extension service instance.
//
// Optional parameter:
//
//  1. rawMushroomURL — service identity in the configuration. A plain symbol is treated as the
//     service name at the root of the topology (e.g. "main" → services[name:main]). Full
//     mushroom paths are accepted but not validated yet.
//
// Use SetTopologyParams before Start to configure the topology JSON path.
//
//	// Root service "main".
//	app, err := NewExt("main")
func NewExt(params ...any) (*Extension, error) {
	mushroomURL := DefaultName

	if len(params) > 1 {
		return nil, fmt.Errorf("too many arguments, expected at most one service name")
	}

	if len(params) > 0 && params[0] != nil {
		mushroomUrlArg, ok := params[0].(string)
		if !ok {
			return nil, fmt.Errorf("name argument must be string")
		}
		if len(mushroomUrlArg) > 0 {
			mushroomURL = mushroomUrlArg
		}
	}

	ext := &Extension{
		Setup:                          handlers.NewSetup(),
		WithHardcodedTopology:          NewHardcodedTopologies(mushroomURL),
		TopologyConnection:             newTopologyConnection(),
		rawMushroomURL:                 mushroomURL,
		logger:                         nil,
		pendingHandshakeInterval:       -1,
		pendingHandshakeRequestTimeout: -1,
	}

	return ext, nil
}

// EnableLogger toggles the optional service logger.
func (ext *Extension) EnableLogger(enable bool) error {
	if !enable {
		if err := ext.Setup.SetLogger(nil); err != nil {
			return fmt.Errorf("handlers.SetLogger: %w", err)
		}
		if ext.manager != nil {
			if err := ext.manager.SetLogger(nil); err != nil {
				return fmt.Errorf("manager.SetLogger: %w", err)
			}
		}
		ext.logger = nil
		return nil
	}

	logger, err := log.New(ext.rawMushroomURL, true)
	if err != nil {
		return fmt.Errorf("log.New(%s): %w", ext.rawMushroomURL, err)
	}
	if err := ext.Setup.SetLogger(logger); err != nil {
		return fmt.Errorf("handlers.SetLogger: %w", err)
	}

	if ext.manager != nil {
		if err := ext.manager.SetLogger(logger); err != nil {
			return fmt.Errorf("manager.SetLogger: %w", err)
		}
	}

	ext.logger = logger
	return nil
}

// addDefaultServiceToTopology adds the default service config
// if no config was given for this service.
func (ext *Extension) addDefaultServiceToTopology() error {
	tp := ext.topology()
	serviceConfig, err := tp.Service(ext.mushroomURL.AsDereference().String())
	if err == nil {
		return nil
	}

	serviceConfig = config.Service{
		Type:     config.ExtensionType,
		Name:     ext.rawMushroomURL,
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
		return fmt.Errorf("topology.AddService('%s'): %w", ext.mushroomURL, err)
	}

	return nil
}

// addDefaultHandlerToTopology adds the default handler when no handlers exist.
// Unless there are handlers set by you or others
func (ext *Extension) addDefaultHandlerToTopology() error {
	tp := ext.topology()
	serviceConfig, err := tp.Service(ext.mushroomURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", ext.mushroomURL, err)
	}
	if len(serviceConfig.Handlers) > 0 {
		return nil
	}

	_, err = serviceConfig.HandlerByCategory(handlers.DefaultHandlerCategory)
	// No error indicates the default handler already exists
	if err == nil {
		return nil
	}

	defaultHandler := config.ExtensionHandler{
		IndependentHandler: config.IndependentHandler{
			Category: handlers.DefaultHandlerCategory,
			Endpoint: handlers.DefaultHandlerEndpoint,
			Type:     config.ReplierType,
		},
	}
	serviceConfig.Handlers = []config.Handler{defaultHandler}
	if err := tp.SetService(serviceConfig); err != nil {
		return fmt.Errorf("topology.SetService('%s'): %w", ext.mushroomURL, err)
	}

	return nil
}

// ensureServiceManager creates the service manager from topology configuration.
// When the service record has a manager handler, that endpoint is used;
// otherwise manager.DefaultExtensionManagerEndpoint is used.
func (ext *Extension) ensureServiceManager() error {
	tp := ext.topology()
	serviceConfig, err := tp.Service(ext.mushroomURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", ext.mushroomURL, err)
	}

	managerEndpoint := manager.DefaultExtensionManagerEndpoint(ext.mushroomURL.AsDereference().String())
	currentManager, err := serviceConfig.HandlerByCategory(config.ServiceManagerCategory)
	if err == nil {
		handler := currentManager.(config.IndependentHandler)
		managerEndpoint = handler.Endpoint
	}

	var secretKey string
	if serviceConfig.Parameters != nil {
		if v, ok := serviceConfig.Parameters[ManagerSecretKeyParameter]; ok {
			secretKey, _ = v.(string)
		}
	}

	m, err := manager.New(ext.mushroomURL, managerEndpoint, secretKey)
	if err != nil {
		return fmt.Errorf("manager.New: %w", err)
	}
	ext.manager = m
	if err := ext.manager.SetLogger(ext.logger); err != nil {
		return fmt.Errorf("manager.SetLogger: %w", err)
	}
	ext.manager.SetHandshakeInterval(ext.pendingHandshakeInterval)
	ext.manager.SetHandshakeRequestTimeout(ext.pendingHandshakeRequestTimeout)

	if err := ext.addAllowedManagerClients(serviceConfig); err != nil {
		return fmt.Errorf("addAllowedManagerClients: %w", err)
	}

	ext.manager.RequireWhitelist()

	return nil
}

// addTopologyHandlersToHandlers adds the handlers to the handlers list.
// Except for the Service Manager category, any handler defined in the topology is
// registered in the handlers package for launching them.
func (ext *Extension) addTopologyHandlersToHandlers() error {
	tp := ext.topology()
	serviceConfig, err := tp.Service(ext.mushroomURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", ext.mushroomURL, err)
	}

	for _, configuredVariant := range serviceConfig.Handlers {
		configured, ok := configuredVariant.AsIndependentHandler()
		if !ok {
			continue
		}
		if configured.Category == config.ServiceManagerCategory {
			continue
		}

		handler, err := newHandler(configured.Type)
		if err != nil {
			return fmt.Errorf("newTopologyHandler('%s'): %w", configured.Category, err)
		}
		handler.SetEndpoint(configured.Endpoint)
		if err := ext.Setup.SetHandler(configured.Category, handler); err != nil {
			return fmt.Errorf("handlers.SetHandler('%s'): %w", configured.Category, err)
		}
	}

	return nil
}

// Start the service.
//
// Requires at least one handler.
func (ext *Extension) Start() error {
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
	if err = ext.TopologyConnection.setupTopologyConnection(); err != nil {
		err = fmt.Errorf("setupTopologyConnection: %w", err)
		goto errOccurred
	}
	serviceLink, err = ext.topology().GetLink(ext.rawMushroomURL)
	if err != nil {
		err = fmt.Errorf("topology.GetLink('%s'): %w", ext.rawMushroomURL, err)
		goto errOccurred
	} else {
		ext.mushroomURL, err = mushroom.Parse(serviceLink)
		if err != nil {
			err = fmt.Errorf("mushroom.Parse('%s'): %w", serviceLink, err)
			goto errOccurred
		}
	}

	topologySnapshot, err = ext.topology().Snapshot()
	if err != nil {
		err = fmt.Errorf("topology.Snapshot: %w", err)
		goto errOccurred
	}
	if err = ext.WithHardcodedTopology.addHardcodedServicesToTopology(ext.topology()); err != nil {
		err = fmt.Errorf("addHardcodedServicesToTopology: %w", err)
		goto errOccurred
	}
	if err = ext.addDefaultServiceToTopology(); err != nil {
		err = fmt.Errorf("addDefaultServiceToTopology: %w", err)
		goto errOccurred
	}
	if err = ext.WithHardcodedTopology.addHardcodedHandlersToTopology(ext.topology()); err != nil {
		err = fmt.Errorf("addHardcodedHandlersToTopology: %w", err)
		goto errOccurred
	}
	if err = ext.addDefaultHandlerToTopology(); err != nil {
		err = fmt.Errorf("addDefaultHandlerToTopology: %w", err)
		goto errOccurred
	}

	if err = ext.WithHardcodedTopology.addHardcodedHandlerDepsToTopology(ext.topology()); err != nil {
		err = fmt.Errorf("addHardcodedHandlerDepsToTopology: %w", err)
		goto errOccurred
	}
	if err = ext.WithHardcodedTopology.addHardcodedServiceParamsToTopology(ext.topology()); err != nil {
		err = fmt.Errorf("addHardcodedServiceParamsToTopology: %w", err)
		goto errOccurred
	}
	if err = ext.WithHardcodedTopology.addHardcodedEndpointsToTopology(ext.topology()); err != nil {
		err = fmt.Errorf("addHardcodedEndpointsToTopology: %w", err)
		goto errOccurred
	}

	if err = ext.ensureServiceManager(); err != nil {
		err = fmt.Errorf("ensureServiceManager: %w", err)
		goto errOccurred
	}

	if err = ext.WithHardcodedTopology.addHardcodedCommandDepsToTopology(ext.topology()); err != nil {
		err = fmt.Errorf("addHardcodedCommandDepsToTopology: %w", err)
		goto errOccurred
	}

	if err = ext.addTopologyHandlersToHandlers(); err != nil {
		err = fmt.Errorf("addTopologyHandlers: %w", err)
		goto errOccurred
	}

	tp = ext.topology()
	if err = tp.ValidateProtocolOrder(ext.mushroomURL.AsDereference().String()); err != nil {
		err = fmt.Errorf("topology.ValidateProtocolOrder: %w", err)
		goto errOccurred
	}
	if err = tp.ValidateInprocServiceManagers(); err != nil {
		err = fmt.Errorf("topology.ValidateInprocServiceManagers: %w", err)
		goto errOccurred
	}
	if inprocServices, err = tp.InprocessDepNumber(ext.mushroomURL.AsDereference().String()); err != nil {
		err = fmt.Errorf("topology.InprocessDepNumber: %w", err)
		goto errOccurred
	}

	// Managers must have the public keys
	if ext.manager.PublicKey() == "" {
		err = fmt.Errorf("manager.PublicKey() is empty")
		goto errOccurred
	}

	if err = ext.allowServiceManager(); err != nil {
		err = fmt.Errorf("allowServiceManager: %w", err)
		goto errOccurred
	}

	if ext.TopologyConnection.topologyHandler != nil {
		if err = ext.TopologyConnection.topologyHandler.Start(); err != nil {
			err = fmt.Errorf("topologyHandler.Start(): %w", err)
			goto errOccurred
		}
	}
	if err = ext.TopologyConnection.ensureTopologyClient(); err != nil {
		err = fmt.Errorf("ensureTopologyClient: %w", err)
		goto errOccurred
	}
	if err = ext.Setup.Start(ext.mushroomURL); err != nil {
		err = fmt.Errorf("Setup.Start: %w", err)
		goto errOccurred
	}

	ext.blocker = &sync.WaitGroup{}
	ext.blocker.Add(1)

	ext.manager.SetSharedBlocker(&ext.blocker)
	if err = ext.manager.Start(); err != nil {
		err = fmt.Errorf("service.manager.Start: %w", err)
		goto errOccurred
	}

	// Now you can start AI extension.
	if err = ext.manager.NpacPushAnyContext(ext.Start); err != nil {
		err = fmt.Errorf("manager.NpacPushAnyContext: %w", err)
		goto errOccurred
	}
	npacAnyContextPushed = true
	defer func() {
		if npacAnyContextPushed && ext.manager != nil {
			_ = ext.manager.NpacPopAnyContext(ext.Start)
		}
	}()

	if err = ext.syncCommandOutbounds(); err != nil {
		err = fmt.Errorf("syncCommandOutbounds: %w", err)
		goto errOccurred
	}
	if err = ext.syncHandlerDepOutbounds(); err != nil {
		err = fmt.Errorf("syncHandlerDepOutbounds: %w", err)
		goto errOccurred
	}
	if inprocServices > 0 {
		needToStart, err = ext.startInproc()
		if err != nil {
			err = fmt.Errorf("setupInproc: %w", err)
			goto errOccurred
		}
	}
	if err = ext.cleanupInproc(needToStart); err != nil {
		err = fmt.Errorf("cleanupInproc: %w", err)
		goto errOccurred
	}
	if err = ext.startIpcServices(); err != nil {
		err = fmt.Errorf("startIpcServices: %w", err)
		goto errOccurred
	}
	if err = ext.registerOutbounds(); err != nil {
		err = fmt.Errorf("registerOutbounds: %w", err)
		goto errOccurred
	}
	if err = ext.manager.Handshake(); err != nil {
		err = fmt.Errorf("manager.Handshake: %w", err)
		goto errOccurred
	}

errOccurred:
	if err != nil {
		if topologySnapshot != "" {
			if rollbackErr := ext.topology().Rollback(topologySnapshot); rollbackErr != nil {
				err = fmt.Errorf("%w: topology.Rollback: %v", err, rollbackErr)
			}
		}
		if topologyCloseErr := ext.TopologyConnection.closeTopologyClient(); topologyCloseErr != nil {
			err = fmt.Errorf("%w: closeTopologyClient: %w", err, topologyCloseErr)
		}
		if ext.manager != nil && ext.manager.Running() {
			closeErr := ext.manager.StopService(ext.mushroomURL.AsDereference().String())
			if closeErr != nil {
				err = fmt.Errorf("%v: manager.StopService: %w", err, closeErr)
			}
		}
	}

	return err
}

func (ext *Extension) syncHandlerDepOutbounds() error {
	tp := ext.topology()
	serviceConfig, err := tp.Service(ext.mushroomURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", ext.mushroomURL, err)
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
		handler, ok := handlerVariant.AsIndependentHandler()
		if !ok {
			return fmt.Errorf("handler dep %q is not an ext handler", dep.Name)
		}
		routes, err := ext.Setup.RouteCommands(dep.Name)
		if err != nil {
			return fmt.Errorf("handler dep %q route commands: %w", dep.Name, err)
		}
		if len(routes) == 0 {
			continue
		}

		for proxyIndex := range dep.Proxies {
			proxyURL := dep.Proxies[proxyIndex]
			outbound, commandOutbounds, err := ext.handlerDepProxyOutboundTargets(handler, dep.Proxies, proxyIndex, routes)
			if err != nil {
				return fmt.Errorf("handler %q proxy %q outbound: %w", dep.Name, proxyURL, err)
			}
			if err := ext.syncHandlerDepProxyOutbounds(routes, proxyURL, outbound, commandOutbounds); err != nil {
				return fmt.Errorf("handler %q proxy %q: %w", dep.Name, proxyURL, err)
			}
		}
	}

	return nil
}

// startIpcServices starts IPC services this service depends on.
func (ext *Extension) startIpcServices() error {
	tp := ext.topology()
	serviceConfig, err := tp.Service(ext.mushroomURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", ext.mushroomURL, err)
	}

	startedRefs := make(map[string]struct{})
	return ext.startIpcServicesFor(serviceConfig, startedRefs)
}

func (ext *Extension) startIpcServicesFor(serviceConfig config.Service, startedRefs map[string]struct{}) error {
	tp := ext.topology()
	for _, dep := range serviceConfig.HandlerDeps {
		for _, proxy := range dep.Proxies {
			link, err := tp.GetLink(proxy)
			if err != nil {
				return fmt.Errorf("topology.GetLink('%s'): %w", proxy, err)
			}
			if err := ext.startIpcService(link, startedRefs); err != nil {
				return fmt.Errorf("handler dep %q proxy %q: %w", dep.Name, proxy, err)
			}
		}
		for _, extension := range dep.Extensions {
			link, err := tp.GetLink(extension)
			if err != nil {
				return fmt.Errorf("topology.GetLink('%s'): %w", extension, err)
			}
			if err := ext.startIpcService(link, startedRefs); err != nil {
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
			for _, proxy := range dep.Proxies {
				link, err := tp.GetLink(proxy)
				if err != nil {
					return fmt.Errorf("topology.GetLink('%s'): %w", proxy, err)
				}
				if err := ext.startIpcService(link, startedRefs); err != nil {
					return fmt.Errorf("handler %q command %q proxy %q: %w", handler.Category, dep.Name, proxy, err)
				}
			}
			for _, extension := range dep.Extensions {
				link, err := tp.GetLink(extension)
				if err != nil {
					return fmt.Errorf("topology.GetLink('%s'): %w", extension, err)
				}
				if err := ext.startIpcService(link, startedRefs); err != nil {
					return fmt.Errorf("handler %q command %q extension %q: %w", handler.Category, dep.Name, extension, err)
				}
			}
		}
	}

	return nil
}

func (ext *Extension) startIpcService(url string, startedRefs map[string]struct{}) error {
	if url == "" {
		return fmt.Errorf("dep mushroom url is empty")
	}
	mushroomURL, err := mushroom.Parse(url)
	if err != nil {
		return fmt.Errorf("mushroom.Parse('%s'): %w", url, err)
	}

	depService, err := ext.topology().Service(mushroomURL.AsDereference().String())
	if err != nil {
		return err
	}
	if _, done := startedRefs[depService.Name]; done {
		return nil
	}
	startedRefs[depService.Name] = struct{}{}

	if err := ext.startIpcServicesFor(depService, startedRefs); err != nil {
		return fmt.Errorf("service %q ipc deps: %w", depService.Name, err)
	}
	if !depService.IsIpc() {
		return nil
	}
	if len(depService.StartCommand) == 0 {
		return fmt.Errorf("service '%s' has no start command given", depService.Name)
	}

	derefURL := mushroomURL.AsDereference().String()
	running, err := ext.manager.IsServiceRunning(derefURL)
	if err != nil {
		if errors.Is(err, message.ErrAccessDenied) {
			return nil
		}
		return fmt.Errorf("manager.IsServiceRunning('%s'): %w", depService.Name, err)
	}
	if running {
		return nil
	}
	if _, err := ext.manager.StartService(depService.Name); err != nil {
		return fmt.Errorf("manager.StartService('%s'): %w", depService.Name, err)
	}
	ext.ipcStarted = markIpcStarted(ext.ipcStarted, depService.Name)
	running, err = ext.manager.IsServiceRunning(derefURL, 10)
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

func (ext *Extension) allowServiceManager() error {
	tp := ext.topology()
	serviceConfig, err := tp.Service(ext.mushroomURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", ext.mushroomURL, err)
	}

	managerLink := ext.mushroomURL.New(config.ServiceManagerCategory)
	publicKey := ext.manager.PublicKey()

	if serviceConfig.Parameters == nil {
		serviceConfig.Parameters = datatype.New()
	}
	if existing, _ := serviceConfig.Parameters[manager.ManagerPublicKeyParam].(string); existing != publicKey {
		serviceConfig.Parameters[manager.ManagerPublicKeyParam] = publicKey
		if err := tp.SetService(serviceConfig); err != nil {
			return fmt.Errorf("topology.SetService('%s') store public key: %w", ext.mushroomURL, err)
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
		svcMushroomURL, err := mushroom.Parse(svcURL)
		if err != nil {
			return fmt.Errorf("mushroom.Parse('%s'): %w", svcURL, err)
		}
		depService, err := tp.Service(svcMushroomURL.AsDereference().String())
		if err != nil {
			return fmt.Errorf("topology.Service('%s'): %w", svcURL, err)
		}
		if !mushroom.IsAllowedPublicKeyMatch(&depService, managerLink, ext.mushroomURL.ResourcePublicKey()) {
			continue
		}
		mushroom.AddAllowedPublicKey(&depService, managerLink, ext.mushroomURL.ResourcePublicKey())
		if err := tp.SetService(depService); err != nil {
			return fmt.Errorf("topology.SetService('%s'): %w", depService.Name, err)
		}
	}

	return nil
}

func (ext *Extension) addAllowedManagerClients(serviceConfig config.Service) error {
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
		zap.AuthCurveAdd(ext.mushroomURL.As(mushroom.HANDLER).String(), pubKey, mushroomURL.As(mushroom.HANDLER))
	}

	return nil
}

func handlerIndependentForDeps(h config.Handler) (config.IndependentHandler, bool) {
	if ind, ok := h.AsIndependentHandler(); ok {
		return ind, true
	}
	extH, ok := h.AsExtensionHandler()
	if !ok {
		return config.IndependentHandler{}, false
	}
	return extH.IndependentHandler, true
}

// registerOutbounds registers every handler-dep, command-dep, and service-manager facade with npac
// so nested handler calls can resolve outbound CURVE keys and control endpoints.
func (ext *Extension) registerOutbounds() error {
	tp := ext.topology()
	serviceRef := ext.mushroomURL.AsDereference().String()
	serviceConfig, err := tp.Service(serviceRef)
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", serviceRef, err)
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
		endpoint, publicKey, err := ext.getEndpointAndPublicKey(facadeURL)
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
		for _, proxy := range dep.Proxies {
			link, err := tp.GetLink(proxy)
			if err != nil {
				return fmt.Errorf("topology.GetLink('%s'): %w", proxy, err)
			}
			proxyMushroomURL, err := mushroom.Parse(link)
			if err != nil {
				return fmt.Errorf("mushroom.Parse(%q): %w", link, err)
			}
			facadeURL, err := tp.GetFacade(proxyMushroomURL.AsDereference().String())
			if err != nil {
				return fmt.Errorf("HandlerDeps[name: %q].Proxies[%q]: %w", dep.Name, proxy, err)
			}
			if err := registerFacade(facadeURL); err != nil {
				return fmt.Errorf("HandlerDeps[name: %q].Proxies[%q]: %w", dep.Name, proxy, err)
			}
			if err := registerDepManager(facadeURL); err != nil {
				return fmt.Errorf("HandlerDeps[name: %q].Proxies[%q] manager: %w", dep.Name, proxy, err)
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
			for _, proxy := range dep.Proxies {
				link, err := tp.GetLink(proxy)
				if err != nil {
					return fmt.Errorf("topology.GetLink('%s'): %w", proxy, err)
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
					return fmt.Errorf("Handlers[category: %q].CommandDeps[name: %q].Proxies[%q]: %w", handler.Category, dep.Name, proxy, err)
				}
				if err := registerDepManager(facadeURL); err != nil {
					return fmt.Errorf("Handlers[category: %q].CommandDeps[name: %q].Proxies[%q] manager: %w", handler.Category, dep.Name, proxy, err)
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

func (ext *Extension) getEndpointAndPublicKey(facadeURL string) (message.Endpoint, string, error) {
	handlerConfig, err := ext.resolveTopologyHandler(facadeURL)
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
	depService, err := ext.topology().Service(mushroomURL.As(mushroom.SERVICE).AsDereference().String())
	if err == nil && depService.Parameters != nil {
		if pk, ok := depService.Parameters[manager.ManagerPublicKeyParam].(string); ok {
			publicKey = pk
		}
	}

	return ind.Endpoint, publicKey, nil
}

// For every proxy in a command’s chain, figure out who it forwards to,
// write that into the proxy’s config, save it, and tell the running proxy to reload.
func (ext *Extension) syncCommandOutbounds() error {
	tp := ext.topology()
	serviceConfig, err := tp.Service(ext.mushroomURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", ext.mushroomURL, err)
	}

	for handlerIndex := range serviceConfig.Handlers {
		handler, ok := handlerIndependentForDeps(serviceConfig.Handlers[handlerIndex])
		if !ok || handler.Category == config.ServiceManagerCategory || len(handler.CommandDeps) == 0 {
			continue
		}

		for depIndex := range handler.CommandDeps {
			dep := &handler.CommandDeps[depIndex]
			for proxyIndex := range dep.Proxies {
				proxyURL := dep.Proxies[proxyIndex]
				var outboundURL string
				var err error
				if proxyIndex+1 < len(dep.Proxies) {
					proxyMushroomURL, err := mushroom.Parse(dep.Proxies[proxyIndex+1])
					if err != nil {
						return fmt.Errorf("mushroom.Parse('%s'): %w", dep.Proxies[proxyIndex+1], err)
					}
					outboundURL, err = tp.GetFacade(proxyMushroomURL.AsDereference().String(), dep.Name)
				} else {
					outboundURL = ext.mushroomURL.New(handler.Category).String()
				}
				if err != nil {
					return err
				}
				if err := ext.syncCommandProxyOutbound(dep.Name, proxyURL, outboundURL); err != nil {
					return fmt.Errorf("handler %q command %q proxy %q: %w", handler.Category, dep.Name, proxyURL, err)
				}
			}
		}
	}

	return nil
}

// For a handler depenency get the outbound:
// 1) If there are another handler dependency, get that service facade
// 2) If there are routes that matches the command deps, then get that outbound as secondary outbounds
// 3) If no deps then get the service itself
func (ext *Extension) handlerDepProxyOutboundTargets(handlerConfig config.Handler, proxies []string, proxyIndex int, routes []string) (string, map[string]string, error) {
	tp := ext.topology()
	if proxyIndex+1 < len(proxies) {
		proxyMushroomURL, err := mushroom.Parse(proxies[proxyIndex+1])
		if err != nil {
			return "", nil, fmt.Errorf("mushroom.Parse('%s'): %w", proxies[proxyIndex+1], err)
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
			return "", nil, fmt.Errorf("mushroom.Parse('%s'): %w", commandDep.Proxies[0], err)
		}
		outboundURL, err := tp.GetFacade(proxyMushroomURL.AsDereference().String(), route)
		if err != nil {
			return "", nil, fmt.Errorf("command %q first proxy: %w", route, err)
		}
		commandOutbounds[route] = outboundURL
	}

	handler, ok := handlerIndependentForDeps(handlerConfig)
	if !ok {
		return "", nil, fmt.Errorf("handler is not an ext handler")
	}
	outboundURL := ext.mushroomURL.New(handler.Category).String()
	return outboundURL, commandOutbounds, nil
}

func (ext *Extension) syncHandlerDepProxyOutbounds(routes []string, proxyHandlerUrl string, outboundURL string, commandOutbounds map[string]string) error {
	proxyMushroomURL, err := mushroom.Parse(proxyHandlerUrl)
	if err != nil {
		return fmt.Errorf("mushroom.Parse('%s'): %w", proxyHandlerUrl, err)
	}
	handler, err := ext.topology().Handler(proxyMushroomURL.AsDereference().String())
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
		if err := ext.setTopologyHandler(proxyHandler, proxyHandlerUrl); err != nil {
			return err
		}
	}
	return nil
}

func (ext *Extension) setTopologyHandler(handler config.Handler, mushroomURL string) error {
	tp := ext.topology()
	proxyMushroomURL, err := mushroom.Parse(mushroomURL)
	if err != nil {
		return fmt.Errorf("mushroom.Parse('%s'): %w", mushroomURL, err)
	}
	handlerURL := proxyMushroomURL.HandlerLink().AsDereference().String()
	if err := tp.SetHandler(handler, handlerURL); err != nil {
		return fmt.Errorf("topology.SetHandler(%q): %w", handlerURL, err)
	}
	return nil
}

func (ext *Extension) syncCommandProxyOutbound(command string, proxyHandlerUrl string, outboundURL string) error {
	handler, err := ext.resolveTopologyHandler(proxyHandlerUrl)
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
		if err := ext.setTopologyHandler(proxyHandler, proxyHandlerUrl); err != nil {
			return err
		}
	}
	return nil
}

func (ext *Extension) cleanupInproc(needToStart []config.Service) error {
	tp := ext.topology()
	serviceConfig, err := tp.Service(ext.mushroomURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", ext.mushroomURL.AsDereference().String(), err)
	}
	if serviceConfig.ModuleUrl == "" {
		return fmt.Errorf("no mushroom url for service %q", ext.mushroomURL.AsDereference().String())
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

		topologyRunning, err := ext.manager.IsServiceRunning(InprocTopologyServiceName)
		if err != nil {
			return fmt.Errorf("manager.IsServiceRunning(%q): %w", InprocTopologyServiceName, err)
		}
		if topologyRunning {
			if err := ext.manager.StopService(InprocTopologyServiceName); err != nil {
				return fmt.Errorf("manager.StopService(%q): %w", InprocTopologyServiceName, err)
			}
		}

		if failErr = ext.removeInprocTopologyExtension(&serviceConfig); failErr != nil {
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

func (ext *Extension) startInproc() ([]config.Service, error) {
	tp := ext.topology()
	// serviceConfig is used to ensure ai extension, or to find the path to the inproc_topology.go
	serviceConfig, err := tp.Service(ext.mushroomURL.AsDereference().String())
	if err != nil {
		return nil, fmt.Errorf("topology.Service('%s'): %w", ext.mushroomURL.AsDereference().String(), err)
	}
	if serviceConfig.ModuleUrl == "" {
		return nil, fmt.Errorf("no mushroom url for service %q", ext.mushroomURL.AsDereference().String())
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
				if err := ext.ensureAiExtension(serviceConfig); err != nil {
					return nil, err
				}
				if err := MainPackageToLibraryAI(nil, pkgInfo, asLibInfo); err != nil {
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
	if err := ext.addInprocTopologyExtension(&serviceConfig); err != nil {
		return needToStart, err
	}

	if len(needToImport) > 0 {
		if err := UpdateInprocTopology(serviceConfig.ModuleUrl, needToImport); err != nil {
			return needToStart, fmt.Errorf("UpdateInprocTopology: %w", err)
		}
	}

	topologyRunning, err := ext.manager.IsServiceRunning(InprocTopologyServiceName)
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
			if _, err := ext.manager.StartService(service.Name); err != nil {
				return needToStart, fmt.Errorf("manager.StartService(%q): %w", service.Name, err)
			}
			running, err := ext.manager.IsServiceRunning(service.Name, 10)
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

func (ext *Extension) removeInprocTopologyExtension(serviceConfig *config.Service) error {
	if serviceConfig == nil {
		return fmt.Errorf("service config is nil")
	}
	tp := ext.topology()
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
func (ext *Extension) addInprocTopologyExtension(serviceConfig *config.Service) error {
	if serviceConfig == nil {
		return fmt.Errorf("service config is nil")
	}
	tp := ext.topology()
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

func (ext *Extension) ensureAiExtension(serviceConfig config.Service) error {
	_ = serviceConfig
	return fmt.Errorf("ai extension is not linked: call the SetHandlerDeps(service.Dependency{Name: service.ServiceManagerCategory, Extensions: []string{%q}})", AiServiceName)
}

func (ext *Extension) stopIpcServices() error {
	tp := ext.topology()
	serviceConfig, err := tp.Service(ext.mushroomURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", ext.mushroomURL, err)
	}

	lifecycle := &ipcLifecycle{
		topology: tp,
		manager:  ext.manager,
		started:  ext.ipcStarted,
	}
	return lifecycle.stopOwnedIpcServices(serviceConfig)
}

func (ext *Extension) Stop() error {
	if ext.manager != nil && !ext.manager.Running() {
		return nil
	}

	var stopErr error
	if err := ext.stopIpcServices(); err != nil {
		stopErr = joinStopErrors(stopErr, fmt.Errorf("stopIpcServices: %w", err))
	}
	if ext.topologyHandler != nil {
		if err := ext.topologyHandler.StopAllSpawnedProcesses(); err != nil {
			stopErr = joinStopErrors(stopErr, fmt.Errorf("topologyHandler.StopAllSpawnedProcesses: %w", err))
		}
	}
	if ext.topologyClient != nil {
		_ = ext.topologyClient.Close()
		ext.topologyClient = nil
	}
	if ext.manager != nil {
		if err := ext.manager.StopService(ext.mushroomURL.AsDereference().String()); err != nil {
			stopErr = joinStopErrors(stopErr, fmt.Errorf("manager.StopService: %w", err))
		}
	}
	if err := ext.Setup.Close(); err != nil {
		stopErr = joinStopErrors(stopErr, fmt.Errorf("Setup.Close: %w", err))
	}
	return stopErr
}

func (ext *Extension) Wait() {
	waitForShutdown(ext.blocker, ext.Stop)
}
