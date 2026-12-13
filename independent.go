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

const DefaultName = "main"

// ManagerSecretKeyParameter is the service Parameters key for a hardcoded manager CURVE secret key.
// When present, the manager derives its public key from this value instead of generating a fresh pair.
const ManagerSecretKeyParameter = "manager-secret-key"

const DefaultConfigPath = "noPerfection.json"

var DefaultServiceManagerEndpoint = message.NewEndpoint(config.ServiceManagerCategory, 0)

// Independent keeps all necessary parameters of the independent service.
type Independent struct {
	*handlers.Setup
	*TopologyConfig
	*TopologyConnection
	rawMushroomURL                 string
	mushroomURL                    mushroom.TopologyURL
	blocker                        *sync.WaitGroup
	manager                        *manager.Manager // manage this service from other parts
	managerRoutes                  map[string]protocolHandler.HandleFunc
	logger                         *log.Logger
	aiClient                       *AiClient
	ipcStarted                     map[string]struct{}
	pendingHandshakeInterval       time.Duration
	pendingHandshakeRequestTimeout time.Duration
}

var _ Service = (*Independent)(nil)

// Follows pkg:golang/github.com/noPerfection/service?object=Service&root=no_perfection.go
func (independent *Independent) isService() {}

func (independent *Independent) GetServiceConfig(serviceDeref string) (config.Service, error) {
	tp := independent.topology()
	if tp == nil {
		return config.Service{}, fmt.Errorf("topology is not configured")
	}
	return tp.Service(serviceDeref)
}

func (independent *Independent) DefaultManagerEndpoint() (message.Endpoint, error) {
	serviceConfig, err := independent.GetServiceConfig(independent.dereference())
	if err != nil {
		return message.Endpoint{}, err
	}
	return manager.ManagerEndpointForService(serviceConfig)
}

func (independent *Independent) ServiceURL() (mushroom.TopologyURL, error) {
	if independent.mushroomURL.String() == "" {
		return mushroom.TopologyURL{}, fmt.Errorf("service URL is not set")
	}
	return independent.mushroomURL, nil
}

func (independent *Independent) GetHandshakeInterval() time.Duration {
	if independent.manager != nil {
		return independent.manager.GetHandshakeInterval()
	}
	return manager.DefaultHandshakeInterval()
}

func (independent *Independent) GetHandshakeRequestTimeout() time.Duration {
	if independent.manager != nil {
		return independent.manager.GetHandshakeRequestTimeout()
	}
	return manager.DefaultHandshakeRequestTimeout()
}

func (independent *Independent) AsIndependent() (*Independent, bool) {
	if independent == nil {
		return nil, false
	}
	return independent, true
}

func (independent *Independent) AsProxy() (*Proxy, bool) {
	return nil, false
}

func (independent *Independent) AsExtension() (*Extension, bool) {
	return nil, false
}

// SetHandshakeInterval sets how often this service's background handshake runs.
// With no argument, the interval returns to the default.
// A given interval must be between 50ms and 5 minutes.
func (independent *Independent) SetHandshakeInterval(interval time.Duration) {
	independent.pendingHandshakeInterval = interval
}

// SetHandshakeRequestTimeout sets the per-request timeout for handshake RPCs to dependency managers.
// Zero clears the override (protocol-based default applies).
func (independent *Independent) SetHandshakeRequestTimeout(timeout time.Duration) {
	independent.pendingHandshakeRequestTimeout = timeout
}

// New returns an independent service instance.
//
// Optional parameter:
//
//  1. mushroomURL — service identity in the configuration. A plain symbol is treated as the
//     service name at the root of the topology (e.g. "main" → services[name:main]). Full
//     mushroom paths are accepted but not validated yet.
//
// Use SetTopologyParams before Start to configure the topology JSON path.
//
//	// Root service "main".
//	app, err := New("main")
func New(params ...any) (*Independent, error) {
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

	independent := &Independent{
		Setup:                          handlers.NewSetup(),
		TopologyConfig:                 NewTopologyConfig(mushroomURL),
		TopologyConnection:             newTopologyConnection(),
		rawMushroomURL:                 mushroomURL,
		mushroomURL:                    mushroom.TopologyURL{},
		logger:                         nil,
		pendingHandshakeInterval:       -1,
		pendingHandshakeRequestTimeout: -1,
	}

	return independent, nil
}

