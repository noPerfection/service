package service

import (
	"fmt"
	"sync"
	"time"

	"github.com/noPerfection/log"
	protocolHandler "github.com/noPerfection/protocol/handler"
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
	*TopologyConfig
	*TopologyConnection
	rawMushroomURL                 string
	mushroomURL                    mushroom.TopologyURL
	blocker                        *sync.WaitGroup
	manager                        *manager.Manager // manage this service from other parts
	managerRoutes                  map[string]protocolHandler.HandleFunc
	logger                         *log.Logger
	ipcStarted                     map[string]struct{}
	pendingHandshakeInterval       time.Duration
	pendingHandshakeRequestTimeout time.Duration
}

var _ Service = (*Extension)(nil)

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

func (extension *Extension) GetServiceConfig(serviceDeref string) (config.Service, error) {
	tp := extension.topology()
	if tp == nil {
		return config.Service{}, fmt.Errorf("topology is not configured")
	}
	return tp.Service(serviceDeref)
}

func (extension *Extension) DefaultManagerEndpoint() (message.Endpoint, error) {
	deref := extension.rawMushroomURL
	if extension.mushroomURL.String() != "" {
		deref = extension.mushroomURL.AsDereference().String()
	}
	serviceConfig, err := extension.GetServiceConfig(deref)
	if err != nil {
		return message.Endpoint{}, err
	}
	return manager.ManagerEndpointForService(serviceConfig)
}

func (extension *Extension) ServiceURL() (mushroom.TopologyURL, error) {
	if extension.mushroomURL.String() == "" {
		return mushroom.TopologyURL{}, fmt.Errorf("service URL is not set")
	}
	return extension.mushroomURL, nil
}

func (extension *Extension) GetHandshakeInterval() time.Duration {
	if extension.manager != nil {
		return extension.manager.GetHandshakeInterval()
	}
	return manager.DefaultHandshakeInterval()
}

func (extension *Extension) GetHandshakeRequestTimeout() time.Duration {
	if extension.manager != nil {
		return extension.manager.GetHandshakeRequestTimeout()
	}
	return manager.DefaultHandshakeRequestTimeout()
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
		TopologyConfig:                 NewTopologyConfig(mushroomURL),
		TopologyConnection:             newTopologyConnection(),
		rawMushroomURL:                 mushroomURL,
		logger:                         nil,
		pendingHandshakeInterval:       -1,
		pendingHandshakeRequestTimeout: -1,
	}

	return ext, nil
}

