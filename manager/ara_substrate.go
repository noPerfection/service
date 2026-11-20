package manager

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/ahmetson/mushroom"
	"github.com/noPerfection/protocol/message"
	svcmushroom "github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/topology"
	"github.com/noPerfection/topology/config"
)

// AraManagerSubstrateURL is the manager substrate pattern.
// Protocol ara, package noPerf, module manager.
//
// A service link looks like:
//
//	pkg:ara/noPerf#manager?var=services[name:missing-proxy]&endpoint.id=localhost&endpoint.port=8000&public-key=<public-key>
//
// Mushroom treats endpoint=(...) as a lambda, so the endpoint is two parameters.
const AraManagerSubstrateURL = "pkg:ara/noPerf#manager"

// GetSubstrate returns the substrate this manager registers with topology.
// The manager must be running. The substrate URL carries this manager's endpoint
// so a shared topology handler can keep one variant per service.
func (m *Manager) GetSubstrate() (mushroom.Substrate, error) {
	if m == nil || !m.Running() {
		return nil, fmt.Errorf("ara substrate: manager is not running")
	}
	return newAraSubstrate(m.NodeHandshake, m.Endpoint())
}

// GetSubstrate returns the substrate this proxy manager registers with topology.
// The manager must be running. The substrate URL carries this manager's endpoint
// so a shared topology handler can keep one variant per service.
func (m *ProxyManager) GetSubstrate() (mushroom.Substrate, error) {
	if m == nil || !m.Running() {
		return nil, fmt.Errorf("ara substrate: manager is not running")
	}
	return newAraSubstrate(m.NodeHandshake, m.Endpoint())
}

func newAraSubstrate(node *NodeHandshake, endpoint message.Endpoint) (mushroom.Substrate, error) {
	if node == nil {
		return nil, fmt.Errorf("ara substrate: manager is not running")
	}
	if endpoint.Id == "" {
		return nil, fmt.Errorf("ara substrate: manager endpoint id is empty")
	}
	raw := fmt.Sprintf("%s?endpoint.id=%s&endpoint.port=%d",
		AraManagerSubstrateURL, url.QueryEscape(endpoint.Id), endpoint.Port)
	var soil mushroom.Soil
	hypha, err := soil.Hypha(raw)
	if err != nil {
		return nil, fmt.Errorf("soil.Hypha(%q): %w", raw, err)
	}
	base, err := soil.Hypha(AraManagerSubstrateURL)
	if err != nil {
		return nil, fmt.Errorf("soil.Hypha(%q): %w", AraManagerSubstrateURL, err)
	}
	return &araSubstrate{url: hypha, base: base, node: node}, nil
}

type araSubstrate struct {
	url  mushroom.Hypha
	base mushroom.Hypha
	node *NodeHandshake
}

var _ mushroom.Substrate = (*araSubstrate)(nil)

func (s *araSubstrate) MushroomURL() string {
	return s.url.String()
}

func (s *araSubstrate) Forage(target mushroom.Hypha) (any, error) {
	if !s.base.Satisfies(target) {
		return nil, fmt.Errorf("ara substrate: forage URL %q does not satisfy %q", target.String(), AraManagerSubstrateURL)
	}
	return "manager", nil
}

func (s *araSubstrate) Sow(url mushroom.Hypha, data any) error {
	return fmt.Errorf("ara substrate: sow is not supported")
}

func (s *araSubstrate) Digest(url mushroom.Hypha, data any, soil *mushroom.Soil) (mushroom.Mycelium, error) {
	if !url.URL || url.Dereference {
		return nil, fmt.Errorf("ara substrate: digest URL must be a link")
	}
	if !s.base.Satisfies(url) {
		return nil, fmt.Errorf("ara substrate: digest URL %q does not satisfy %q", url.String(), AraManagerSubstrateURL)
	}
	module, ok := data.(string)
	if !ok || module != "manager" {
		return nil, fmt.Errorf("ara substrate: unsupported digest data %T", data)
	}
	return &araMycelium{
		url:       s.url,
		soil:      soil,
		substrate: s,
		node:      s.node,
	}, nil
}

