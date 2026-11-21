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
	noPerfMushroom "github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/topology"
	"github.com/noPerfection/topology/config"
)

// TopologyConfig keeps handler topology configs set from code.
type TopologyConfig struct {
	// For default path
	serviceURL string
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
	// mushroomURL -> manager endpoint
	endpoints map[string]message.Endpoint
}

// NewTopologyConfig creates storage for code-defined topology configs.
func NewTopologyConfig(mushroomURL string) *TopologyConfig {
	return &TopologyConfig{
		serviceURL:     mushroomURL,
		serviceConfigs: make(map[string]config.Service),
		serviceParams:  make(map[string]datatype.KeyValue),
		handlerConfigs: make(map[string][]config.Handler),
		handlerDeps:    make(map[string][]config.DepService),
		commandDeps:    make(map[string]map[string][]config.DepService),
		endpoints:      make(map[string]message.Endpoint),
	}
}

// resolveServiceURL returns the explicit service identity when one is given.
// A plain service name is kept as-is. A mushroom URL must be a service link
// (a var resource path). With no argument, the identity set at construction is used.
func (tc *TopologyConfig) resolveServiceURL(serviceURL ...string) (string, error) {
	if len(serviceURL) > 1 {
		return "", fmt.Errorf("too many mushroom urls")
	}
	if len(serviceURL) == 1 && serviceURL[0] != "" {
		var soil mushroom.Soil
		hypha, err := soil.Hypha(serviceURL[0])
		if err != nil {
			return "", fmt.Errorf("mushroom.Hypha('%s'): %w", serviceURL[0], err)
		}
		parsed := noPerfMushroom.TopologyURL(hypha)
		if parsed.URL && !parsed.IsServiceExist() {
			return "", fmt.Errorf("TopologyURL('%s').IsServiceExist() false", serviceURL[0])
		}

		return serviceURL[0], nil
	}
	return tc.serviceURL, nil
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
func (tc *TopologyConfig) SetServiceConfig(service config.Service, serviceURL ...string) error {
	if tc == nil {
		return fmt.Errorf("TopologyConfig is nil")
	}

	url, err := tc.resolveServiceURL(serviceURL...)
	if err != nil {
		return err
	}

	tc.serviceConfigs[url] = service
	return nil
}

// SetServiceParams stores service parameters to merge into topology on Start.
//
// serviceURL identifies which topology service record receives the parameters.
// It is the mushroom URL of that service — usually the service name passed to
// New or NewExt (for example "hello-world"), or a topology link such as
// "*pkg:$?var=services[name:ai]". When serviceURL is omitted, the URL of the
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
func (tc *TopologyConfig) SetServiceParams(params datatype.KeyValue, serviceURL ...string) error {
	if tc == nil {
		return fmt.Errorf("TopologyConfig is nil")
	}
	if params == nil {
		return fmt.Errorf("params is nil")
	}

	url, err := tc.resolveServiceURL(serviceURL...)
	if err != nil {
		return err
	}

	existing, ok := tc.serviceParams[url]
	if !ok || existing == nil {
		existing = datatype.New()
	}
	for key, value := range params.Map() {
		existing.Set(key, value)
	}
	tc.serviceParams[url] = existing

	return nil
}

// SetHandlerConfig stores a handler config by category for the given service.
func (tc *TopologyConfig) SetHandlerConfig(handler config.Handler, serviceURL ...string) error {
	if tc == nil {
		return fmt.Errorf("TopologyConfig is nil")
	}
	baseHandler, ok := handler.AsIndependentHandler()
	if !ok {
		return fmt.Errorf("handler is not an independent handler")
	}
	if baseHandler.Category == "" {
		return fmt.Errorf("handler category is empty")
	}

	url, err := tc.resolveServiceURL(serviceURL...)
	if err != nil {
		return err
	}

	handlers := tc.handlerConfigs[url]
	for i := range handlers {
		existing, ok := handlers[i].AsIndependentHandler()
		if ok && existing.Category == baseHandler.Category {
			handlers[i] = handler
			tc.handlerConfigs[url] = handlers
			return nil
		}
	}

	tc.handlerConfigs[url] = append(handlers, handler)
	return nil
}

// SetCommandDeps stores command dependencies by service and handler category.
func (tc *TopologyConfig) SetCommandDeps(dep config.DepService, handlerCategoryAndServiceURL ...string) error {
	if tc == nil {
		return fmt.Errorf("TopologyConfig is nil")
	}
	if len(handlerCategoryAndServiceURL) > 2 {
		return fmt.Errorf("too many arguments, expected handler category and mushroom url")
	}
	if dep.Name == "" {
		return fmt.Errorf("dep service name is empty")
	}

	handlerCategory := handlers.DefaultHandlerCategory
	if len(handlerCategoryAndServiceURL) > 0 && handlerCategoryAndServiceURL[0] != "" {
		handlerCategory = handlerCategoryAndServiceURL[0]
	}

	url := tc.serviceURL
	if len(handlerCategoryAndServiceURL) > 1 && handlerCategoryAndServiceURL[1] != "" {
		var err error
		url, err = tc.resolveServiceURL(handlerCategoryAndServiceURL[1])
		if err != nil {
			return fmt.Errorf("TopologyConfig.resolveServiceURL('%s'): %w", handlerCategoryAndServiceURL[1], err)
		}
	}

	if tc.commandDeps[url] == nil {
		tc.commandDeps[url] = make(map[string][]config.DepService)
	}

	deps := tc.commandDeps[url][handlerCategory]
	for i := range deps {
		if deps[i].Name == dep.Name {
			deps[i] = dep
			tc.commandDeps[url][handlerCategory] = deps
			return nil
		}
	}

	tc.commandDeps[url][handlerCategory] = append(deps, dep)
	return nil
}

// SetManagerEndpoint stores the service manager endpoint.
func (tc *TopologyConfig) SetManagerEndpoint(endpoint message.Endpoint, serviceURL ...string) error {
	if tc == nil {
		return fmt.Errorf("TopologyConfig is nil")
	}

	url, err := tc.resolveServiceURL(serviceURL...)
	if err != nil {
		return err
	}
	tc.endpoints[url] = endpoint

	return nil
}

// SetHandlerDeps stores handler dependencies by service.
func (tc *TopologyConfig) SetHandlerDeps(dep config.DepService, serviceURL ...string) error {
	if tc == nil {
		return fmt.Errorf("TopologyConfig is nil")
	}
	if dep.Name == "" {
		return fmt.Errorf("dep service name is empty")
	}

	url, err := tc.resolveServiceURL(serviceURL...)
	if err != nil {
		return err
	}

	tc.handlerDeps[url] = mergeDepService(tc.handlerDeps[url], dep)
	return nil
}

// ----------------------------------------------
// startup functions
// ----------------------------------------------

// addServiceConfigs adds the services missing in the topology.
// Returns the full Mushroom links of the added services.
//
// When the service is already present (for example a topology stub with placeholder
// endpoints), handlers from SetServiceConfig overwrite by category so Start binds the
// real endpoints from code rather than the stub.
func (tc *TopologyConfig) addServiceConfigs(tp topology.TopologyInterface) (map[string]struct{}, error) {
	added := make(map[string]struct{})
	for serviceURL, serviceConfig := range tc.serviceConfigs {
		parent := serviceParentURL(serviceURL)
		// SetService updates by service name, so live parameters are read from that
		// record. The map key can differ when SetServiceConfig omits a mushroom URL.
		lookup := serviceConfig.Name
		if lookup == "" {
			lookup = serviceURL
		}
		existing, err := tp.Service(lookup)
		if err == nil {
			if err := applyHardcodedHandlers(tp, lookup, existing, serviceConfig); err != nil {
				return nil, err
			}
			continue
		}
		if !errors.Is(err, config.ErrServiceNotFound) {
			return nil, fmt.Errorf("topology.Service(%q): %w", lookup, err)
		}
		link, err := tp.AddService(serviceConfig, parent...)
		if err != nil {
			return nil, fmt.Errorf("topology.AddService(%q): %w", serviceURL, err)
		}
		added[link] = struct{}{}
	}

	return added, nil
}

// applyHardcodedHandlers writes SetServiceConfig handlers onto an existing topology
// service. Parameters and other live fields on existing are left alone.
func applyHardcodedHandlers(tp topology.TopologyInterface, lookup string, existing, hardcoded config.Service) error {
	if len(hardcoded.Handlers) == 0 {
		return nil
	}
	updated := false
	for _, handler := range hardcoded.Handlers {
		if existing.Type == config.ProxyType {
			if proxyHandler, ok := handler.AsProxyHandler(); ok {
				if proxyHandler.Outbounds == nil {
					proxyHandler.Outbounds = map[string][]string{}
				}
				handler = proxyHandler
			}
		}
		existing.SetHandler(handler, true)
		updated = true
	}
	if !updated {
		return nil
	}
	if err := tp.SetService(existing, serviceParentURL(lookup)...); err != nil {
		return fmt.Errorf("topology.SetService(%q): %w", lookup, err)
	}
	return nil
}

// addHandlerConfigs adds handlers missing on their services.
// Returns the full handler links of the handlers it added.
func (tc *TopologyConfig) addHandlerConfigs(tp topology.TopologyInterface) (map[string]struct{}, error) {
	added := make(map[string]struct{})
	for serviceURL, handlers := range tc.handlerConfigs {
		serviceConfig, err := tp.Service(serviceURL)
		if err != nil {
			return nil, fmt.Errorf("topology.Service(%q): %w", serviceURL, err)
		}
		serviceLink, err := tp.GetLink(serviceURL)
		if err != nil {
			return nil, fmt.Errorf("topology.GetLink(%q): %w", serviceURL, err)
		}
		updated := false
		for _, handler := range handlers {
			handlerI, ok := handler.AsIndependentHandler()
			if !ok {
				return nil, fmt.Errorf("handler as independent failed, check the configs")
			}
			_, err := serviceConfig.HandlerByCategory(handlerI.Category)
			if errors.Is(err, message.ErrNotFound) {
				if serviceConfig.Type == config.ProxyType {
					if proxyHandler, ok := handler.AsProxyHandler(); ok {
						if proxyHandler.Outbounds == nil {
							proxyHandler.Outbounds = map[string][]string{}
						}
						handler = proxyHandler
					}
				}
				updated = true
				serviceConfig.SetHandler(handler, true)
				handlerURL, _ := noPerfMushroom.As(serviceLink, handlerI.Category)
				added[handlerURL.String()] = struct{}{}
			}
		}
		if updated {
			if err := tp.SetService(serviceConfig, serviceParentURL(serviceURL)...); err != nil {
				return nil, fmt.Errorf("topology.SetService(%q): %w", serviceURL, err)
			}
		}
	}

	return added, nil
}

func (tc *TopologyConfig) addHandlerDeps(tp topology.TopologyInterface) error {
	for serviceURL, deps := range tc.handlerDeps {
		serviceConfig, err := tp.Service(serviceURL)
		if err != nil {
			return fmt.Errorf("topology.Service(%q): %w", serviceURL, err)
		}

		updated := false
		for _, dep := range deps {
			var depUpdated bool
			serviceConfig.HandlerDeps, depUpdated = addDepService(serviceConfig.HandlerDeps, dep)
			updated = updated || depUpdated
		}
		if updated {
			if err := tp.SetService(serviceConfig, serviceParentURL(serviceURL)...); err != nil {
				return fmt.Errorf("topology.SetService(%q): %w", serviceURL, err)
			}
		}
	}

	return nil
}

func (tc *TopologyConfig) addServiceParams(tp topology.TopologyInterface) error {
	for serviceURL, params := range tc.serviceParams {
		if params == nil {
			continue
		}

		serviceConfig, err := tp.Service(serviceURL)
		if err != nil {
			return fmt.Errorf("hardcoded service params for %q not found in topology: %w", serviceURL, err)
		}

		if serviceConfig.Parameters == nil {
			serviceConfig.Parameters = datatype.New()
		}
		updated := false
		for key, value := range params.Map() {
			if serviceConfig.Parameters.Exist(key) {
				continue
			}

			serviceConfig.Parameters.Set(key, value)
			updated = true
		}
		if updated {
			if err := tp.SetService(serviceConfig, serviceParentURL(serviceURL)...); err != nil {
				return fmt.Errorf("topology.SetService(%q): %w", serviceURL, err)
			}
		}
	}

	return nil
}

// addManagerEndpoint adds the default manager handler when the service has none.
// A service that already has a manager handler is left unchanged.
func (tc *TopologyConfig) addManagerEndpoint(tp topology.TopologyInterface) error {
	for serviceURL, endpoint := range tc.endpoints {
		serviceConfig, err := tp.Service(serviceURL)
		if err != nil {
			return fmt.Errorf("topology.Service(%q): %w", serviceURL, err)
		}

		_, err = serviceConfig.HandlerByCategory(config.ServiceManagerCategory)
		if err == nil {
			continue
		}
		if !errors.Is(err, message.ErrNotFound) {
			return fmt.Errorf("topology.Service(%q).HandlerByCategory(%q): %w", serviceURL, config.ServiceManagerCategory, err)
		}

		handler, err := manager.DefaultManagerHandlerForService(serviceConfig)
		if err != nil {
			return fmt.Errorf("manager.DefaultManagerHandlerForService(%q): %w", serviceURL, err)
		}
		if independentHandler, ok := handler.AsIndependentHandler(); ok {
			independentHandler.Endpoint = endpoint
			handler = independentHandler
		}
		serviceConfig.SetHandler(handler, true)
		if err := tp.SetService(serviceConfig, serviceParentURL(serviceURL)...); err != nil {
			return fmt.Errorf("topology.SetService(%q): %w", serviceURL, err)
		}
	}

	return nil
}

func (tc *TopologyConfig) addCommandDeps(tp topology.TopologyInterface) error {
	for mushroomURL, depsByHandler := range tc.commandDeps {
		serviceConfig, err := tp.Service(mushroomURL)
		if err != nil {
			return fmt.Errorf("topology.Service(%q): %w", mushroomURL, err)
		}

		updated := false
		for handlerCategory, deps := range depsByHandler {
			handlerVariant, err := serviceConfig.HandlerByCategory(handlerCategory)
			if err != nil {
				return fmt.Errorf("topology.Service(%q).HandlerByCategory(%q): %w", mushroomURL, handlerCategory, err)
			}

			updatedHandler := handlerVariant
			handlerUpdated := false
			for _, dep := range deps {
				var depUpdated bool
				updatedHandler, depUpdated = setHandlerCommandDep(updatedHandler, dep)
				handlerUpdated = handlerUpdated || depUpdated
			}
			if handlerUpdated {
				serviceConfig.SetHandler(updatedHandler, true)
				updated = true
			}
		}
		if updated {
			if err := tp.SetService(serviceConfig); err != nil {
				return fmt.Errorf("topology.SetService(%q): %w", mushroomURL, err)
			}
		}
	}

	return nil
}

// ----------------------------------------------
// helper functions
// ----------------------------------------------

func setHandlerCommandDep(handler config.Handler, dep config.DepService) (config.Handler, bool) {
	if proxyHandler, ok := handler.AsProxyHandler(); ok {
		deps, updated := addDepService(proxyHandler.CommandDeps, dep)
		proxyHandler.CommandDeps = deps
		return proxyHandler, updated
	}
	if extensionHandler, ok := handler.AsExtensionHandler(); ok {
		deps, updated := addDepService(extensionHandler.CommandDeps, dep)
		extensionHandler.CommandDeps = deps
		return extensionHandler, updated
	}
	if independentHandler, ok := handler.AsIndependentHandler(); ok {
		deps, updated := addDepService(independentHandler.CommandDeps, dep)
		independentHandler.CommandDeps = deps
		return independentHandler, updated
	}
	return handler, false
}

// mergeDepService merges proxy and extension links into a dependency with the same name.
// SetHandlerDeps uses it while configs are still being collected.
func mergeDepService(deps []config.DepService, dep config.DepService) []config.DepService {
	for i := range deps {
		if deps[i].Name == dep.Name {
			proxies := mergeDepLinks(deps[i].Proxies, dep.Proxies)
			extensions := mergeDepLinks(deps[i].Extensions, dep.Extensions)
			if len(proxies) == len(deps[i].Proxies) && len(extensions) == len(deps[i].Extensions) {
				return deps
			}
			deps[i].Proxies = proxies
			deps[i].Extensions = extensions
			return deps
		}
	}

	return append(deps, dep)
}

// addDepService appends a dependency that is not already present.
// A dependency whose proxies or extensions are already set is left unchanged.
func addDepService(deps []config.DepService, dep config.DepService) ([]config.DepService, bool) {
	for i := range deps {
		if deps[i].Name != dep.Name {
			continue
		}
		if len(deps[i].Proxies) > 0 || len(deps[i].Extensions) > 0 {
			return deps, false
		}
		if len(dep.Proxies) == 0 && len(dep.Extensions) == 0 {
			return deps, false
		}
		deps[i].Proxies = append([]string(nil), dep.Proxies...)
		deps[i].Extensions = append([]string(nil), dep.Extensions...)
		return deps, true
	}

	return append(deps, dep), true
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
