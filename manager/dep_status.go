package manager

import (
	"fmt"
	"strings"
	"time"

	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/topology"
	"github.com/noPerfection/topology/config"
)

const (
	// STATUS_ROUTE_* is set for root to dependency routes in any topology both inbounds and outbounds.
	STATUS_ROUTE_UNSET     = "route-unset"     // the root-to-dependency route initial status.
	STATUS_ROUTE_WAITING   = "route-waiting"   // is set by onSecureOutbounds. The dependency has the route and waits until it is secured.
	STATUS_ROUTE_NOT_FOUND = "route-not-found" // set by dependency in status evaluation indicating it doesn't know it.
	STATUS_ROUTE_MISMATCH  = "route-mismatch"  // set by dependency when the route status or cache hash does not match.
	STATUS_ROUTE_ERR       = "route-err"       // invalid edge dep-url or other evaluation error on this node.
	STATUS_ROUTE_SECURED   = "route-secured"   // the connection between routes is established correctly. tldr; it works

	// STATUS_MANAGER_* is set between manager-to-manager connection in any topology:
	// root-to-dependency, and for dependency-to-dependency managers.
	STATUS_MANAGER_UNSET        = "manager-unset"        // initial status, set by root initially.
	STATUS_MANAGER_UNDEFINED    = "manager-undefined"    // dependency service is not in the topology yet.
	STATUS_MANAGER_NOT_FOUND    = "manager-not-found"    // set by dependency in status evaluation.
	STATUS_MANAGER_SECURED      = "manager-secured"      // the connection between managers is established correctly. tldr; it works
	STATUS_MANAGER_WAITING      = "manager-waiting"      // is set by dependency managers for dependency-to-dependency manager connection within root context. Its set in the status evaluation of dependency and indicates it waits for other dependency's handshake.
	STATUS_MANAGER_MISMATCH     = "manager-mismatch"     // computed hash of hmac and public keys does not match. Set while evaluating outbound or inbound connections.
	STATUS_MANAGER_BUSY         = "manager-busy"         // is set by secureInboundConnection if root tries to overwrite it. It indicates the dependency is handshaking, and asks to come back.
	STATUS_MANAGER_ERR          = "manager-err"          // indicates the error not seen within this protocol, blame the implementation or protocol designer.
	STATUS_MANAGER_NO_WHITELIST = "manager-no-whitelist" // indicates can't connect due to HMAC mismatch or not set at all. Whitelist the caller.
	STATUS_MANAGER_NOT_AUTH     = "manager-not-auth"     // indicates can't connect due to CURVE keypair mismatch. Allow it to authenticate using curve keypair.

	// STATUS_EDGE_* is set between dependency-to-dependency route in any topology
	STATUS_EDGE_UNSET = "unset" // the dependency-to-dependency route initial status.
)

type ConnectionStatus struct {
	status      string
	updatedTime time.Time
	tick        time.Time
}

func NewConnectionStatus(status string) ConnectionStatus {
	c := ConnectionStatus{}
	c.Set(status)
	return c
}

func (c *ConnectionStatus) Set(status string) bool {
	if c.status == status {
		c.updatedTime = time.Now()
		c.tick = time.Now()
		return false
	}
	c.status = status
	c.updatedTime = time.Now()
	c.tick = time.Now()
	return true
}

// Get returns the status. An empty status is the manager initial state.
func (c *ConnectionStatus) Get() string {
	if c.status == "" {
		return STATUS_MANAGER_UNSET
	}
	return c.status
}

func (c *ConnectionStatus) Tick() {
	c.tick = time.Now()
}

func (c *ConnectionStatus) String() string {
	if c.status == "" {
		return STATUS_MANAGER_UNSET
	}
	return fmt.Sprintf("%s@%s, tick: %s", c.status, c.updatedTime.Format(time.RFC3339), c.tick.Format(time.RFC3339))
}

