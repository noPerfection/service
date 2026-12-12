package service

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/noPerfection/datatype"
	protocolClient "github.com/noPerfection/protocol/client"
	protocolHandler "github.com/noPerfection/protocol/handler"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/topology"
	"github.com/noPerfection/topology/config"
)

// Service can be Proxy, Independent, or Extension.
type Service interface {
	isService()
	AsIndependent() (*Independent, bool)
	AsProxy() (*Proxy, bool)
	AsExtension() (*Extension, bool)
	Start() error
	Stop() error
	Wait()
	EnableLogger(enable bool) error

	// SetHandshakeInterval sets how often this extension's background handshake runs.
	// A given interval must be between 50ms and 5 minutes.
	SetHandshakeInterval(interval time.Duration)

	// SetHandshakeRequestTimeout sets the per-request timeout for handshake RPCs to dependency managers.
	// Zero clears the override (protocol-based default applies).
	SetHandshakeRequestTimeout(timeout time.Duration)

	GetServiceConfig(serviceDeref string) (config.Service, error)
	DefaultManagerEndpoint() (message.Endpoint, error)
	ServiceURL() (mushroom.TopologyURL, error)
	GetHandshakeInterval() time.Duration
	GetHandshakeRequestTimeout() time.Duration

	getRoutes(*config.Service, *config.DepService) ([]string, error)
}

// For a handler depenency get the outbound:
// 1) If there are another handler dependency, get that service facade
// 2) If there are routes that matches the command deps, then get that outbound as secondary outbounds
// 3) If no deps then get the service itself
func handlerDepProxyOutboundTargets(tp topology.TopologyInterface, serviceURL mushroom.TopologyURL, handlerConfig config.Handler, proxies []string, proxyIndex int, routes []string) (string, map[string]string, error) {
	if proxyIndex+1 < len(proxies) {
		proxyMushroomURL, err := mushroom.Parse(proxies[proxyIndex+1])
		if err != nil {
			return "", nil, fmt.Errorf("mushroom.Parse('%s'): %w", proxies[proxyIndex+1], err)
		}
		outboundURL, err := tp.GetProxyFacade(proxyMushroomURL.AsDereference().String())
		return outboundURL, nil, fmt.Errorf("tp.GetProxyFacade(%s): %w", proxyMushroomURL.AsDereference().String(), err)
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
		outboundURL, err := tp.GetProxyFacade(proxyMushroomURL.AsDereference().String(), route)
		if err != nil {
			return "", nil, fmt.Errorf("command %q first proxy: %w", route, err)
		}
		commandOutbounds[route] = outboundURL
	}

	handler, ok := handlerIndependentForDeps(handlerConfig)
	if !ok {
		return "", nil, fmt.Errorf("handler is not an ext handler")
	}
	outboundURL := serviceURL.New(handler.Category).String()
	return outboundURL, commandOutbounds, nil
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

func commandDepByName(handlerConfig config.Handler, command string) (config.DepService, bool) {
	handler, ok := handlerConfig.AsIndependentHandler()
	if !ok {
		return config.DepService{}, false
	}
	for _, dep := range handler.CommandDeps {
		if dep.Name == command {
			return dep, true
		}
	}
	return config.DepService{}, false
}

// allowServiceManager publishes this service's manager public key in its own
// Parameters["public-key"] if it doesn't exist already.
//
// Then it publishes a dereference to that field
// in the "allowed" parameters of every dependency service (handler-deps and
// command-deps). Each dep service receives an entry:
//
// so that the dep service's manager handler can authenticate connections from
// this manager by resolving the reference at allow-time.
//
// A dependency whose service record is not in the topology yet is skipped.
// notAddedLinks holds the full link from GetLink for each skipped dependency.
func allowServiceManager(tp topology.TopologyInterface, serviceURL mushroom.TopologyURL, mgrPublicKey string) ([]string, error) {
	serviceConfig, err := tp.Service(serviceURL.AsDereference().String())
	if err != nil {
		return nil, fmt.Errorf("topology.Service('%s'): %w", serviceURL.AsDereference().String(), err)
	}
	managerLink := serviceURL.New(config.ServiceManagerCategory)

	if serviceConfig.Parameters == nil {
		serviceConfig.Parameters = datatype.New()
	}
	if existing, _ := serviceConfig.Parameters[manager.ManagerPublicKeyParam].(string); existing != mgrPublicKey {
		serviceConfig.Parameters[manager.ManagerPublicKeyParam] = mgrPublicKey
		if err := tp.SetService(serviceConfig); err != nil {
			return nil, fmt.Errorf("topology.SetService('%s') store public key: %w", serviceConfig.Name, err)
		}
	}

	depServiceURLs := make(map[string]struct{})

	for _, dep := range serviceConfig.HandlerDeps {
		for _, u := range dep.Proxies {
			link, err := tp.GetLink(u)
			if err != nil {
				return nil, fmt.Errorf("topology.GetLink('%s'): %w", u, err)
			}
			depServiceURLs[link] = struct{}{}
		}
		for _, u := range dep.Extensions {
			link, err := tp.GetLink(u)
			if err != nil {
				return nil, fmt.Errorf("topology.GetLink('%s'): %w", u, err)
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
					return nil, fmt.Errorf("topology.GetLink('%s'): %w", u, err)
				}
				depServiceURLs[link] = struct{}{}
			}
			for _, u := range dep.Extensions {
				link, err := tp.GetLink(u)
				if err != nil {
					return nil, fmt.Errorf("topology.GetLink('%s'): %w", u, err)
				}
				depServiceURLs[link] = struct{}{}
			}
		}
	}
	notAddedLinks := make([]string, 0)
	for svcURL := range depServiceURLs {
		mushroomURL, err := mushroom.Parse(svcURL)
		if err != nil {
			return nil, fmt.Errorf("mushroom.Parse(%q): %w", svcURL, err)
		}
		depService, err := tp.Service(mushroomURL.AsDereference().String())
		if err != nil {
			if errors.Is(err, config.ErrServiceNotFound) {
				notAddedLinks = append(notAddedLinks, svcURL)
				continue
			}
			return nil, fmt.Errorf("topology.Service('%s'): %w", svcURL, err)
		}
		if !mushroom.IsAllowedPublicKeyMismatch(&depService, managerLink, serviceURL.ResourcePublicKey()) {
			continue
		}
		mushroom.AddAllowedPublicKey(&depService, managerLink, serviceURL.ResourcePublicKey())
		if err := tp.SetService(depService); err != nil {
			return nil, fmt.Errorf("topology.SetService('%s'): %w", depService.Name, err)
		}
	}

	return notAddedLinks, nil
}