// ManagerRoute registers a command on this service's manager handler before Start.
func (independent *Independent) ManagerRoute(command string, handleFunc protocolHandler.HandleFunc) error {
	if independent.manager != nil && independent.manager.Running() {
		return fmt.Errorf("service manager is already running, can't register a manager route")
	}
	if handleFunc == nil {
		return fmt.Errorf("manager handle function is required when command is '%s'", command)
	}
	if independent.managerRoutes == nil {
		independent.managerRoutes = make(map[string]protocolHandler.HandleFunc)
	}
	independent.managerRoutes[command] = handleFunc
	return nil
}

// EnableLogger toggles the optional service logger.
func (independent *Independent) EnableLogger(enable bool) error {
	if !enable {
		if err := independent.Setup.SetLogger(nil); err != nil {
			return fmt.Errorf("handlers.SetLogger: %w", err)
		}
		if independent.manager != nil {
			if err := independent.manager.SetLogger(nil); err != nil {
				return fmt.Errorf("manager.SetLogger: %w", err)
			}
		}
		independent.logger = nil
		return nil
	}

	logger, err := log.New(independent.rawMushroomURL, true)
	if err != nil {
		return fmt.Errorf("log.New(%s): %w", independent.rawMushroomURL, err)
	}
	if err := independent.Setup.SetLogger(logger); err != nil {
		return fmt.Errorf("handlers.SetLogger: %w", err)
	}

	if independent.manager != nil {
		if err := independent.manager.SetLogger(logger); err != nil {
			return fmt.Errorf("manager.SetLogger: %w", err)
		}
	}
	independent.logger = logger
	return nil
}

func (independent *Independent) dereference() string {
	if independent.mushroomURL.String() == "" {
		panic("Independent.mushroomURL is not set")
	}
	return independent.mushroomURL.AsDereference().String()
}

// addDefaultServiceToTopology adds the default service config
// if no config was given for this service.
func (independent *Independent) addDefaultServiceToTopology() error {
	tp := independent.topology()
	serviceConfig, err := tp.Service(independent.dereference())
	if err == nil {
		return nil
	}

	serviceConfig = config.Service{
		Type:     config.IndependentType,
		Name:     independent.rawMushroomURL,
		Handlers: []config.Handler{},
	}

	moduleURL, err := package_url.FillDefaultModuleURL()
	if err != nil {
		return err
	}
	serviceConfig.ModuleUrl = moduleURL

	if _, err := tp.AddService(serviceConfig); err != nil {
		return fmt.Errorf("topology.AddService('%s'): %w", independent.dereference(), err)
	}

	return nil
}

// addDefaultHandlerToTopology adds the default handler when no handlers exist:
//
//   - Category: handlers.DefaultHandlerCategory
//   - Endpoint: handlers.DefaultHandlerEndpoint
//   - Type: ReplierType
func (independent *Independent) addDefaultHandlerToTopology() error {
	tp := independent.topology()
	serviceConfig, err := tp.Service(independent.dereference())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", independent.dereference(), err)
	}
	if len(serviceConfig.Handlers) > 0 {
		return nil
	}

	_, err = serviceConfig.HandlerByCategory(handlers.DefaultHandlerCategory)
	// No error indicates the default handler already exists
	if err == nil {
		return nil
	}

	defaultHandler := config.IndependentHandler{
		Category: handlers.DefaultHandlerCategory,
		Endpoint: handlers.DefaultHandlerEndpoint,
		Type:     config.ReplierType,
	}
	serviceConfig.Handlers = []config.Handler{defaultHandler}
	if err := tp.SetService(serviceConfig); err != nil {
		return fmt.Errorf("topology.SetService('%s'): %w", independent.dereference(), err)
	}

	return nil
}