// ManagerRoute registers a command on this extension's manager handler before Start.
func (ext *Extension) ManagerRoute(command string, handleFunc protocolHandler.HandleFunc) error {
	if ext.manager != nil && ext.manager.Running() {
		return fmt.Errorf("service manager is already running, can't register a manager route")
	}
	if handleFunc == nil {
		return fmt.Errorf("manager handle function is required when command is '%s'", command)
	}
	if ext.managerRoutes == nil {
		ext.managerRoutes = make(map[string]protocolHandler.HandleFunc)
	}
	ext.managerRoutes[command] = handleFunc
	return nil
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

	if _, err := tp.AddService(serviceConfig); err != nil {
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

	if ext.manager == nil {
		m, err := manager.New(ext.mushroomURL, managerEndpoint, secretKey)
		if err != nil {
			return fmt.Errorf("manager.New: %w", err)
		}
		ext.manager = m
	} else {
		ext.manager.SetEndpoint(managerEndpoint)
	}
	if err := ext.manager.SetLogger(ext.logger); err != nil {
		return fmt.Errorf("manager.SetLogger: %w", err)
	}
	ext.manager.SetHandshakeInterval(ext.pendingHandshakeInterval)
	ext.manager.SetHandshakeRequestTimeout(ext.pendingHandshakeRequestTimeout)

	if err := ext.addAllowedManagerClients(serviceConfig); err != nil {
		return fmt.Errorf("addAllowedManagerClients: %w", err)
	}

	ext.manager.RequireWhitelist()

	for command, handleFunc := range ext.managerRoutes {
		if ext.manager.IsRouteExist(command) {
			continue
		}
		if err := ext.manager.Route(command, handleFunc); err != nil {
			return fmt.Errorf(`manager.Route("%s"): %w`, command, err)
		}
	}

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
			return fmt.Errorf("newHandler('%s'): %w", configured.Category, err)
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
	var addedServices map[string]struct{}
	var addedHandlers map[string]struct{}
	var handlerURL mushroom.TopologyURL
	var tp topology.TopologyInterface
	var npacAnyContextPushed bool
	var notAddedLinks []string
	var missingLinks []string
	var handlersAdded bool
	if err = npac.New().Start(); err != nil {
		err = fmt.Errorf("npac.Start: %w", err)
		goto errOccurred
	}
	if err = zap.Start(); err != nil {
		err = fmt.Errorf("zap.Start: %w", err)
		goto errOccurred
	}
	_, err = ext.TopologyConnection.setupTopologyConnection()
	if err != nil {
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
	addedServices, err = ext.TopologyConfig.addServiceConfigs(ext.topology())
	if err != nil {
		err = fmt.Errorf("addServiceConfigs: %w", err)
		goto errOccurred
	}
	if _, ok := addedServices[serviceLink]; !ok {
		if err = ext.addDefaultServiceToTopology(); err != nil {
			err = fmt.Errorf("addDefaultServiceToTopology: %w", err)
			goto errOccurred
		}
	}
	addedHandlers, err = ext.TopologyConfig.addHandlerConfigs(ext.topology())
	if err != nil {
		err = fmt.Errorf("addHandlerConfigs: %w", err)
		goto errOccurred
	}
	handlerURL, _ = mushroom.As(serviceLink, handlers.DefaultHandlerCategory)
	if _, ok := addedHandlers[handlerURL.String()]; !ok {
		if err = ext.addDefaultHandlerToTopology(); err != nil {
			err = fmt.Errorf("addDefaultHandlerToTopology: %w", err)
			goto errOccurred
		}
	}

	if err = ext.TopologyConfig.addHandlerDeps(ext.topology()); err != nil {
		err = fmt.Errorf("addHandlerDeps: %w", err)
		goto errOccurred
	}
	if err = ext.TopologyConfig.addServiceParams(ext.topology()); err != nil {
		err = fmt.Errorf("addServiceParams: %w", err)
		goto errOccurred
	}
	if err = ext.TopologyConfig.addManagerEndpoint(ext.topology()); err != nil {
		err = fmt.Errorf("addManagerEndpoint: %w", err)
		goto errOccurred
	}
	if err = ext.ensureServiceManager(); err != nil {
		err = fmt.Errorf("ensureServiceManager: %w", err)
		goto errOccurred
	}

	if err = ext.TopologyConfig.addCommandDeps(ext.topology()); err != nil {
		err = fmt.Errorf("addCommandDeps: %w", err)
		goto errOccurred
	}

	if err = ext.addTopologyHandlersToHandlers(); err != nil {
		err = fmt.Errorf("addTopologyHandlers: %w", err)
		goto errOccurred
	}
	handlersAdded = true

	tp = ext.topology()
	if err = tp.ValidateInprocServiceManager(); err != nil {
		err = fmt.Errorf("topology.ValidateInprocServiceManager: %w", err)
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

	notAddedLinks, err = allowServiceManager(ext.topology(), ext.mushroomURL, ext.manager.PublicKey())
	if err != nil {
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
	if err = ext.manager.Start(notAddedLinks); err != nil {
		err = fmt.Errorf("service.manager.Start: %w", err)
		goto errOccurred
	}
	if err = registerManagerSubstrate(ext.topologyHandler, ext.manager.GetSubstrate); err != nil {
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

	if err = validateServiceDeps(ext, ext.TopologyConnection, ext.mushroomURL); err != nil {
		err = fmt.Errorf("validateServiceDeps: %w", err)
		goto errOccurred
	}
	missingLinks, err = tp.ValidateProtocolOrder(ext.mushroomURL.AsDereference().String())
	if err != nil {
		err = fmt.Errorf("topology.ValidateProtocolOrder: %w", err)
		goto errOccurred
	}
	if err = acceptMissingProtocolLinks(missingLinks, notAddedLinks); err != nil {
		err = fmt.Errorf("topology.ValidateProtocolOrder: %w", err)
		goto errOccurred
	}
	if inprocServices > 0 {
		needToStart, err = startInproc(tp, ext.manager, ext.mushroomURL)
		if err != nil {
			err = fmt.Errorf("setupInproc: %w", err)
			goto errOccurred
		}
	}
	if err = cleanupInproc(tp, ext.manager, ext.mushroomURL, needToStart); err != nil {
		err = fmt.Errorf("cleanupInproc: %w", err)
		goto errOccurred
	}
	if err = startIpcServices(tp, ext.manager, ext.ipcStarted, ext.mushroomURL); err != nil {
		err = fmt.Errorf("startIpcServices(%s): %w", ext.mushroomURL, err)
		goto errOccurred
	}
	if err = npacRegisterOutbounds(ext.TopologyConnection, ext.mushroomURL); err != nil {
		err = fmt.Errorf("npacRegisterOutbounds: %w", err)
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
		// addTopologyHandlers registers Setup handlers before Setup.Start; clear them
		// on any later failure so a subsequent Start is not "already exists".
		if handlersAdded {
			if closeErr := ext.Setup.Close(); closeErr != nil {
				err = fmt.Errorf("%v: Setup.Close: %w", err, closeErr)
			}
		}
	}

	return err
}

func (ext *Extension) getRoutes(_ *config.Service, dep *config.DepService) ([]string, error) {
	return ext.Setup.RouteCommands(dep.Name)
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

func (ext *Extension) Stop() error {
	if ext.manager != nil && !ext.manager.Running() {
		return nil
	}

	var stopErr error
	if ext.manager != nil {
		ext.manager.StopBackgroundHandshake()
	}
	if err := stopIpcServices(ext.topology(), ext.manager, ext.ipcStarted, ext.mushroomURL); err != nil {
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