type araMycelium struct {
	url       mushroom.Hypha
	soil      *mushroom.Soil
	substrate *araSubstrate
	node      *NodeHandshake
}

var _ mushroom.Mycelium = (*araMycelium)(nil)

func (mycelium *araMycelium) MushroomURL() string { return mycelium.url.String() }

func (mycelium *araMycelium) MyceliumURL() mushroom.Hypha { return mycelium.url }

func (mycelium *araMycelium) Soil() *mushroom.Soil { return mycelium.soil }

func (mycelium *araMycelium) Substrate() *mushroom.Substrate {
	var substrate mushroom.Substrate = mycelium.substrate
	return &substrate
}

func (mycelium *araMycelium) Mineralize() (any, error) {
	return "{\"services\":[]}", nil
}

func (mycelium *araMycelium) Link(path string) (string, error) {
	hypha, err := mycelium.soil.Hypha(path, mycelium.url)
	if err != nil {
		return "", err
	}
	if hypha.Dereference {
		return "", fmt.Errorf("ara substrate: link cannot contain a dereference")
	}
	if !hypha.URL {
		return path, nil
	}
	if !mycelium.url.Satisfies(hypha) {
		return "", fmt.Errorf("ara substrate: link %q does not satisfy %q", hypha.String(), AraManagerSubstrateURL)
	}
	return hypha.String(), nil
}

func (mycelium *araMycelium) Fruit(value any) (any, error) {
	switch typed := value.(type) {
	case string:
		hypha, err := mycelium.soil.Hypha(typed, mycelium.url)
		if err != nil || !hypha.URL || !hypha.Dereference {
			return typed, nil
		}
		return mycelium.Spore(typed)
	case map[string]any:
		clone := make(map[string]any, len(typed))
		for key, item := range typed {
			fruited, err := mycelium.Fruit(item)
			if err != nil {
				return nil, err
			}
			clone[key] = fruited
		}
		return clone, nil
	case []any:
		clone := make([]any, len(typed))
		for i, item := range typed {
			fruited, err := mycelium.Fruit(item)
			if err != nil {
				return nil, err
			}
			clone[i] = fruited
		}
		return clone, nil
	default:
		return value, nil
	}
}

func (mycelium *araMycelium) Spore(path string) (any, error) {
	// Resolve the path, loading any unrecognized mycelia referenced by
	// dereference lambdas. Each iteration loads one mycelium and retries, so
	// paths with multiple unloaded lambdas are handled progressively.
	var hypha mushroom.Hypha
	for {
		var err error
		hypha, err = mycelium.soil.Hypha(path, mycelium.url)
		if err == nil {
			break
		}
		var unrecognized *mushroom.ErrUnrecognizedMycelium
		if !errors.As(err, &unrecognized) {
			return nil, err
		}
		if _, germinateErr := mycelium.soil.Germinate(unrecognized.Hypha, unrecognized.Substrate); germinateErr != nil {
			return nil, fmt.Errorf("ara substrate: spore %q: %w", path, germinateErr)
		}
		// Colony is now registered; retry soil.Hypha.
	}
	if !hypha.URL {
		return path, nil
	}
	if !hypha.Dereference {
		return nil, fmt.Errorf("ara substrate: spore requires a dereference URL, got link %q", path)
	}
	if hypha.DereferenceType != mushroom.DereferenceTypeResource {
		return nil, fmt.Errorf("ara substrate: spore requires a resource dereference, got %q", hypha.DereferenceType)
	}
	if hypha.ResourceKind != mushroom.ResourceKindVar {
		return nil, fmt.Errorf("ara substrate: unsupported resource kind %q", hypha.ResourceKind)
	}

	colony, substrate, recognizeErr := mycelium.soil.Recognize(hypha)
	if recognizeErr != nil {
		// This colony's URL names one manager endpoint. A link to another manager
		// does not select it. Read that link from this node: ownService when the
		// endpoint is ours, otherwise open that manager.
		if mycelium.substrate != nil && mycelium.substrate.base.Satisfies(hypha) {
			return mycelium.lookup(hypha)
		}
		return nil, fmt.Errorf("ara substrate: spore %q: %w", path, recognizeErr)
	}

	// This mycelium owns the URL — look up directly in our own data.
	if colony == mycelium {
		return mycelium.lookup(hypha)
	}

	// A different colony is loaded — delegate to it.
	if colony != nil {
		return colony.Spore(path)
	}

	// No loaded colony — germinate on demand, then delegate.
	m, germinateErr := mycelium.soil.Germinate(hypha, substrate)
	if germinateErr != nil {
		return nil, fmt.Errorf("ara substrate: spore %q: %w", path, germinateErr)
	}
	return m.Spore(path)
}