// ensureServiceManager creates the service manager from topology configuration.
// When the service record has a manager handler, that endpoint is used;
// otherwise DefaultServiceManagerEndpoint is used.
func (independent *Independent) ensureServiceManager() error {
	tp := independent.topology()
	serviceConfig, err := tp.Service(independent.dereference())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", independent.dereference(), err)
	}

	managerEndpoint := DefaultServiceManagerEndpoint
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

	if independent.manager == nil {
		m, err := manager.New(independent.mushroomURL, managerEndpoint, secretKey)
		if err != nil {
			return fmt.Errorf("manager.New: %w", err)
		}
		independent.manager = m
	} else {
		independent.manager.SetEndpoint(managerEndpoint)
	}
	if err := independent.manager.SetLogger(independent.logger); err != nil {
		return fmt.Errorf("manager.SetLogger: %w", err)
	}
	independent.manager.SetHandshakeInterval(independent.pendingHandshakeInterval)
	independent.manager.SetHandshakeRequestTimeout(independent.pendingHandshakeRequestTimeout)

	if err := independent.addAllowedManagerClients(serviceConfig); err != nil {
		return fmt.Errorf("addAllowedManagerClients: %w", err)
	}

	independent.manager.RequireWhitelist()

	for command, handleFunc := range independent.managerRoutes {
		if independent.manager.IsRouteExist(command) {
			continue
		}
		if err := independent.manager.Route(command, handleFunc); err != nil {
			return fmt.Errorf(`manager.Route("%s"): %w`, command, err)
		}
	}

	return nil
}

// addTopologyHandlersToHandlers adds the handlers to the handlers list.
// Except for the Service Manager category, any handler defined in the topology is
// registered in the handlers package for launching them.
func (independent *Independent) addTopologyHandlersToHandlers() error {
	tp := independent.topology()
	serviceConfig, err := tp.Service(independent.dereference())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", independent.dereference(), err)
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
		if err := independent.Setup.SetHandler(configured.Category, handler); err != nil {
			return fmt.Errorf("handlers.SetHandler('%s'): %w", configured.Category, err)
		}
	}

	return nil
}