type ManagerConnection struct {
	status        ConnectionStatus
	client        *topology.Client
	hmac          string
	hash          string
	lockGoroutine bool
	// halt skips connectManager and the evaluateStatus phase of handshakeDep.
	halt     bool
	endpoint message.Endpoint
}

type InboundConnection struct {
	status    ConnectionStatus
	depURL    mushroom.TopologyURL
	hmac      string
	cacheHash string
}

type EdgeConnectionMsg struct {
	Status    string `json:"status"`
	DepURL    string `json:"dep-url"`
	CacheHash string `json:"cache-hash,omitempty"`
}

type OutboundConnection struct {
	status    ConnectionStatus
	cacheHash string
	depURL    mushroom.TopologyURL
	hmac      string
}

type ServiceStatus struct {
	serviceURL mushroom.TopologyURL
	// inproc | ipc | tcp
	protocol      string
	managerCon    *ManagerConnection
	inboundCons   map[string]*InboundConnection
	outboundCons  map[string]*OutboundConnection
	inboundEdges  map[string]*InboundConnection
	outboundEdges map[string]*OutboundConnection
	inbounds      map[string]*InboundConnection
	outbounds     map[string]*OutboundConnection
}

type ServiceStatusMsg struct {
	InboundCons   map[string]EdgeConnectionMsg `json:"inbound-cons,omitempty"`
	OutboundCons  map[string]EdgeConnectionMsg `json:"outbound-cons,omitempty"`
	InboundEdges  map[string]EdgeConnectionMsg `json:"inbound-edges,omitempty"`
	OutboundEdges map[string]EdgeConnectionMsg `json:"outbound-edges,omitempty"`
	Inbounds      map[string]EdgeConnectionMsg `json:"inbounds,omitempty"`
	Outbounds     map[string]EdgeConnectionMsg `json:"outbounds,omitempty"`
}

type TopologyContexts map[string]map[string]*ServiceStatus

func newTopologyContexts() TopologyContexts {
	return make(TopologyContexts)
}

// closeManagerClients closes every dependency manager client held by the contexts.
func (contexts TopologyContexts) closeManagerClients() {
	for _, deps := range contexts {
		for _, depStatus := range deps {
			if depStatus == nil || depStatus.managerCon == nil || depStatus.managerCon.client == nil {
				continue
			}
			_ = depStatus.managerCon.client.Close()
		}
	}
}

// isHandshakeable reports whether this context should handshake the dependency.
//
// A dependency that only has outbounds is skipped. Those routes are inbounds for
// the other manager, and only that context may call them. A managerCon recorded
// because another dependency was allowed to call this manager is also skipped:
// it has no inbounds, cons, or edges, so this manager must not handshake it.
func (s *ServiceStatus) isHandshakeable(contextURL string, callerURL string) bool {
	// handshaking back to the dependency that also acts as the context is skipped. Context will handhshake instead.
	if contextURLMatchesService(contextURL, s.serviceURL) {
		return false
	}

	// in the caller as context, the caller itself will set client automatically using whitelistCaller.
	// In other cases, client is initiated by the caller request. No client, its not handshakeable then.
	// For caller equal to context until caller not initiates it, we need to call handshakeDep.
	// connectManager -> whitelistCaller -. setManagerClient
	if contextURL != callerURL && (s.managerCon == nil || s.managerCon.client == nil) {
		return false
	}

	// A manager endpoint prepared in this context is connected by the background
	// handshake. The spore returns until that status is secured.
	if caller, err := mushroom.Parse(callerURL); err == nil && contextURLMatchesService(contextURL, caller) && s.managerCon != nil && s.managerCon.endpoint != (message.Endpoint{}) && s.managerCon.status.Get() != STATUS_MANAGER_SECURED {
		return true
	}

	hasData := len(s.inbounds) > 0 || len(s.inboundCons) > 0 || len(s.outboundCons) > 0 ||
		len(s.inboundEdges) > 0 || len(s.outboundEdges) > 0 || len(s.outbounds) > 0

	return hasData
}