func (mycelium *araMycelium) lookup(hypha mushroom.Hypha) (any, error) {
	serviceName, err := serviceNameFromHypha(hypha)
	if err != nil {
		return nil, err
	}
	endpointID, port, publicKey := endpointFromHypha(hypha)

	// The ara URL names this process when its endpoint is this node's manager handler.
	// Read the service from our topology instead of opening a manager connection to ourselves.
	if record, ok, err := mycelium.ownService(serviceName, endpointID, port); ok || err != nil {
		if err != nil {
			return nil, fmt.Errorf("araMycelium.ownService(%q): %w", mycelium.node.serviceURL.String(), err)
		}
		return record, nil
	}

	record, err := mycelium.fetch(serviceName, endpointID, port, publicKey)
	if err != nil {
		if managerUnreachable(err) {
			return nil, fmt.Errorf("service %q not found: %w", serviceName, err)
		}
		return nil, err
	}
	return record, nil
}

// ownService returns the topology record when endpointID and port are this node's manager endpoint.
func (mycelium *araMycelium) ownService(serviceName, endpointID string, port uint64) (config.Service, bool, error) {
	if mycelium.node == nil || mycelium.node.managerSelf == nil || !mycelium.node.managerSelf.Running() {
		return config.Service{}, false, nil
	}
	// A fresh client: this spore may already be inside a request on the manager's
	// topology client, and that client sends one request at a time.
	tp, err := topology.NewClient()
	if err != nil {
		return config.Service{}, false, fmt.Errorf("topology.NewClient: %w", err)
	}
	defer func() { _ = tp.Close() }()

	handler, err := tp.Handler(mycelium.node.serviceURL.New(config.ServiceManagerCategory).AsDereference().String())
	if err != nil {
		return config.Service{}, false, fmt.Errorf("tp.Handler('%s'): %w", mycelium.node.serviceURL.New(config.ServiceManagerCategory).AsDereference().String(), err)
	}

	managerHandler, ok := handler.AsIndependentHandler()
	if !ok {
		return config.Service{}, false, fmt.Errorf("handler.AsIndependentHandler: invalid format")
	}

	if managerHandler.Endpoint.Id != endpointID || managerHandler.Endpoint.Port != port {
		return config.Service{}, false, nil
	}

	record, err := tp.Service(serviceName)
	if err != nil {
		return config.Service{}, false, fmt.Errorf("tp.Service(%q): %w", serviceName, err)
	}

	return record, true, nil
}

func (mycelium *araMycelium) fetch(serviceName, endpointID string, port uint64, publicKey string) (config.Service, error) {
	if mycelium.node == nil {
		return config.Service{}, fmt.Errorf("ara substrate: manager is not set")
	}
	client, err := mycelium.node.managerClientFor(serviceName, endpointID, port, publicKey)
	if err != nil {
		return config.Service{}, err
	}
	timeout := client.GetTimeout()
	attempt := client.GetAttempt()
	client.Timeout(topology.DefaultTimeout)
	client.Attempt(1)
	defer func() {
		client.Timeout(timeout)
		client.Attempt(attempt)
	}()
	record, err := client.Service(serviceName)
	if err != nil {
		return config.Service{}, fmt.Errorf("manager.Service(%q): %w", serviceName, err)
	}
	return record, nil
}