// Start the service.
//
// Requires at least one handler.
func (independent *Independent) Start() error {
	var err error
	var inprocServices int
	var needToStart []config.Service
	var topologySnapshot string = ""
	var serviceLink string
	var addedServices map[string]struct{}
	var addedHandlers map[string]struct{}
	var handlerURL mushroom.TopologyURL
	var tp topology.TopologyInterface
	var npacAnyContextPushed bool
	var handlersStarted bool
	var notAddedLinks []string
	var missingLinks []string
	if err = npac.New().Start(); err != nil {
		err = fmt.Errorf("npac.Start: %w", err)
		goto errOccurred
	}

	if err = zap.Start(); err != nil {
		err = fmt.Errorf("zap.Start: %w", err)
		goto errOccurred
	}

	_, err = independent.setupTopologyConnection()
	if err != nil {
		err = fmt.Errorf("setupTopologyConnection: %w", err)
		goto errOccurred
	}
	serviceLink, err = independent.topology().GetLink(independent.rawMushroomURL)
	if err != nil {
		err = fmt.Errorf("topology.GetLink('%s'): %w", independent.rawMushroomURL, err)
		goto errOccurred
	} else {
		independent.mushroomURL, err = mushroom.Parse(serviceLink)
		if err != nil {
			err = fmt.Errorf("mushroom.Parse('%s'): %w", serviceLink, err)
			goto errOccurred
		}
	}

	topologySnapshot, err = independent.topology().Snapshot()
	if err != nil {
		err = fmt.Errorf("topology.Snapshot: %w", err)
		goto errOccurred
	}
	addedServices, err = independent.TopologyConfig.addServiceConfigs(independent.topology())
	if err != nil {
		err = fmt.Errorf("addServiceConfigs: %w", err)
		goto errOccurred
	}
	if _, ok := addedServices[serviceLink]; !ok {
		if err = independent.addDefaultServiceToTopology(); err != nil {
			err = fmt.Errorf("addDefaultServiceToTopology: %w", err)
			goto errOccurred
		}
	}
	addedHandlers, err = independent.TopologyConfig.addHandlerConfigs(independent.topology())
	if err != nil {
		err = fmt.Errorf("addHandlerConfigs: %w", err)
		goto errOccurred
	}
	handlerURL, _ = mushroom.As(serviceLink, handlers.DefaultHandlerCategory)
	if _, ok := addedHandlers[handlerURL.String()]; !ok {
		if err = independent.addDefaultHandlerToTopology(); err != nil {
			err = fmt.Errorf("addDefaultHandlerToTopology: %w", err)
			goto errOccurred
		}
	}

	if err = independent.TopologyConfig.addHandlerDeps(independent.topology()); err != nil {
		err = fmt.Errorf("addHandlerDeps: %w", err)
		goto errOccurred
	}
	if err = independent.TopologyConfig.addServiceParams(independent.topology()); err != nil {
		err = fmt.Errorf("addServiceParams: %w", err)
		goto errOccurred
	}
	if err = independent.TopologyConfig.addManagerEndpoint(independent.topology()); err != nil {
		err = fmt.Errorf("addManagerEndpoint: %w", err)
		goto errOccurred
	}
	// We call it after adding a manager endpoint, just in case if a user passed the manager endpoint.
	if err = independent.ensureServiceManager(); err != nil {
		err = fmt.Errorf("ensureServiceManager: %w", err)
		goto errOccurred
	}

	if err = independent.TopologyConfig.addCommandDeps(independent.topology()); err != nil {
		err = fmt.Errorf("addCommandDeps: %w", err)
		goto errOccurred
	}

	if err = independent.addTopologyHandlersToHandlers(); err != nil {
		err = fmt.Errorf("addTopologyHandlers: %w", err)
		goto errOccurred
	}

	// Managers must have the public keys
	if independent.manager.PublicKey() == "" {
		err = fmt.Errorf("manager.PublicKey() is empty")
		goto errOccurred
	}

	notAddedLinks, err = allowServiceManager(independent.topology(), independent.mushroomURL, independent.manager.PublicKey())
	if err != nil {
		err = fmt.Errorf("allowServiceManager: %w", err)
		goto errOccurred
	}

	if independent.topologyHandler != nil {
		if err = independent.topologyHandler.Start(); err != nil {
			err = fmt.Errorf("topologyHandler.Start(): %w", err)
			goto errOccurred
		}
	}
	if err = independent.ensureTopologyClient(); err != nil {
		err = fmt.Errorf("ensureTopologyClient: %w", err)
		goto errOccurred
	}
	if err = independent.Setup.Start(independent.mushroomURL); err != nil {
		err = fmt.Errorf("Setup.Start: %w", err)
		goto errOccurred
	}
	handlersStarted = true

	independent.blocker = &sync.WaitGroup{}
	independent.blocker.Add(1)

	independent.manager.SetSharedBlocker(&independent.blocker)
	if err = independent.manager.Start(notAddedLinks); err != nil {
		err = fmt.Errorf("service.manager.Start: %w", err)
		goto errOccurred
	}
	if err = registerManagerSubstrate(independent.topologyHandler, independent.manager.GetSubstrate); err != nil {
		goto errOccurred
	}

	// Now you can call AI extension without security worry.
	if err = independent.manager.NpacPushAnyContext(independent.Start); err != nil {
		err = fmt.Errorf("manager.NpacPushAnyContext: %w", err)
		goto errOccurred
	}
	npacAnyContextPushed = true
	defer func() {
		if npacAnyContextPushed && independent.manager != nil {
			_ = independent.manager.NpacPopAnyContext(independent.Start)
		}
	}()

	if err = validateServiceDeps(independent, independent.TopologyConnection, independent.mushroomURL); err != nil {
		err = fmt.Errorf("validateServiceDeps: %w", err)
		goto errOccurred
	}

	tp = independent.topology()
	missingLinks, err = tp.ValidateProtocolOrder(independent.dereference())
	if err != nil {
		err = fmt.Errorf("topology.ValidateProtocolOrder: %w", err)
		goto errOccurred
	}
	if err = acceptMissingProtocolLinks(missingLinks, notAddedLinks); err != nil {
		err = fmt.Errorf("topology.ValidateProtocolOrder: %w", err)
		goto errOccurred
	}
	if err = tp.ValidateInprocServiceManager(); err != nil {
		err = fmt.Errorf("topology.ValidateInprocServiceManager: %w", err)
		goto errOccurred
	}
	if inprocServices, err = tp.InprocessDepNumber(independent.dereference()); err != nil {
		err = fmt.Errorf("topology.InprocessDepNumber: %w", err)
		goto errOccurred
	}

	if inprocServices > 0 {
		needToStart, err = startInproc(tp, independent.manager, independent.mushroomURL)
		if err != nil {
			err = fmt.Errorf("setupInproc: %w", err)
			goto errOccurred
		}
	}
	if err = cleanupInproc(tp, independent.manager, independent.mushroomURL, needToStart); err != nil {
		err = fmt.Errorf("cleanupInproc: %w", err)
		goto errOccurred
	}
	if independent.ipcStarted == nil {
		independent.ipcStarted = map[string]struct{}{}
	}
	if err = startIpcServices(tp, independent.manager, independent.ipcStarted, independent.mushroomURL); err != nil {
		err = fmt.Errorf("startIpcServices(%s): %w", independent.mushroomURL, err)
		goto errOccurred
	}
	if err = npacRegisterOutbounds(independent.TopologyConnection, independent.mushroomURL); err != nil {
		err = fmt.Errorf("npacRegisterOutbounds: %w", err)
		goto errOccurred
	}
	if err = independent.manager.Handshake(); err != nil {
		err = fmt.Errorf("manager.Handshake: %w", err)
		goto errOccurred
	}

errOccurred:
	if err != nil {
		if !IsNeedToRerunErr(err) && topologySnapshot != "" {
			if rollbackErr := independent.topology().Rollback(topologySnapshot); rollbackErr != nil {
				err = fmt.Errorf("%w: topology.Rollback: %v", err, rollbackErr)
			}
		}
		if topologyCloseErr := independent.closeTopologyClient(); topologyCloseErr != nil {
			err = fmt.Errorf("%w: closeTopologyClient: %w", err, topologyCloseErr)
		}
		if independent.manager != nil && independent.manager.Running() {
			closeErr := independent.manager.StopService(independent.dereference())
			if closeErr != nil {
				err = fmt.Errorf("%v: manager.StopService: %w", err, closeErr)
			}
		}
		if handlersStarted {
			if closeErr := independent.Setup.Close(); closeErr != nil {
				err = fmt.Errorf("%v: Setup.Close: %w", err, closeErr)
			}
		}
	}

	return err
}

