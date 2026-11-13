package service

import (
	"errors"
	"fmt"
	"slices"

	"github.com/ahmetson/mushroom"
	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/handlers"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/topology"
	"github.com/noPerfection/topology/config"
)

// WithHardcodedTopology keeps handler topology configs set from code.
type WithHardcodedTopology struct {
	// For default path
	mushroomURL string
	// mushroomURL -> service config
	serviceConfigs map[string]config.Service
	// mushroomURL -> service parameters
	serviceParams map[string]datatype.KeyValue
	// mushroomURL -> handler configs
	handlerConfigs map[string][]config.Handler
	// mushroomURL -> deps
	handlerDeps map[string][]config.DepService
	// mushroomURL -> handler category -> deps
	commandDeps map[string]map[string][]config.DepService
	// mushroomURL -> handler category -> endpoint
	endpoints map[string]map[string]message.Endpoint
}

// NewHardcodedTopologies creates storage for code-defined topology configs.
func NewHardcodedTopologies(mushroomURL string) *WithHardcodedTopology {
	return &WithHardcodedTopology{
		mushroomURL:    mushroomURL,
		serviceConfigs: make(map[string]config.Service),
		serviceParams:  make(map[string]datatype.KeyValue),
		handlerConfigs: make(map[string][]config.Handler),
		handlerDeps:    make(map[string][]config.DepService),
		commandDeps:    make(map[string]map[string][]config.DepService),
		endpoints:      make(map[string]map[string]message.Endpoint),
	}
}

// If mushroom url is not set returns the mushroom url otherwise default one set at initiation
func (topologies *WithHardcodedTopology) resolveMushroomURL(mushroomURL ...string) (string, error) {
	if len(mushroomURL) > 1 {
		return "", fmt.Errorf("too many mushroom urls")
	}
	if len(mushroomURL) == 1 && mushroomURL[0] != "" {
		return mushroomURL[0], nil
	}
	return topologies.mushroomURL, nil
}

func serviceParentURL(mushroomURL string) []string {
	parent, ok := mushroom.ParentResourceURL(mushroomURL)
	if !ok {
		return nil
	}
	return []string{parent}
}

// SetServiceConfig stores a service config to be written into topology.
//
// On an existing service, parameters are overwritten key by key. Keys the
// hardcoded config does not set, including runtime keys such as public-key,
// stay in place. Omitting parameters does not clear them.
func (topologies *WithHardcodedTopology) SetServiceConfig(service config.Service, mushroomURL ...string) error {
	if topologies == nil {
		return fmt.Errorf("hardcoded topologies is nil")
	}
	url, err := topologies.resolveMushroomURL(mushroomURL...)
	if err != nil {
		return err
	}

	topologies.serviceConfigs[url] = service
	return nil
}

// SetServiceParams stores service parameters to merge into topology on Start.
//
// mushroomURL identifies which topology service record receives the parameters.
// It is the mushroom URL of that service — usually the service name passed to
// New or NewExt (for example "hello-world"), or a topology link such as
// "*pkg:$?var=services[name:ai]". When mushroomURL is omitted, the URL of the
// receiver is used (the name given when the service was constructed).
//
// Example — parameters for the service you constructed:
//
//	s, _ := service.New()
//	s.SetServiceParams(service.KeyValue().Set("key", "value"))
//
// Example — parameters for another service in the topology:
//
//	s.SetServiceParams(service.KeyValue().Set("api-key", "secret"), "ai")
//
// Repeated calls merge keys; a later value overrides an earlier one for the same key.
func (topologies *WithHardcodedTopology) SetServiceParams(params datatype.KeyValue, mushroomURL ...string) error {
	if topologies == nil {
		return fmt.Errorf("hardcoded topologies is nil")
	}
	if params == nil {
		return fmt.Errorf("params is nil")
	}

	url, err := topologies.resolveMushroomURL(mushroomURL...)
	if err != nil {
		return err
	}

	existing, ok := topologies.serviceParams[url]
	if !ok || existing == nil {
		existing = datatype.New()
	}
	for key, value := range params.Map() {
		existing.Set(key, value)
	}
	topologies.serviceParams[url] = existing

	return nil
}