func (s *ServiceStatus) toMsg() *ServiceStatusMsg {
	msg := &ServiceStatusMsg{}
	if len(s.inboundCons) > 0 {
		msg.InboundCons = make(map[string]EdgeConnectionMsg)
		for depURL, inboundCon := range s.inboundCons {
			edge := EdgeConnectionMsg{
				Status: inboundCon.status.Get(),
				DepURL: inboundCon.depURL.String(),
			}
			if inboundCon.cacheHash != "" {
				edge.CacheHash = inboundCon.cacheHash
			}
			msg.InboundCons[depURL] = edge
		}
	}
	if len(s.outboundCons) > 0 {
		msg.OutboundCons = make(map[string]EdgeConnectionMsg)
		for depURL, outboundCon := range s.outboundCons {
			edge := EdgeConnectionMsg{
				Status: outboundCon.status.Get(),
				DepURL: outboundCon.depURL.String(),
			}
			if edge.Status == STATUS_MANAGER_SECURED {
				edge.CacheHash = outboundCon.cacheHash
			}
			msg.OutboundCons[depURL] = edge
		}
	}
	if len(s.inboundEdges) > 0 {
		msg.InboundEdges = make(map[string]EdgeConnectionMsg)
		for depURL, inboundEdge := range s.inboundEdges {
			edge := EdgeConnectionMsg{
				Status: inboundEdge.status.Get(),
				DepURL: inboundEdge.depURL.String(),
			}
			if edge.Status == STATUS_ROUTE_SECURED {
				edge.CacheHash = inboundEdge.cacheHash
			}
			msg.InboundEdges[depURL] = edge
		}
	}
	if len(s.outboundEdges) > 0 {
		msg.OutboundEdges = make(map[string]EdgeConnectionMsg)
		for depURL, outboundEdge := range s.outboundEdges {
			edge := EdgeConnectionMsg{
				Status: outboundEdge.status.Get(),
				DepURL: outboundEdge.depURL.String(),
			}
			if edge.Status == STATUS_ROUTE_SECURED {
				edge.CacheHash = outboundEdge.cacheHash
			}
			msg.OutboundEdges[depURL] = edge
		}
	}
	if len(s.inbounds) > 0 {
		msg.Inbounds = make(map[string]EdgeConnectionMsg)
		for depURL, inbound := range s.inbounds {
			edge := EdgeConnectionMsg{
				Status: inbound.status.Get(),
				DepURL: inbound.depURL.String(),
			}
			if edge.Status == STATUS_ROUTE_SECURED {
				edge.CacheHash = inbound.cacheHash
			}
			msg.Inbounds[depURL] = edge
		}
	}
	if len(s.outbounds) > 0 {
		msg.Outbounds = make(map[string]EdgeConnectionMsg)
		for depURL, outbound := range s.outbounds {
			edge := EdgeConnectionMsg{
				Status: outbound.status.Get(),
				DepURL: outbound.depURL.String(),
			}
			if edge.Status == STATUS_ROUTE_SECURED {
				edge.CacheHash = outbound.cacheHash
			}
			msg.Outbounds[depURL] = edge
		}
	}
	return msg
}

func (c TopologyContexts) Print(serviceURL ...string) {
	if len(c) == 0 {
		return
	}
	if len(serviceURL) > 0 {
		fmt.Printf("TopologyContexts(serviceURL: %q):\n", serviceURL[0])
	}
	for contextURL, deps := range c {
		fmt.Printf("        ContextURL: %s, deps: %d\n", contextURL, len(deps))
		for depDeref, depStatus := range deps {
			fmt.Printf("          DepURL: %s, Protocol: %s\n", depDeref, depStatus.protocol)
			fmt.Printf("              ManagerCon: %s\n", depStatus.managerCon.status.String())
			fmt.Printf("              Inbounds:   %v\n", len(depStatus.inbounds) > 0)
			fmt.Printf("              Outbounds:  %v\n", len(depStatus.outbounds) > 0)
			fmt.Printf("              InboundCons:  %v, InboundEdges:  %v\n", len(depStatus.inboundCons) > 0, len(depStatus.inboundEdges) > 0)
			fmt.Printf("              OutboundCons: %v, OutboundEdges: %v\n", len(depStatus.outboundCons) > 0, len(depStatus.outboundEdges) > 0)
		}
	}
}

