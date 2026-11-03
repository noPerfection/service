package manager

import (
	"fmt"
	"time"

	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/topology"
)

const (
	// STATUS_ROUTE_* is set for root to dependency routes in any topology both inbounds and outbounds.
	STATUS_ROUTE_UNSET     = "route-unset"     // the root-to-dependency route initial status.
	STATUS_ROUTE_CHECKING  = "route-checking"  // is set by secureInbounds and secureOutbounds. If its set then skip it until secureInbounds or secureOutbounds complete from previous handshakes.
	STATUS_ROUTE_WAITING   = "route-waiting"   // is set by onSecureOutbounds. The dependency has the route and waits until it is secured.
	STATUS_ROUTE_NOT_FOUND = "route-not-found" // set by dependency in status evaluation indicating it doesn't know it.
	STATUS_ROUTE_MISMATCH  = "route-mismatch"  // set by dependency when the route status or cache hash does not match.
	STATUS_ROUTE_SECURED   = "route-secured"   // the connection between routes is established correctly. tldr; it works

	// STATUS_MANAGER_* is set between manager-to-manager connection in any topology:
	// root-to-dependency, and for dependency-to-dependency managers.
	STATUS_MANAGER_UNSET        = "manager-unset"        // initial status, set by root initially.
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

type Context map[string]map[string]*ServiceStatus

// isHandshakeable reports whether this context should handshake the dependency.
//
// A dependency that only has outbounds is skipped. Those routes are inbounds for
// the other manager, and only that context may call them. A managerCon recorded
// because another dependency was allowed to call this manager is also skipped:
// it has no inbounds, cons, or edges, so this manager must not handshake it.
func (s *ServiceStatus) isHandshakeable(contextURL string, callerURL string) bool {
	// handshaking back to the dependency that also acts as the context is skipped. Context will handhshake instead.
	if contextURL == s.serviceURL.String() {
		return false
	}
	// in the caller as context, the caller itself will set client automatically using whitelistCaller.
	// In other cases, client is initiated by the caller request. No client, its not handshakeable then.
	// For caller equal to context until caller not initiates it, we need to call handshakeDep.
	// connectManager -> whitelistCaller -. setManagerClient
	if contextURL != callerURL && s.managerCon.client == nil {
		return false
	}
	hasData := len(s.inbounds) > 0 || len(s.inboundCons) > 0 || len(s.outboundCons) > 0 ||
		len(s.inboundEdges) > 0 || len(s.outboundEdges) > 0 || len(s.outbounds) > 0

	if !hasData {
		fmt.Printf("not handshakeable because no data such as outbounds or inbounds\n")
	}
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

func (c *Context) Print() {
	for contextURL, deps := range *c {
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