// SetHandlerConfig stores a handler config by category for the given service.
func (topologies *WithHardcodedTopology) SetHandlerConfig(handler config.Handler, mushroomURL ...string) error {
	if topologies == nil {
		return fmt.Errorf("hardcoded topologies is nil")
	}
	baseHandler, ok := handler.AsIndependentHandler()
	if !ok {
		return fmt.Errorf("handler is not an independent handler")
	}
	if baseHandler.Category == "" {
		return fmt.Errorf("handler category is empty")
	}

	url, err := topologies.resolveMushroomURL(mushroomURL...)
	if err != nil {
		return err
	}

	handlers := topologies.handlerConfigs[url]
	for i := range handlers {
		existing, ok := handlers[i].AsIndependentHandler()
		if ok && existing.Category == baseHandler.Category {
			handlers[i] = handler
			topologies.handlerConfigs[url] = handlers
			return nil
		}
	}

	topologies.handlerConfigs[url] = append(handlers, handler)
	return nil
}

// SetCommandDeps stores command dependencies by service and handler category.
func (topologies *WithHardcodedTopology) SetCommandDeps(dep config.DepService, handlerAndMushroomURL ...string) error {
	if topologies == nil {
		return fmt.Errorf("hardcoded topologies is nil")
	}
	if len(handlerAndMushroomURL) > 2 {
		return fmt.Errorf("too many arguments, expected handler category and mushroom url")
	}
	if dep.Name == "" {
		return fmt.Errorf("dep service name is empty")
	}

	handlerCategory := handlers.DefaultHandlerCategory
	if len(handlerAndMushroomURL) > 0 && handlerAndMushroomURL[0] != "" {
		handlerCategory = handlerAndMushroomURL[0]
	}

	url := topologies.mushroomURL
	if len(handlerAndMushroomURL) > 1 && handlerAndMushroomURL[1] != "" {
		url = handlerAndMushroomURL[1]
	}

	if topologies.commandDeps[url] == nil {
		topologies.commandDeps[url] = make(map[string][]config.DepService)
	}

	deps := topologies.commandDeps[url][handlerCategory]
	for i := range deps {
		if deps[i].Name == dep.Name {
			deps[i] = dep
			topologies.commandDeps[url][handlerCategory] = deps
			return nil
		}
	}

	topologies.commandDeps[url][handlerCategory] = append(deps, dep)
	return nil
}

// SetEndpoint stores a handler endpoint by service and handler category.
func (topologies *WithHardcodedTopology) SetEndpoint(endpoint message.Endpoint, handlerAndMushroomURL ...string) error {
	if topologies == nil {
		return fmt.Errorf("hardcoded topologies is nil")
	}
	if len(handlerAndMushroomURL) > 2 {
		return fmt.Errorf("too many arguments, expected handler category and mushroom url")
	}

	handlerCategory := handlers.DefaultHandlerCategory
	if len(handlerAndMushroomURL) > 0 && handlerAndMushroomURL[0] != "" {
		handlerCategory = handlerAndMushroomURL[0]
	}

	url := topologies.mushroomURL
	if len(handlerAndMushroomURL) > 1 && handlerAndMushroomURL[1] != "" {
		url = handlerAndMushroomURL[1]
	}

	if topologies.endpoints[url] == nil {
		topologies.endpoints[url] = make(map[string]message.Endpoint)
	}
	topologies.endpoints[url][handlerCategory] = endpoint

	return nil
}

// SetHandlerDeps stores handler dependencies by service.
func (topologies *WithHardcodedTopology) SetHandlerDeps(dep config.DepService, mushroomURL ...string) error {
	if topologies == nil {
		return fmt.Errorf("hardcoded topologies is nil")
	}
	if dep.Name == "" {
		return fmt.Errorf("dep service name is empty")
	}

	url, err := topologies.resolveMushroomURL(mushroomURL...)
	if err != nil {
		return err
	}

	topologies.handlerDeps[url] = setDepService(topologies.handlerDeps[url], dep)
	return nil
}

func (topologies *WithHardcodedTopology) HasHardcodedHandlers(mushroomURL ...string) bool {
	if topologies == nil {
		return false
	}

	url := topologies.mushroomURL
	if len(mushroomURL) > 0 && mushroomURL[0] != "" {
		url = mushroomURL[0]
	}
	return len(topologies.handlerConfigs[url]) > 0
}