// acceptMissingProtocolLinks allows a protocol-order skip only when that full link
// was already recorded in notAddedLinks. Any other missing link is an error.
func acceptMissingProtocolLinks(missing []string, notAddedLinks []string) error {
	for _, link := range missing {
		if containsString(notAddedLinks, link) {
			continue
		}
		return fmt.Errorf("dependency %q is not in the topology", link)
	}
	return nil
}

// validateServiceDeps checks handler dependencies and command dependencies
// against the routes registered on the running service.
// A handler dep's name is a handler category and this handler must exist. A command dep's name is a route command.
func validateServiceDeps(svc Service, topologyConnection *TopologyConnection, serviceURL mushroom.TopologyURL) error {
	if svc == nil {
		return fmt.Errorf("service is nil")
	}
	serviceConfig, err := topologyConnection.topology().Service(serviceURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", serviceURL.AsDereference().String(), err)
	}

	for i := range serviceConfig.HandlerDeps {
		dep := &serviceConfig.HandlerDeps[i]
		if _, err := serviceConfig.HandlerByCategory(dep.Name); err != nil {
			return fmt.Errorf("handler dep %q: category handler dep addressing doesn't exist: %w", dep.Name, err)
		}
	}

	for _, variant := range serviceConfig.Handlers {
		handler, ok := handlerIndependentForDeps(variant)
		if !ok || len(handler.CommandDeps) == 0 {
			continue
		}
		commands, err := svc.getRoutes(&serviceConfig, &config.DepService{Name: handler.Category})
		if err != nil {
			return fmt.Errorf("handler %q commands: %w", handler.Category, err)
		}
		for _, dep := range handler.CommandDeps {
			// Handler-dep hops already use the * command. A command dep names one route.
			if dep.Name == message.Any || dep.Name == "*" {
				return fmt.Errorf("handler %q command dep %q: command dep can't be * command", handler.Category, dep.Name)
			}
			if !containsString(commands, dep.Name) {
				return fmt.Errorf("handler %q command dep %q does not refer to a route", handler.Category, dep.Name)
			}
		}
	}

	return nil
}