func parseTopologyURL(v any) (mushroom.TopologyURL, error) {
	switch u := v.(type) {
	case mushroom.TopologyURL:
		return u, nil
	case string:
		return mushroom.Parse(u)
	default:
		return mushroom.TopologyURL{}, fmt.Errorf("unsupported topology url type %T", v)
	}
}

func standardizeContextKey(v any) (string, error) {
	u, err := parseTopologyURL(v)
	if err != nil {
		if s, ok := v.(string); ok {
			return s, nil
		}
		return "", err
	}
	return u.As(mushroom.SERVICE).AsDereference().String(), nil
}

func standardizeManagerLink(v any) (mushroom.TopologyURL, error) {
	u, err := parseTopologyURL(v)
	if err != nil {
		return mushroom.TopologyURL{}, err
	}
	return u.As(mushroom.SERVICE).New(config.ServiceManagerCategory), nil
}

// fullTopologyURL resolves short *pkg/$ links to topology GetLink full pkg:json//… URLs, keeping category/command.
func fullTopologyURL(tp *topology.Client, u mushroom.TopologyURL) (mushroom.TopologyURL, error) {
	if tp == nil {
		return u, nil
	}
	// pkg:json//... already names its file. GetLink would rewrite that file onto
	// this process's topology, which is a different file in another process.
	if strings.Contains(u.String(), "pkg:json//") {
		return u, nil
	}
	serviceRef := u.As(mushroom.SERVICE).AsDereference().String()
	svc, err := tp.Service(serviceRef)
	if err != nil {
		return u, nil
	}
	link, err := tp.GetLink(svc.Name)
	if err != nil {
		return u, nil
	}
	base, err := mushroom.Parse(link)
	if err != nil {
		return u, err
	}
	category := u.HandlerCategory()
	command := ""
	if u.AdditionalProps != nil {
		command = u.AdditionalProps["command"]
	}
	if command != "" {
		if category == "" {
			category = config.DefaultCategory
		}
		return base.New(category, command), nil
	}
	if category != "" {
		return base.As(mushroom.SERVICE).New(category), nil
	}
	return base, nil
}

func canonicalTopologyURL(tp *topology.Client, u mushroom.TopologyURL) mushroom.TopologyURL {
	full, err := fullTopologyURL(tp, u)
	if err != nil {
		return u
	}
	return full
}

func canonicalRouteKeyString(tp *topology.Client, routeKey string) string {
	u, err := mushroom.Parse(routeKey)
	if err != nil {
		return routeKey
	}
	return canonicalTopologyURL(tp, u).String()
}

func topologyURLMatchesReference(u, ref mushroom.TopologyURL) bool {
	if u.Equal(ref, mushroom.HANDLER) || u.Equal(ref, mushroom.SERVICE) {
		return true
	}
	if ref.Equal(u, mushroom.HANDLER) || ref.Equal(u, mushroom.SERVICE) {
		return true
	}
	return u.As(mushroom.SERVICE).AsDereference().String() ==
		ref.As(mushroom.SERVICE).AsDereference().String()
}

func contextURLMatchesService(contextURL string, serviceURL mushroom.TopologyURL) bool {
	ctxU, err := mushroom.Parse(contextURL)
	if err != nil {
		return contextURL == serviceURL.String()
	}
	return topologyURLMatchesReference(ctxU, serviceURL)
}

func (s *ServiceStatus) inboundForRoute(route mushroom.TopologyURL) (*InboundConnection, bool) {
	if s == nil || s.inbounds == nil {
		return nil, false
	}
	if inbound, ok := s.inbounds[route.String()]; ok {
		return inbound, true
	}
	for key, inbound := range s.inbounds {
		u, err := mushroom.Parse(key)
		if err != nil {
			continue
		}
		if topologyURLMatchesReference(u, route) {
			return inbound, true
		}
	}
	return nil, false
}