// ----------------------------------------------
// startup functions
// ----------------------------------------------

func (hardcoded *WithHardcodedTopology) addHardcodedServicesToTopology(tp topology.TopologyInterface) error {
	for mushroomURL, serviceConfig := range hardcoded.serviceConfigs {
		parent := serviceParentURL(mushroomURL)
		// SetService updates by service name, so live parameters are read from that
		// record. The map key can differ when SetServiceConfig omits a mushroom URL.
		lookup := serviceConfig.Name
		if lookup == "" {
			lookup = mushroomURL
		}
		existing, err := tp.Service(lookup)
		if err != nil {
			if err := tp.AddService(serviceConfig, parent...); err != nil {
				return fmt.Errorf("topology.AddService(%q): %w", mushroomURL, err)
			}
			continue
		}

		serviceConfig.Parameters = overwriteParameters(existing.Parameters, serviceConfig.Parameters)
		if err := tp.SetService(serviceConfig, parent...); err != nil {
			return fmt.Errorf("topology.SetService(%q): %w", mushroomURL, err)
		}
	}

	return nil
}

// overwriteParameters keeps live parameter keys and overwrites only the keys
// present on the hardcoded config. A nil hardcoded map leaves live parameters
// unchanged, so a SetServiceConfig that omits parameters does not rewrite them away.
func overwriteParameters(existing, hardcoded datatype.KeyValue) datatype.KeyValue {
	if hardcoded == nil {
		return existing
	}
	if existing == nil {
		return hardcoded
	}
	out := datatype.New()
	for key, value := range existing.Map() {
		out.Set(key, value)
	}
	for key, value := range hardcoded.Map() {
		out.Set(key, value)
	}
	return out
}

func (hardcoded *WithHardcodedTopology) addHardcodedHandlersToTopology(tp topology.TopologyInterface) error {
	for mushroomURL, handlers := range hardcoded.handlerConfigs {
		serviceConfig, err := tp.Service(mushroomURL)
		if err != nil {
			return fmt.Errorf("topology.Service(%q): %w", mushroomURL, err)
		}

		for _, handler := range handlers {
			if serviceConfig.Type == config.ProxyType {
				if proxyHandler, ok := handler.AsProxyHandler(); ok {
					handler = normalizeProxyHandlerOutbounds(proxyHandler)
				}
			}
			serviceConfig.SetHandler(handler, true)
		}
		if err := tp.SetService(serviceConfig, serviceParentURL(mushroomURL)...); err != nil {
			return fmt.Errorf("topology.SetService(%q): %w", mushroomURL, err)
		}
	}

	return nil
}

func (hardcoded *WithHardcodedTopology) addHardcodedHandlerDepsToTopology(tp topology.TopologyInterface) error {
	for mushroomURL, deps := range hardcoded.handlerDeps {
		serviceConfig, err := tp.Service(mushroomURL)
		if err != nil {
			return fmt.Errorf("topology.Service(%q): %w", mushroomURL, err)
		}

		for _, dep := range deps {
			serviceConfig.HandlerDeps = setDepService(serviceConfig.HandlerDeps, dep)
		}
		if err := tp.SetService(serviceConfig, serviceParentURL(mushroomURL)...); err != nil {
			return fmt.Errorf("topology.SetService(%q): %w", mushroomURL, err)
		}
	}

	return nil
}

func (hardcoded *WithHardcodedTopology) addHardcodedServiceParamsToTopology(tp topology.TopologyInterface) error {
	for mushroomURL, params := range hardcoded.serviceParams {
		if params == nil {
			continue
		}

		serviceConfig, err := tp.Service(mushroomURL)
		if err != nil {
			return fmt.Errorf("hardcoded service params for %q not found in topology: %w", mushroomURL, err)
		}

		if serviceConfig.Parameters == nil {
			serviceConfig.Parameters = datatype.New()
		}
		for key, value := range params.Map() {
			serviceConfig.Parameters.Set(key, value)
		}
		if err := tp.SetService(serviceConfig, serviceParentURL(mushroomURL)...); err != nil {
			return fmt.Errorf("topology.SetService(%q): %w", mushroomURL, err)
		}
	}

	return nil
}