// addAllowedManagerClients reads the "allowed" parameters of this service and registers
// every public key listed under the ServiceManagerCategory with ZAP.
// The topology resolves dereference URLs (via Fruit) before returning the
// service config, so values are always plain key strings by the time they arrive
// here. Missing or empty allowed entries are logged as warnings.
func (independent *Independent) addAllowedManagerClients(serviceConfig config.Service) error {
	entryMap := mushroom.AllowedKeyValues(&serviceConfig, config.ServiceManagerCategory)
	if entryMap == nil {
		if independent.logger != nil {
			independent.logger.Warn("no allowed keys: manager allowed entry has unexpected type", "service", independent.rawMushroomURL)
		}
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
		zap.AuthCurveAdd(independent.mushroomURL.As(mushroom.HANDLER).String(), pubKey, mushroomURL.As(mushroom.HANDLER))
	}

	return nil
}

func (independent *Independent) getRoutes(_ *config.Service, dep *config.DepService) ([]string, error) {
	return independent.Setup.RouteCommands(dep.Name)
}

func (independent *Independent) Stop() error {
	var stopErr error
	managerRunning := independent.manager != nil && independent.manager.Running()
	if managerRunning {
		independent.manager.StopBackgroundHandshake()
		if err := stopInprocDeps(independent.topology(), independent.mushroomURL); err != nil {
			stopErr = joinStopErrors(stopErr, fmt.Errorf("stopInprocDeps(%s): %w", independent.mushroomURL, err))
		}
		if err := stopIpcServices(independent.topology(), independent.manager, independent.ipcStarted, independent.mushroomURL); err != nil {
			stopErr = joinStopErrors(stopErr, fmt.Errorf("stopIpcServices(%s): %w", independent.mushroomURL, err))
		}
		if independent.topologyHandler != nil {
			if err := independent.topologyHandler.StopAllSpawnedProcesses(); err != nil {
				stopErr = joinStopErrors(stopErr, fmt.Errorf("topologyHandler.StopAllSpawnedProcesses: %w", err))
			}
		}
		if independent.topologyClient != nil {
			_ = independent.topologyClient.Close()
			independent.topologyClient = nil
		}
		if err := independent.manager.StopService(independent.dereference()); err != nil {
			stopErr = joinStopErrors(stopErr, fmt.Errorf("manager.StopService: %w", err))
		}
	}
	if err := independent.Setup.Close(); err != nil {
		stopErr = joinStopErrors(stopErr, fmt.Errorf("Setup.Close: %w", err))
	}
	return stopErr
}

func (independent *Independent) Wait() {
	waitForShutdown(independent.blocker, independent.Stop)
}
