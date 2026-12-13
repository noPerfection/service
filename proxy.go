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

// Proxy keeps the minimal proxy service state.
type Proxy struct {
	*handlers.ProxySetup
	*TopologyConfig
	*TopologyConnection
	name                           string
	mushroomURL                    mushroom.TopologyURL
	blocker                        *sync.WaitGroup
	manager                        *manager.ProxyManager // manage this proxy from other parts
	managerRoutes                  map[string]protocolHandler.HandleFunc
	aiClient                       *AiClient
	ipcStarted                     map[string]struct{}
	pendingHandshakeInterval       time.Duration
	pendingHandshakeRequestTimeout time.Duration
}

var _ Service = (*Proxy)(nil)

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
		TopologyConfig:                 NewTopologyConfig(name),
		TopologyConnection:             newTopologyConnection(),
		name:                           name,
		pendingHandshakeInterval:       -1,
		pendingHandshakeRequestTimeout: -1,
	}

	return &proxy, nil
}

// ManagerRoute registers a command on this proxy's manager handler before Start.
func (proxy *Proxy) ManagerRoute(command string, handleFunc protocolHandler.HandleFunc) error {
	if proxy.manager != nil && proxy.manager.Running() {
		return fmt.Errorf("service manager is already running, can't register a manager route")
	}
	if handleFunc == nil {
		return fmt.Errorf("manager handle function is required when command is '%s'", command)
	}
	if proxy.managerRoutes == nil {
		proxy.managerRoutes = make(map[string]protocolHandler.HandleFunc)
	}
	proxy.managerRoutes[command] = handleFunc
	return nil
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

func (proxy *Proxy) GetServiceConfig(serviceDeref string) (config.Service, error) {
	tp := proxy.topology()
	if tp == nil {
		return config.Service{}, fmt.Errorf("topology is not configured")
	}
	return tp.Service(serviceDeref)
}

func (proxy *Proxy) DefaultManagerEndpoint() (message.Endpoint, error) {
	serviceConfig, err := proxy.GetServiceConfig(proxy.dereference())
	if err != nil {
		return message.Endpoint{}, err
	}
	return manager.ManagerEndpointForService(serviceConfig)
}

func (proxy *Proxy) ServiceURL() (mushroom.TopologyURL, error) {
	if proxy.mushroomURL.String() == "" {
		return mushroom.TopologyURL{}, fmt.Errorf("service URL is not set")
	}
	return proxy.mushroomURL, nil
}

func (proxy *Proxy) GetHandshakeInterval() time.Duration {
	if proxy.manager != nil {
		return proxy.manager.GetHandshakeInterval()
	}
	return manager.DefaultHandshakeInterval()
}

func (proxy *Proxy) GetHandshakeRequestTimeout() time.Duration {
	if proxy.manager != nil {
		return proxy.manager.GetHandshakeRequestTimeout()
	}
	return manager.DefaultHandshakeRequestTimeout()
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

	if _, err := tp.AddService(serviceConfig); err != nil {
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
		proxy.manager.SetEndpoint(managerEndpoint)
		proxy.manager.SetHandshakeInterval(proxy.pendingHandshakeInterval)
		proxy.manager.SetHandshakeRequestTimeout(proxy.pendingHandshakeRequestTimeout)
		for command, handleFunc := range proxy.managerRoutes {
			if proxy.manager.IsRouteExist(command) {
				continue
			}
			if err := proxy.manager.Route(command, handleFunc); err != nil {
				return fmt.Errorf(`manager.Route("%s"): %w`, command, err)
			}
		}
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

	for command, handleFunc := range proxy.managerRoutes {
		if proxy.manager.IsRouteExist(command) {
			continue
		}
		if err := proxy.manager.Route(command, handleFunc); err != nil {
			return fmt.Errorf(`manager.Route("%s"): %w`, command, err)
		}
	}

	return nil
}

// Start starts the proxy and its service manager.
func (proxy *Proxy) Start() error {
	var err error
	var inprocServices int
	var needToStart []config.Service
	var topologySnapshot string
	var serviceLink string
	var addedServices map[string]struct{}
	var tp topology.TopologyInterface
	var npacAnyContextPushed bool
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
	_, err = proxy.TopologyConnection.setupTopologyConnection()
	if err != nil {
		err = fmt.Errorf("setupTopologyConnection: %w", err)
		goto errOccurred
	}

	topologySnapshot, err = proxy.topology().Snapshot()
	if err != nil {
		err = fmt.Errorf("topology.Snapshot: %w", err)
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
	addedServices, err = proxy.TopologyConfig.addServiceConfigs(proxy.topology())
	if err != nil {
		err = fmt.Errorf("addServiceConfigs: %w", err)
		goto errOccurred
	}
	if _, ok := addedServices[serviceLink]; !ok {
		if err = proxy.addDefaultServiceToTopology(); err != nil {
			err = fmt.Errorf("addDefaultServiceToTopology: %w", err)
			goto errOccurred
		}
	}
	if _, err = proxy.TopologyConfig.addHandlerConfigs(proxy.topology()); err != nil {
		err = fmt.Errorf("addHandlerConfigs: %w", err)
		goto errOccurred
	}
	if err = proxy.TopologyConfig.addHandlerDeps(proxy.topology()); err != nil {
		err = fmt.Errorf("addHandlerDeps: %w", err)
		goto errOccurred
	}
	if err = proxy.TopologyConfig.addCommandDeps(proxy.topology()); err != nil {
		err = fmt.Errorf("addCommandDeps: %w", err)
		goto errOccurred
	}
	if err = proxy.TopologyConfig.addServiceParams(proxy.topology()); err != nil {
		err = fmt.Errorf("addServiceParams: %w", err)
		goto errOccurred
	}
	if err = proxy.TopologyConfig.addManagerEndpoint(proxy.topology()); err != nil {
		err = fmt.Errorf("addManagerEndpoint: %w", err)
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

	notAddedLinks, err = allowServiceManager(proxy.topology(), proxy.mushroomURL, proxy.manager.PublicKey())
	if err != nil {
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

	if err = proxy.manager.Start(notAddedLinks); err != nil {
		err = fmt.Errorf("proxy.manager.Start: %w", err)
		goto errOccurred
	}
	// After manager.Start. ProxyManager.Start assigns NodeHandshake there, because
	// NewHandshake needs the manager handler URL from topology.GetLink. Each
	// service registers its own ara substrate, including one that joined a
	// handler already running in this process.
	if err = registerManagerSubstrate(proxy.TopologyConnection.topologyHandler, proxy.manager.GetSubstrate); err != nil {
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

	if err = validateServiceDeps(proxy, proxy.TopologyConnection, proxy.mushroomURL); err != nil {
		err = fmt.Errorf("validateServiceDeps: %w", err)
		goto errOccurred
	}

	tp = proxy.topology()
	missingLinks, err = tp.ValidateProtocolOrder(proxy.dereference())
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
	if inprocServices, err = tp.InprocessDepNumber(proxy.dereference()); err != nil {
		err = fmt.Errorf("topology.InprocessDepNumber: %w", err)
		goto errOccurred
	}

	if inprocServices > 0 {
		needToStart, err = startInproc(tp, proxy.manager, proxy.mushroomURL)
		if err != nil {
			err = fmt.Errorf("setupInproc: %w", err)
			goto errOccurred
		}
	}
	if err = cleanupInproc(tp, proxy.manager, proxy.mushroomURL, needToStart); err != nil {
		err = fmt.Errorf("cleanupInproc: %w", err)
		goto errOccurred
	}
	if err = startIpcServices(tp, proxy.manager, proxy.ipcStarted, proxy.mushroomURL); err != nil {
		err = fmt.Errorf("startIpcServices(%s): %w", proxy.mushroomURL, err)
		goto errOccurred
	}
	if err = npacRegisterOutbounds(proxy.TopologyConnection, proxy.mushroomURL); err != nil {
		err = fmt.Errorf("npacRegisterOutbounds: %w", err)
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

func (proxy *Proxy) getRoutes(_ *config.Service, dep *config.DepService) ([]string, error) {
	if proxy.ProxySetup == nil {
		return nil, fmt.Errorf("proxy setup is nil")
	}
	commands, err := proxy.RouteCommands(dep.Name)
	if err != nil {
		return nil, fmt.Errorf("proxy.RouteCommands(%q): %w", dep.Name, err)
	}
	return commands, nil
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

		if err := stopIpcServices(proxy.topology(), proxy.manager, proxy.ipcStarted, proxy.mushroomURL); err != nil {
			stopErr = joinStopErrors(stopErr, fmt.Errorf("stopIpcServices(%s): %w", proxy.mushroomURL, err))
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
