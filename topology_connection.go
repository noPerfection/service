package service

import (
	"errors"
	"fmt"
	"time"

	ahmetsonMushroom "github.com/ahmetson/mushroom"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/topology"
	"github.com/noPerfection/topology/config"
)

const TopologyParamFilepath = "filepath"

// TopologyConnection keeps all necessary parameters of the topology connection service.
// Topology is its own noPerfection handler. Call handler directly when handler not started.
// Otherwise, use topologyClient to call topology, so it avoids the data race.
//
// Used by the services.
type TopologyConnection struct {
	topologyConfigPath string
	topologyHandler    *topology.Handler // topology handles the configuration and dependencies
	topologyClient     *topology.Client
}

func newTopologyConnection() *TopologyConnection {
	topologyConnection := &TopologyConnection{
		topologyHandler: nil,
		topologyClient:  nil,
	}
	return topologyConnection
}

// SetTopologyParams configures the local topology handler before Start.
// Supported keys: "filepath" — topology JSON path (default DefaultConfigPath).
func (topologyConnection *TopologyConnection) SetTopologyParams(params map[string]any) error {
	if params == nil {
		params = map[string]any{}
	}
	for key := range params {
		if key != TopologyParamFilepath {
			return fmt.Errorf("unsupported topology param %q", key)
		}
	}
	configPath := DefaultConfigPath
	if v, ok := params[TopologyParamFilepath]; ok && v != nil {
		filepath, ok := v.(string)
		if !ok {
			return fmt.Errorf("topology param %q must be string", TopologyParamFilepath)
		}
		if filepath != "" {
			configPath = filepath
		}
	}
	topologyConnection.topologyConfigPath = configPath
	return nil
}

func (topologyConnection *TopologyConnection) topology() topology.TopologyInterface {
	if topologyConnection == nil {
		return nil
	}
	if topologyConnection.topologyClient != nil {
		return topologyConnection.topologyClient
	}
	return topologyConnection.topologyHandler
}

// setupTopologyConnection starts the topology handler when it is down and sets the client.
// The bool is true when this call created the handler and therefore owns it.
func (topologyConnection *TopologyConnection) setupTopologyConnection() (bool, error) {
	running, err := topologyConnection.isTopologyHandlerRunning()
	if err != nil {
		return false, fmt.Errorf("isTopologyHandlerRunning: %w", err)
	}
	owned := false
	if !running {
		configPath := DefaultConfigPath
		if topologyConnection.topologyConfigPath != "" {
			configPath = topologyConnection.topologyConfigPath
		}
		h, err := topology.NewHandler(configPath, substratesForTopology()...)
		if err != nil {
			return false, fmt.Errorf("topology.NewHandler: %w", err)
		}
		topologyConnection.topologyHandler = h
		owned = true
	}

	if topologyConnection.topologyHandler != nil {
		if err := topologyConnection.topologyHandler.Start(); err != nil {
			return false, fmt.Errorf("topologyHandler.Start(): %w", err)
		}
	}
	if err := topologyConnection.ensureTopologyClient(); err != nil {
		return false, fmt.Errorf("ensureTopologyClient: %w", err)
	}

	return owned, nil
}

// registerManagerSubstrate adds this service's ara substrate to the topology handler.
// The owner passes its handler. A service that joined a handler already running in
// this process uses that serving handler, so each manager keeps its own variant.
func registerManagerSubstrate(owner *topology.Handler, load func() (ahmetsonMushroom.Substrate, error)) error {
	substrate, subErr := load()
	if subErr != nil {
		return fmt.Errorf("manager.GetSubstrate: %w", subErr)
	}
	target := owner
	if target == nil {
		target = topology.ServingHandler()
	}
	if target == nil {
		return fmt.Errorf("topology handler is not running")
	}
	if err := target.AddSubstrate(substrate); err != nil {
		return fmt.Errorf("topologyHandler.AddSubstrate: %w", err)
	}
	return nil
}

func (topologyConnection *TopologyConnection) isTopologyHandlerRunning() (bool, error) {
	if topologyConnection.topologyClient != nil {
		return true, nil
	}
	probe, err := topology.NewClient()
	defer probe.Close()
	if err != nil {
		return false, fmt.Errorf("topology.NewClient: %w", err)
	}
	probe.Timeout(50 * time.Millisecond)
	probe.Attempt(1)
	running, err := probe.IsRunning()
	if err != nil {
		if errors.Is(err, message.ErrReqTimeout) {
			return false, nil
		}
		return false, fmt.Errorf("topologyClient.IsRunning: %w", err)
	}
	return running, nil
}

func (topologyConnection *TopologyConnection) ensureTopologyClient() error {
	if topologyConnection == nil || topologyConnection.topologyClient != nil {
		return nil
	}
	client, err := topology.NewClient()
	if err != nil {
		return fmt.Errorf("topology.NewClient: %w", err)
	}
	topologyConnection.topologyClient = client
	return nil
}

// resolveTopologyHandler resolves a service or handler topology URL to handler config.
// When category=manager is requested but not defined in topology, the default manager
// endpoint for the service type is used.
func (topologyConnection *TopologyConnection) resolveTopologyHandler(url string) (config.Handler, error) {
	mushroomURL, err := mushroom.Parse(url)
	if err != nil {
		return nil, fmt.Errorf("mushroom.Parse(%q): %w", url, err)
	}
	tp := topologyConnection.topology()
	category := mushroomURL.HandlerLink().HandlerCategory()
	serviceURL := mushroomURL.As(mushroom.SERVICE).AsDereference().String()

	if !mushroomURL.IsHandlerExist() {
		service, err := tp.Service(serviceURL)
		if err != nil {
			return nil, fmt.Errorf("topology.Service(%q): %w", mushroomURL, err)
		}
		return service.HandlerByCategory(category)
	}

	handler, err := tp.Handler(mushroomURL.As(mushroom.HANDLER).AsDereference().String())
	if err == nil {
		return handler, nil
	}
	if category != config.ServiceManagerCategory {
		return nil, fmt.Errorf("topology.Handler(%q): %w", mushroomURL, err)
	}

	service, svcErr := tp.Service(serviceURL)
	if svcErr != nil {
		return nil, fmt.Errorf("topology.Service(%q): %w", mushroomURL, svcErr)
	}
	endpoint, epErr := manager.ManagerEndpointForService(service)
	if epErr != nil {
		return nil, epErr
	}
	return config.IndependentHandler{
		Type:     config.ReplierType,
		Category: config.ServiceManagerCategory,
		Endpoint: endpoint,
	}, nil
}

func (topologyConnection *TopologyConnection) closeTopologyClient() error {
	if topologyConnection.topologyClient != nil {
		_ = topologyConnection.topologyClient.Close()
		topologyConnection.topologyClient = nil
	}
	return nil
}