func (hardcoded *WithHardcodedTopology) addHardcodedEndpointsToTopology(tp topology.TopologyInterface) error {
	for mushroomURL, endpointsByHandler := range hardcoded.endpoints {
		serviceConfig, err := tp.Service(mushroomURL)
		if err != nil {
			return fmt.Errorf("topology.Service(%q): %w", mushroomURL, err)
		}

		for handlerCategory, endpoint := range endpointsByHandler {
			handlerVariant, err := serviceConfig.HandlerByCategory(handlerCategory)
			if err != nil {
				if errors.Is(err, message.ErrNotFound) && handlerCategory == config.ServiceManagerCategory {
					handlerVariant, err = manager.DefaultManagerHandlerForService(serviceConfig)
				}
				if err != nil {
					return fmt.Errorf("topology.Service(%q).HandlerByCategory(%q): %w", mushroomURL, handlerCategory, err)
				}
			}

			serviceConfig.SetHandler(setHandlerEndpoint(handlerVariant, endpoint), true)
		}
		if err := tp.SetService(serviceConfig, serviceParentURL(mushroomURL)...); err != nil {
			return fmt.Errorf("topology.SetService(%q): %w", mushroomURL, err)
		}
	}

	return nil
}

func (hardcoded *WithHardcodedTopology) addHardcodedCommandDepsToTopology(tp topology.TopologyInterface) error {
	for mushroomURL, depsByHandler := range hardcoded.commandDeps {
		serviceConfig, err := tp.Service(mushroomURL)
		if err != nil {
			return fmt.Errorf("topology.Service(%q): %w", mushroomURL, err)
		}

		for handlerCategory, deps := range depsByHandler {
			handlerVariant, err := serviceConfig.HandlerByCategory(handlerCategory)
			if err != nil {
				return fmt.Errorf("topology.Service(%q).HandlerByCategory(%q): %w", mushroomURL, handlerCategory, err)
			}

			updatedHandler := handlerVariant
			for _, dep := range deps {
				updatedHandler = setHandlerCommandDep(updatedHandler, dep)
			}
			serviceConfig.SetHandler(updatedHandler, true)
		}
		if err := tp.SetService(serviceConfig); err != nil {
			return fmt.Errorf("topology.SetService(%q): %w", mushroomURL, err)
		}
	}

	return nil
}

// ----------------------------------------------
// helper functions
// ----------------------------------------------

func setHandlerEndpoint(handler config.Handler, endpoint message.Endpoint) config.Handler {
	if proxyHandler, ok := handler.AsProxyHandler(); ok {
		proxyHandler.Endpoint = endpoint
		return proxyHandler
	}
	if extensionHandler, ok := handler.AsExtensionHandler(); ok {
		extensionHandler.Endpoint = endpoint
		return extensionHandler
	}
	if independentHandler, ok := handler.AsIndependentHandler(); ok {
		independentHandler.Endpoint = endpoint
		return independentHandler
	}
	return handler
}

func setHandlerCommandDep(handler config.Handler, dep config.DepService) config.Handler {
	if proxyHandler, ok := handler.AsProxyHandler(); ok {
		proxyHandler.CommandDeps = setDepService(proxyHandler.CommandDeps, dep)
		return proxyHandler
	}
	if extensionHandler, ok := handler.AsExtensionHandler(); ok {
		extensionHandler.CommandDeps = setDepService(extensionHandler.CommandDeps, dep)
		return extensionHandler
	}
	if independentHandler, ok := handler.AsIndependentHandler(); ok {
		independentHandler.CommandDeps = setDepService(independentHandler.CommandDeps, dep)
		return independentHandler
	}
	return handler
}

func setDepService(deps []config.DepService, dep config.DepService) []config.DepService {
	for i := range deps {
		if deps[i].Name == dep.Name {
			deps[i].Proxies = mergeDepLinks(deps[i].Proxies, dep.Proxies)
			deps[i].Extensions = mergeDepLinks(deps[i].Extensions, dep.Extensions)
			return deps
		}
	}

	return append(deps, dep)
}

func mergeDepLinks(existing, incoming []string) []string {
	if len(incoming) == 0 {
		return existing
	}
	merged := append([]string(nil), existing...)
	for _, link := range incoming {
		if !slices.Contains(merged, link) {
			merged = append(merged, link)
		}
	}
	return merged
}