func managerUnreachable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, message.ErrReqTimeout) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "timeout") || strings.Contains(msg, "connection refused") || strings.Contains(msg, "dial")
}

func serviceNameFromHypha(hypha mushroom.Hypha) (string, error) {
	for _, seg := range hypha.ResourcePath.Segments {
		if seg.Name != "services" {
			continue
		}
		for _, scalar := range seg.Scalars {
			if scalar.Key == "name" && scalar.Value != "" {
				return scalar.Value, nil
			}
		}
	}
	if len(hypha.ResourcePath.Segments) == 1 && hypha.ResourcePath.Segments[0].Name != "" && len(hypha.ResourcePath.Segments[0].Scalars) == 0 {
		return hypha.ResourcePath.Segments[0].Name, nil
	}
	return "", fmt.Errorf("ara substrate: var must name a service, got %q", hypha.ResourcePath.String())
}

func endpointFromHypha(hypha mushroom.Hypha) (string, uint64, string) {
	props := hypha.AdditionalProps
	if props == nil {
		return "", 0, ""
	}
	port, _ := strconv.ParseUint(unescapeProp(props["endpoint.port"]), 10, 64)
	publicKey := unescapeProp(props["public-key"])
	if publicKey == "" {
		publicKey = unescapeProp(props["publicKey"])
	}
	return unescapeProp(props["endpoint.id"]), port, publicKey
}

func unescapeProp(value string) string {
	if value == "" {
		return ""
	}
	decoded, err := url.QueryUnescape(value)
	if err != nil {
		return value
	}
	return decoded
}

// managerClientFor returns a secured client for serviceName in this handshake's own context.
// A missing connection is prepared from endpointID, port, and publicKey. The background
// handshake connects it. The next fetch succeeds once the status is secured.
func (m *NodeHandshake) managerClientFor(serviceName, endpointID string, port uint64, publicKey string) (*topology.Client, error) {
	if m == nil || m.managerSelf == nil || !m.managerSelf.Running() {
		return nil, fmt.Errorf("service %q not found: manager is not running", serviceName)
	}
	depURL, err := svcmushroom.Parse("*pkg:$?var=services[name:" + serviceName + "]")
	if err != nil {
		return nil, err
	}
	if m.topologyContexts == nil {
		m.topologyContexts = newTopologyContexts()
	}
	// nil topology client: canonicalizing the URL would call topology.Service while a
	// Service request may already be inside this spore.
	dep := m.topologyContexts.ensureServiceStatus(m.serviceURL.String(), depURL, nil)
	if dep == nil {
		return nil, fmt.Errorf("service %q: security not yet established", serviceName)
	}
	if dep.managerCon == nil {
		dep.managerCon = &ManagerConnection{status: NewConnectionStatus(STATUS_MANAGER_UNSET)}
	}
	if endpointID != "" {
		dep.managerCon.endpoint = message.NewEndpoint(endpointID, port)
		// The URL already carries the endpoint. Skip the topology lookup that
		// refreshUndefinedManager would make while this spore is inside the handler.
		if dep.managerCon.status.Get() == STATUS_MANAGER_UNDEFINED {
			dep.managerCon.status.Set(STATUS_MANAGER_UNSET)
		}
	}
	if publicKey != "" {
		if m.publicKeys == nil {
			m.publicKeys = map[string]string{}
		}
		m.publicKeys[dep.serviceURL.String()] = publicKey
	}
	if dep.managerCon.status.Get() == STATUS_MANAGER_SECURED && dep.managerCon.client != nil {
		return dep.managerCon.client, nil
	}
	if dep.managerCon.endpoint == (message.Endpoint{}) {
		return nil, fmt.Errorf("service %q: endpoint.id is required to open a manager connection", serviceName)
	}
	m.maybeStartBackgroundHandshake()
	return nil, fmt.Errorf("service %q not found: manager status %s", serviceName, dep.managerCon.status.Get())
}