func (s *ServiceStatus) outboundForRoute(route mushroom.TopologyURL) (*OutboundConnection, bool) {
	if s == nil || s.outbounds == nil {
		return nil, false
	}
	if outbound, ok := s.outbounds[route.String()]; ok {
		return outbound, true
	}
	for key, outbound := range s.outbounds {
		u, err := mushroom.Parse(key)
		if err != nil {
			continue
		}
		if topologyURLMatchesReference(u, route) {
			return outbound, true
		}
	}
	return nil, false
}

func (s *ServiceStatus) setServiceInbounds(routeKey string, inboundURL mushroom.TopologyURL, topo *topology.Client) {
	if s.inbounds == nil {
		s.inbounds = make(map[string]*InboundConnection)
	}
	routeKey = canonicalRouteKeyString(topo, routeKey)
	inboundURL = canonicalTopologyURL(topo, inboundURL)
	s.inbounds[routeKey] = &InboundConnection{
		depURL: inboundURL,
		status: ConnectionStatus{
			status:      STATUS_ROUTE_UNSET,
			updatedTime: time.Now(),
			tick:        time.Now(),
		},
	}
}

func (s *ServiceStatus) setServiceInboundCons(routeKey string, inboundURL mushroom.TopologyURL, topo *topology.Client) {
	if s.inboundCons == nil {
		s.inboundCons = make(map[string]*InboundConnection)
	}
	if s.inboundEdges == nil {
		s.inboundEdges = make(map[string]*InboundConnection)
	}
	routeKey = canonicalRouteKeyString(topo, routeKey)
	inboundURL = canonicalTopologyURL(topo, inboundURL)
	s.inboundCons[routeKey] = &InboundConnection{
		depURL: inboundURL,
		status: ConnectionStatus{
			status:      STATUS_MANAGER_UNSET,
			updatedTime: time.Now(),
			tick:        time.Now(),
		},
	}
	s.inboundEdges[routeKey] = &InboundConnection{
		depURL: inboundURL,
		status: ConnectionStatus{
			status:      STATUS_ROUTE_UNSET,
			updatedTime: time.Now(),
			tick:        time.Now(),
		},
	}
}

func (s *ServiceStatus) setServiceOutbounds(routeKey string, outboundURL mushroom.TopologyURL, topo *topology.Client) *OutboundConnection {
	if s.outbounds == nil {
		s.outbounds = make(map[string]*OutboundConnection)
	}
	routeKey = canonicalRouteKeyString(topo, routeKey)
	outboundURL = canonicalTopologyURL(topo, outboundURL)
	// Keep hmac/status across handshake retries. Replacing the entry regenerated
	// secrets on every SecureInboundCon edge pass while the caller still had the
	// old whitelist — access-denied on the next forward (unit 11 step 2).
	if existing, ok := s.outbounds[routeKey]; ok && existing != nil {
		existing.depURL = outboundURL
		return existing
	}
	outbound := &OutboundConnection{
		depURL: outboundURL,
		status: ConnectionStatus{
			status:      STATUS_ROUTE_UNSET,
			updatedTime: time.Now(),
			tick:        time.Now(),
		},
	}
	s.outbounds[routeKey] = outbound
	return outbound
}

func (s *ServiceStatus) setServiceOutboundCons(routeKey string, outboundURL mushroom.TopologyURL, topo *topology.Client) {
	if s.outboundCons == nil {
		s.outboundCons = make(map[string]*OutboundConnection)
	}
	if s.outboundEdges == nil {
		s.outboundEdges = make(map[string]*OutboundConnection)
	}
	routeKey = canonicalRouteKeyString(topo, routeKey)
	outboundURL = canonicalTopologyURL(topo, outboundURL)
	s.outboundCons[routeKey] = &OutboundConnection{
		depURL: outboundURL,
		status: ConnectionStatus{
			status:      STATUS_MANAGER_UNSET,
			updatedTime: time.Now(),
			tick:        time.Now(),
		},
	}
	s.outboundEdges[routeKey] = &OutboundConnection{
		depURL: outboundURL,
		status: ConnectionStatus{
			status:      STATUS_ROUTE_UNSET,
			updatedTime: time.Now(),
			tick:        time.Now(),
		},
	}
}