// npacRegisterOutbounds registers every handler-dep, command-dep, and service-manager facade with npac
// so nested handler calls can resolve outbound CURVE keys and control endpoints.
//
// Doesn't registers manager related outbounds
func npacRegisterOutbounds(topologyConnection *TopologyConnection, serviceURL mushroom.TopologyURL) error {
	serviceConfig, err := topologyConnection.topology().Service(serviceURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", serviceURL.AsDereference().String(), err)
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
		endpoint, publicKey, err := getEndpointAndPublicKey(topologyConnection, facadeURL)
		if err != nil {
			return fmt.Errorf("getEndpointAndPublicKey(%s): %w", facadeURL, err)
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
		err = registerFacade(managerMushroomURL.String())
		if err != nil {
			return fmt.Errorf("registerFacade(%s): %w", managerMushroomURL.String(), err)
		}
		return nil
	}

	serviceMissing := func(err error) bool {
		if err == nil {
			return false
		}
		if errors.Is(err, config.ErrServiceNotFound) {
			return true
		}
		return strings.Contains(err.Error(), config.ErrServiceNotFound.Error())
	}

	for _, dep := range serviceConfig.HandlerDeps {
		for _, proxy := range dep.Proxies {
			link, err := topologyConnection.topology().GetLink(proxy)
			if err != nil {
				if serviceMissing(err) {
					continue
				}
				return fmt.Errorf("topology.GetLink('%s'): %w", proxy, err)
			}
			proxyMushroomURL, err := mushroom.Parse(link)
			if err != nil {
				return fmt.Errorf("mushroom.Parse(%q): %w", link, err)
			}
			facadeURL, err := topologyConnection.topology().GetProxyFacade(proxyMushroomURL.AsDereference().String())
			if err != nil {
				if serviceMissing(err) {
					continue
				}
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
			link, err := topologyConnection.topology().GetLink(extension)
			if err != nil {
				if serviceMissing(err) {
					continue
				}
				return fmt.Errorf("topology.GetLink('%s'): %w", extension, err)
			}
			extensionMushroomURL, err := mushroom.Parse(link)
			if err != nil {
				return fmt.Errorf("mushroom.Parse(%q): %w", extension, err)
			}
			facadeURL, err := topologyConnection.topology().GetProxyFacade(extensionMushroomURL.AsDereference().String())
			if err != nil {
				if serviceMissing(err) {
					continue
				}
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
		handler, ok := variant.AsIndependentHandler()
		if !ok || handler.Category == config.ServiceManagerCategory {
			continue
		}
		for _, dep := range handler.CommandDeps {
			for _, proxy := range dep.Proxies {
				link, err := topologyConnection.topology().GetLink(proxy)
				if err != nil {
					if serviceMissing(err) {
						continue
					}
					return fmt.Errorf("topology.GetLink('%s'): %w", proxy, err)
				}
				proxyMushroomURL, err := mushroom.Parse(link)
				if err != nil {
					return fmt.Errorf("mushroom.Parse(%q): %w", link, err)
				}
				facadeURL, err := topologyConnection.topology().GetProxyFacade(proxyMushroomURL.AsDereference().String(), dep.Name)
				if err != nil {
					if serviceMissing(err) {
						continue
					}
					return fmt.Errorf("GetProxyFacade(%q): %w", proxyMushroomURL.AsDereference().String(), err)
				}
				if err := registerFacade(facadeURL); err != nil {
					return fmt.Errorf("Handlers[category: %q].CommandDeps[name: %q].Proxies[%q]: %w", handler.Category, dep.Name, proxy, err)
				}
				if err := registerDepManager(facadeURL); err != nil {
					return fmt.Errorf("Handlers[category: %q].CommandDeps[name: %q].Proxies[%q] manager: %w", handler.Category, dep.Name, proxy, err)
				}
			}
			for _, extension := range dep.Extensions {
				link, err := topologyConnection.topology().GetLink(extension)
				if err != nil {
					if serviceMissing(err) {
						continue
					}
					return fmt.Errorf("topology.GetLink('%s'): %w", extension, err)
				}
				extensionMushroomURL, err := mushroom.Parse(link)
				if err != nil {
					return fmt.Errorf("mushroom.Parse(%q): %w", link, err)
				}
				facadeURL, err := topologyConnection.topology().GetProxyFacade(extensionMushroomURL.AsDereference().String(), dep.Name)
				if err != nil {
					if serviceMissing(err) {
						continue
					}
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

func getEndpointAndPublicKey(topologyConnection *TopologyConnection, facadeURL string) (message.Endpoint, string, error) {
	handlerConfig, err := topologyConnection.resolveTopologyHandler(facadeURL)
	if err != nil {
		return message.Endpoint{}, "", fmt.Errorf("resolveTopologyHandler(%q): %w", facadeURL, err)
	}
	ind, ok := handlerConfig.AsIndependentHandler()
	if !ok {
		return message.Endpoint{}, "", fmt.Errorf("facade %q is not an independent handler", facadeURL)
	}

	publicKey := ""
	mushroomURL, err := mushroom.Parse(facadeURL)
	if err != nil {
		return message.Endpoint{}, "", fmt.Errorf("mushroom.Parse(%q): %w", facadeURL, err)
	}
	depService, err := topologyConnection.topology().Service(mushroomURL.As(mushroom.SERVICE).AsDereference().String())
	if err == nil && depService.Parameters != nil {
		if pk, ok := depService.Parameters[manager.ManagerPublicKeyParam].(string); ok {
			publicKey = pk
		}
	}

	return ind.Endpoint, publicKey, nil
}

//---------------------------------------------------
//
// Helper functions
//
//---------------------------------------------------

func newHandler(handlerType config.HandlerType) (protocolHandler.Interface, error) {
	switch handlerType {
	case config.SyncReplierType:
		return protocolHandler.NewSyncReplier(), nil
	case config.ReplierType:
		return protocolHandler.NewReplier(), nil
	case config.PublisherType:
		return protocolHandler.NewPublisher(), nil
	case config.PairType:
		return protocolHandler.NewPair(), nil
	case config.WorkerType:
		return protocolHandler.NewWorker(), nil
	default:
		return nil, fmt.Errorf("unsupported handler type: %s", handlerType)
	}
}

func appendUnique(values []string, value string) []string {
	if containsString(values, value) {
		return values
	}
	return append(values, value)
}

func containsString(values []string, value string) bool {
	for _, existing := range values {
		if existing == value {
			return true
		}
	}
	return false
}