func (c TopologyContexts) findContextDeps(contextURL any) map[string]*ServiceStatus {
	if c == nil {
		return nil
	}
	key, err := standardizeContextKey(contextURL)
	if err == nil {
		if deps := c[key]; deps != nil {
			return deps
		}
	}
	req, err := parseTopologyURL(contextURL)
	if err != nil {
		if s, ok := contextURL.(string); ok {
			return c[s]
		}
		return nil
	}
	for ctxKey, deps := range c {
		ctxU, err := mushroom.Parse(ctxKey)
		if err != nil {
			if ctxKey == key {
				return deps
			}
			continue
		}
		if topologyURLMatchesReference(req, ctxU) {
			return deps
		}
	}
	return nil
}

// newContext ensures a context bucket exists and returns its storage key (full manager URL when topo is set).
func (c TopologyContexts) newContext(contextURL any, topo *topology.Client) (string, error) {
	managerURL, err := standardizeManagerLink(contextURL)
	if err != nil {
		key, keyErr := standardizeContextKey(contextURL)
		if keyErr != nil {
			return "", err
		}
		if c[key] == nil {
			c[key] = make(map[string]*ServiceStatus)
		}
		return key, nil
	}
	key := canonicalTopologyURL(topo, managerURL).String()
	if c[key] == nil {
		c[key] = make(map[string]*ServiceStatus)
	}
	return key, nil
}

// newServiceStatus stores status under contextURL, keyed by its manager serviceURL.
func (c TopologyContexts) newServiceStatus(contextURL any, status *ServiceStatus, tp *topology.Client) (*ServiceStatus, error) {
	if status == nil {
		return nil, fmt.Errorf("service status is nil")
	}
	ctxKey, err := c.newContext(contextURL, tp)
	if err != nil {
		return nil, err
	}
	managerURL, err := standardizeManagerLink(status.serviceURL)
	if err != nil {
		return nil, err
	}
	managerURL = canonicalTopologyURL(tp, managerURL)
	status.serviceURL = managerURL
	depKey := managerURL.String()
	if existing := c[ctxKey][depKey]; existing != nil {
		return existing, nil
	}
	c[ctxKey][depKey] = status
	return status, nil
}

// getDep resolves context and manager URLs (short or full) to a ServiceStatus.
func (c TopologyContexts) getDep(contextURL any, depURL any) *ServiceStatus {
	deps := c.findContextDeps(contextURL)
	if deps == nil {
		return nil
	}
	managerURL, err := standardizeManagerLink(depURL)
	if err != nil {
		return nil
	}
	if dep := deps[managerURL.String()]; dep != nil {
		return dep
	}
	for depKey, dep := range deps {
		if dep == nil {
			continue
		}
		if topologyURLMatchesReference(dep.serviceURL, managerURL) {
			return dep
		}
		if keyU, err := mushroom.Parse(depKey); err == nil && topologyURLMatchesReference(keyU, managerURL) {
			return dep
		}
	}
	return nil
}

// ensureServiceStatus returns an existing dep or creates a minimal entry keyed by manager URL.
func (c TopologyContexts) ensureServiceStatus(contextURL any, depURL any, topo *topology.Client) *ServiceStatus {
	if s := c.getDep(contextURL, depURL); s != nil {
		return s
	}
	ctxKey, err := c.newContext(contextURL, topo)
	if err != nil {
		return nil
	}
	managerURL, err := standardizeManagerLink(depURL)
	if err != nil {
		return nil
	}
	managerURL = canonicalTopologyURL(topo, managerURL)
	status := &ServiceStatus{serviceURL: managerURL}
	c[ctxKey][managerURL.String()] = status
	return status
}
