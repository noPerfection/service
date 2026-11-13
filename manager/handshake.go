package manager

import (
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/log"
	protocolClient "github.com/noPerfection/protocol/client"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/service/zap"
	"github.com/noPerfection/topology"
	"github.com/noPerfection/topology/config"
)

const (
	defaultHandshakeInterval = 5 * time.Second
	// even inproc or ipc or tcp in same machine takes up 50ms for communication.
	// handshake at least does a one request which will be about 50ms.
	minHandshakeInterval = 100 * time.Millisecond
	maxHandshakeInterval = 5 * time.Minute
)

type ManagerInterface interface {
	routeInboundsTopology() *topology.Client
	routeInboundsServiceDeref() (string, error)
	routeInboundsMushroomURL() (mushroom.TopologyURL, error)
	routeHandlerCommands(category string) ([]string, error)

	isOutboundHmacExist(managerURL string) bool
	// setOutboundHmacSecret(depServiceURL string, secret string)
	getOutboundHmacSecret(depServiceURL string) string

	registerOutboundContext(inboundURL, outboundURL mushroom.TopologyURL, secret, remotePublicKey string) (string, error)

	// handler related
	requireHandlerSecure(handlerCategory string, controlTimeout time.Duration) (string, error)
	requireHandlerWhitelist(handlerCategory string, cmd string, secret string, controlTimeout time.Duration) error
	requireHandlerSecureOutbound(handlerCategory string, controlTimeout time.Duration) (string, error)
	registerHandlerOutbounds(handlerCategory string, endpoint message.Endpoint, publicKey string, cmd string, secret string, outboundURL string, localCmd string, controlTimeout time.Duration) error

	Whitelist(cmd string, secrets ...string) error
	secureInbound(inboundURL mushroom.TopologyURL, secret string, controlTimeout time.Duration) (string, error)

	getCurveSecret() string
	selfService() (config.Service, error)
	PublicKey() string
	IsServiceRunning(serviceURL string, attempts ...int) (bool, error)
}

// The NodeHandshake keeps all necessary parameters of the service.
// Manage this service from other parts.
type NodeHandshake struct {
	serviceURL       mushroom.TopologyURL
	topology         *topology.Client
	logger           *log.Logger
	managerSelf      ManagerInterface
	topologyContexts Context
	publicKeys       map[string]string // service.category -> public key

	// handshaked              bool
	handshakeStop           chan struct{}
	handshakeDone           sync.WaitGroup
	handshakeBackgroundOnce sync.Once
	handshakeInterval       time.Duration
	// handshakeRequestTimeout, if > 0, overrides handshakeRequestTimeoutByProtocol for dependency
	// manager client calls (setManagerClient, evaluateStatus). Otherwise the protocol-based default is used.
	handshakeRequestTimeout time.Duration
}

// outboundSecureItem is one route inside a SecureOutbounds request.
// The request map is keyed by the dependency route URL, which is also source-url.
type outboundSecureItem struct {
	PublicKey    string `json:"public-key"`
	HMAC         string `json:"hmac"`
	SourceURL    string `json:"source-url"`
	TargetURL    string `json:"target-url"`
	EndpointID   string `json:"endpoint-id,omitempty"`
	EndpointPort string `json:"endpoint-port,omitempty"`
}

// errDepManagerNotConnected means the dependency's manager is not connected yet.
var errDepManagerNotConnected = errors.New("dependency manager is not connected")

// errManagerConnectionBusy means an inbound secure tried to overwrite a manager connection whose client is in use.
var errManagerConnectionBusy = errors.New("manager connection is busy")

// New creates a manager for an independent service.
// serviceURL is the mushroomURL used to locate this service in the topology mycelium
// (a plain symbol such as "main", or a full dereference URL).
// managerEndpoint is the socket other processes use to start, stop, and probe this service.
// New creates a manager for an independent service.
// An optional secretKey may be provided; if given, the public key is derived from it.
// If omitted, a fresh CURVE keypair is generated.
func NewHandshake(serviceURL mushroom.TopologyURL, topology *topology.Client, managerSelf ManagerInterface) (*NodeHandshake, error) {
	if !serviceURL.IsHandlerExist() {
		return nil, fmt.Errorf("serviceURL(%q) must include a handler category", serviceURL)
	}
	if serviceURL.HandlerCategory() != config.ServiceManagerCategory {
		return nil, fmt.Errorf("serviceURL handler category must be %q, got %q", config.ServiceManagerCategory, serviceURL.HandlerCategory())
	}
	h := &NodeHandshake{
		serviceURL: serviceURL,
		// 		handshaked:        false,
		handshakeInterval: defaultHandshakeInterval,
		topologyContexts:  make(Context),
		publicKeys:        make(map[string]string),
		topology:          topology,
		managerSelf:       managerSelf,
	}
	h.publicKeys[serviceURL.As(mushroom.HANDLER).String()] = h.managerSelf.PublicKey()

	return h, nil
}

func resolveHandshakeInterval(interval ...time.Duration) (time.Duration, error) {
	if len(interval) > 1 {
		return 0, fmt.Errorf("SetHandshakeInterval: expected at most one interval")
	}
	if len(interval) == 0 {
		return defaultHandshakeInterval, nil
	}
	d := interval[0]
	if d < minHandshakeInterval || d > maxHandshakeInterval {
		return 0, fmt.Errorf("handshake interval %s must be between %s and %s", d, minHandshakeInterval, maxHandshakeInterval)
	}
	return d, nil
}

func (m *NodeHandshake) setHandshakeInterval(interval time.Duration) error {
	if m == nil {
		return fmt.Errorf("handshake is nil")
	}
	chosen, err := resolveHandshakeInterval(interval)
	if err != nil {
		return err
	}
	m.handshakeInterval = chosen
	return nil
}

func (m *NodeHandshake) setHandshakeRequestTimeout(timeout time.Duration) error {
	if m == nil {
		return fmt.Errorf("handshake is nil")
	}
	if timeout < 0 {
		return fmt.Errorf("handshake request timeout must be non-negative")
	}
	m.handshakeRequestTimeout = timeout
	return nil
}

func (m *NodeHandshake) effectiveHandshakeRequestTimeout(protocol string) time.Duration {
	if m != nil && m.handshakeRequestTimeout > 0 {
		return m.handshakeRequestTimeout
	}
	return handshakeRequestTimeoutByProtocol(protocol)
}

func (h *NodeHandshake) SetLogger(parent *log.Logger) {
	if parent == nil {
		h.logger = nil
	} else {
		h.logger = parent.Child("NodeHandshake")
	}
}

func (h *NodeHandshake) Print() {
	if len(h.topologyContexts) == 0 {
		return
	}
	fmt.Printf("Context(serviceURL: %q):\n", h.serviceURL.String())
	h.topologyContexts.Print()
}

func (h *NodeHandshake) start() error {
	if err := h.setTopologyContext(); err != nil {
		return fmt.Errorf("setTopologyContext: %w", err)
	}

	return nil
}

func (h *NodeHandshake) setTopologyContext() error {
	inbounds, err := getRouteInbounds(h.managerSelf)
	if err != nil {
		return fmt.Errorf("getRouteInbounds: %w", err)
	}

	depDerefs, err := getDepDereferences(h.serviceURL, h.managerSelf, h.topology)
	if err != nil {
		return fmt.Errorf("getDepDereferences: %w", err)
	}

	outbounds, err := buildTopologyOutbounds(inbounds, depDerefs, h.serviceURL.As(mushroom.SERVICE).AsDereference().String())
	if err != nil {
		return fmt.Errorf("buildWhitelistedOutbounds: %w", err)
	}

	if len(depDerefs) > 0 {
		contextURL := h.serviceURL.String()

		context := make(Context)
		context[contextURL] = make(map[string]*ServiceStatus)
		for depDeref := range depDerefs {
			depManagerURL, err := mushroom.Parse(depDeref)
			if err != nil {
				return fmt.Errorf("mushroom.Parse(%q): %w", depDeref, err)
			}
			depManagerURL = depManagerURL.New(config.ServiceManagerCategory)

			depServiceConfig, err := h.topology.Service(depManagerURL.As(mushroom.SERVICE).AsDereference().String())
			if err != nil {
				return fmt.Errorf("topology.Service(%q): %w", depManagerURL.As(mushroom.SERVICE).AsDereference().String(), err)
			}
			endpoint, err := ManagerEndpointForService(depServiceConfig)
			if err != nil {
				return fmt.Errorf("ManagerEndpointForService(%q): %w", depServiceConfig.Name, err)
			}
			protocol := "inproc"
			if endpoint.IsIpc() {
				protocol = "ipc"
			} else if endpoint.IsRemote() {
				protocol = "tcp"
			}

			context[contextURL][depManagerURL.String()] = &ServiceStatus{
				serviceURL: depManagerURL,
				protocol:   protocol,
				managerCon: &ManagerConnection{
					status: ConnectionStatus{
						status:      STATUS_MANAGER_UNSET,
						updatedTime: time.Now(),
						tick:        time.Now(),
					},
					endpoint: endpoint,
				},
			}
			if depServiceConfig.Parameters != nil {
				if pubKey, ok := depServiceConfig.Parameters[ManagerPublicKeyParam].(string); ok && pubKey != "" {
					h.publicKeys[depManagerURL.String()] = pubKey
				}
			}
			depURLAsInbound := depManagerURL.As(mushroom.SERVICE).String()
			depURLAsOutbound := depManagerURL.As(mushroom.SERVICE).AsDereference().String()

			if inbounds != nil && len(inbounds[depURLAsInbound]) > 0 {
				for route, inboundURLs := range inbounds[depURLAsInbound] {
					inboundURL, err := mushroom.Parse(inboundURLs[0])
					if err != nil {
						return fmt.Errorf("mushroom.Parse(%q): %w", inboundURLs[0], err)
					}
					if inboundURL.As(mushroom.SERVICE).String() == h.serviceURL.As(mushroom.SERVICE).String() {
						if context[contextURL][depManagerURL.String()].inbounds == nil {
							context[contextURL][depManagerURL.String()].inbounds = make(map[string]*InboundConnection)
						}

						context[contextURL][depManagerURL.String()].inbounds[route] = &InboundConnection{
							depURL: inboundURL,
							status: ConnectionStatus{
								status:      STATUS_ROUTE_UNSET,
								updatedTime: time.Now(),
								tick:        time.Now(),
							},
						}
					} else {
						if context[contextURL][depManagerURL.String()].inboundCons == nil {
							context[contextURL][depManagerURL.String()].inboundCons = make(map[string]*InboundConnection)
						}
						if context[contextURL][depManagerURL.String()].inboundEdges == nil {
							context[contextURL][depManagerURL.String()].inboundEdges = make(map[string]*InboundConnection)
						}
						context[contextURL][depManagerURL.String()].inboundCons[route] = &InboundConnection{
							depURL: inboundURL,
							status: ConnectionStatus{
								status:      STATUS_MANAGER_UNSET,
								updatedTime: time.Now(),
								tick:        time.Now(),
							},
						}
						context[contextURL][depManagerURL.String()].inboundEdges[route] = &InboundConnection{
							depURL: inboundURL,
							status: ConnectionStatus{
								status:      STATUS_ROUTE_UNSET,
								updatedTime: time.Now(),
								tick:        time.Now(),
							},
						}
					}
				}
			} else {
				context[contextURL][depManagerURL.String()].inbounds = nil
				context[contextURL][depManagerURL.String()].inboundCons = nil
				context[contextURL][depManagerURL.String()].inboundEdges = nil
			}
			if outbounds != nil && len(outbounds[depURLAsOutbound]) > 0 {
				for route, outboundRaw := range outbounds[depURLAsOutbound] {
					outboundURL, err := mushroom.Parse(outboundRaw)
					if err != nil {
						return fmt.Errorf("mushroom.Parse(%q): %w", outboundURL, err)
					}
					// route is the depURLAsOutbound's route url while outbound target is this service.
					if outboundURL.As(mushroom.SERVICE).String() == h.serviceURL.As(mushroom.SERVICE).String() {
						if context[contextURL][depManagerURL.String()].outbounds == nil {
							context[contextURL][depManagerURL.String()].outbounds = make(map[string]*OutboundConnection)
						}
						outboundConnection := OutboundConnection{
							depURL: outboundURL,
							status: ConnectionStatus{
								status:      STATUS_ROUTE_UNSET,
								updatedTime: time.Now(),
								tick:        time.Now(),
							},
						}

						context[contextURL][depManagerURL.String()].outbounds[route] = &outboundConnection
						err = h.prepareOutbound(&outboundConnection)
						if err != nil {
							fmt.Errorf("NodeHandshake.prepareOutbound(contextURL: %s, routeURL: %s): %w", contextURL, route, err)
						}
					} else {
						if context[contextURL][depManagerURL.String()].outboundCons == nil {
							context[contextURL][depManagerURL.String()].outboundCons = make(map[string]*OutboundConnection)
						}
						if context[contextURL][depManagerURL.String()].outboundEdges == nil {
							context[contextURL][depManagerURL.String()].outboundEdges = make(map[string]*OutboundConnection)
						}
						context[contextURL][depManagerURL.String()].outboundCons[route] = &OutboundConnection{
							depURL: outboundURL,
							status: ConnectionStatus{
								status:      STATUS_MANAGER_UNSET,
								updatedTime: time.Now(),
								tick:        time.Now(),
							},
						}
						context[contextURL][depManagerURL.String()].outboundEdges[route] = &OutboundConnection{
							depURL: outboundURL,
							status: ConnectionStatus{
								status:      STATUS_ROUTE_UNSET,
								updatedTime: time.Now(),
								tick:        time.Now(),
							},
						}
					}
				}
			} else {
				context[contextURL][depManagerURL.String()].outbounds = nil
				context[contextURL][depManagerURL.String()].outboundCons = nil
				context[contextURL][depManagerURL.String()].outboundEdges = nil
			}
		}

		h.topologyContexts = context
	} else {
		h.topologyContexts = nil
	}
	return nil
}

func (m *NodeHandshake) maybeStartBackgroundHandshake() {
	if len(m.topologyContexts) == 0 {
		return
	}
	m.handshakeBackgroundOnce.Do(func() {
		m.startBackgroundHandshake()
	})
}

func (m *NodeHandshake) startBackgroundHandshake() {
	if m.handshakeInterval < 0 {
		return
	}

	if m.handshakeStop != nil {
		return
	}

	stopCh := make(chan struct{})
	m.handshakeStop = stopCh

	m.handshakeDone.Go(func() {
		timer := time.NewTimer(m.handshakeInterval)
		defer timer.Stop()
		for {
			select {
			case <-stopCh:
				if !timer.Stop() {
					<-timer.C
				}
				return
			case <-timer.C:
				if err := m.Handshake(); err != nil && m.logger != nil {
					m.logger.Warn("background handshake failed", "error", err)
				}
				timer.Reset(m.handshakeInterval)
			}
		}
	})
}

func (m *NodeHandshake) stopBackgroundHandshake() {
	if m.handshakeStop == nil {
		return
	}
	close(m.handshakeStop)
	m.handshakeStop = nil
}

// returns service urls from request to determine who calls and in what context.
// it also verifies them to be valid url, so expect handler urls as a return.
//
// Return params:
//   - contextUrl
//   - callerUrl
func getServiceUrls(req message.RequestInterface) (mushroom.TopologyURL, mushroom.TopologyURL, error) {
	managerRawURL, err := req.RouteParameters().StringValue("service-url")
	if err != nil {
		return mushroom.TopologyURL{}, mushroom.TopologyURL{}, fmt.Errorf("req.RouteParameters().StringValue('service-url'): %w", err)
	}
	if managerRawURL == "" {
		return mushroom.TopologyURL{}, mushroom.TopologyURL{}, fmt.Errorf("service-url is empty")
	}
	managerURL, err := mushroom.Parse(managerRawURL)
	if err != nil {
		return mushroom.TopologyURL{}, mushroom.TopologyURL{}, fmt.Errorf("service-url: mushroom.Parse(%q): %v", managerRawURL, err)
	}
	if !managerURL.IsHandlerExist() {
		return mushroom.TopologyURL{}, mushroom.TopologyURL{}, fmt.Errorf("service-url must include a handler category")
	}
	if managerURL.HandlerCategory() != config.ServiceManagerCategory {
		return mushroom.TopologyURL{}, mushroom.TopologyURL{}, fmt.Errorf("service-url handler category must be %q", config.ServiceManagerCategory)
	}
	contextRawURL, err := req.RouteParameters().StringValue("context-url")
	if err != nil {
		return mushroom.TopologyURL{}, mushroom.TopologyURL{}, fmt.Errorf("req.RouteParameters().StringValue('context-url'): %v", err)
	}
	if contextRawURL == "" {
		return mushroom.TopologyURL{}, mushroom.TopologyURL{}, fmt.Errorf("context-url is empty")
	}
	contextURL, err := mushroom.Parse(contextRawURL)
	if err != nil {
		return mushroom.TopologyURL{}, mushroom.TopologyURL{}, fmt.Errorf("context-url: mushroom.Parse(%q): %v", contextRawURL, err)
	}
	if !contextURL.IsHandlerExist() {
		return mushroom.TopologyURL{}, mushroom.TopologyURL{}, fmt.Errorf("context-url must include a handler category")
	}
	if contextURL.HandlerCategory() != config.ServiceManagerCategory {
		return mushroom.TopologyURL{}, mushroom.TopologyURL{}, fmt.Errorf("context-url handler category must be %q", config.ServiceManagerCategory)
	}

	return contextURL, managerURL, nil
}

func getSecureItems(req message.RequestInterface, field string, requireHMAC bool) (map[string]outboundSecureItem, error) {
	raw, err := req.RouteParameters().NestedValue(field)
	if err != nil {
		return nil, fmt.Errorf("req.RouteParameters().NestedValue(%q): %w", field, err)
	}
	items := make(map[string]outboundSecureItem)
	if err := raw.Interface(&items); err != nil {
		return nil, fmt.Errorf("%s.Interface: %w", field, err)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%s is empty", field)
	}
	for routeURL, item := range items {
		if item.PublicKey == "" || item.SourceURL == "" || item.TargetURL == "" || (requireHMAC && item.HMAC == "") {
			return nil, fmt.Errorf("%s %q is missing public-key, hmac, source-url, or target-url", field, routeURL)
		}
	}
	return items, nil
}

// getEdgeItems reads route edges that carry a source and target, without credentials.
func getEdgeItems(req message.RequestInterface, field string) (map[string]outboundSecureItem, error) {
	raw, err := req.RouteParameters().NestedValue(field)
	if err != nil {
		return nil, fmt.Errorf("req.RouteParameters().NestedValue(%q): %w", field, err)
	}
	items := make(map[string]outboundSecureItem)
	if err := raw.Interface(&items); err != nil {
		return nil, fmt.Errorf("%s.Interface: %w", field, err)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%s is empty", field)
	}
	for routeURL, item := range items {
		if item.SourceURL == "" || item.TargetURL == "" {
			return nil, fmt.Errorf("%s %q is missing source-url or target-url", field, routeURL)
		}
	}
	return items, nil
}

func (m *NodeHandshake) onWhitelistCaller(req message.RequestInterface) message.ReplyInterface {
	if m.topology == nil {
		return req.Fail("topology is nil")
	}
	contextURL, callerURL, err := getServiceUrls(req)
	if err != nil {
		return req.Fail(fmt.Sprintf("getServiceUrls: %v", err))
	}

	signature, err := req.RouteParameters().StringValue("signature")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('signature'): %v", err))
	}
	if signature == "" {
		return req.Fail("signature is required")
	}

	storedPublicKey, err := getPublicKeyFromConfig(callerURL.String(), m.topology)
	if err != nil {
		return req.Fail(err.Error())
	}

	delete(req.RouteParameters(), "signature")
	if err := message.Verify(req.String(), signature, storedPublicKey); err != nil {
		return req.Fail(fmt.Sprintf("message.Verify: %v", err))
	}

	secret, err := req.RouteParameters().StringValue("hmac-secret")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('hmac-secret'): %v", err))
	}
	if secret == "" {
		return req.Fail("hmac-secret is required")
	}

	// If its dependency to dependency in the context of another service, then we need to update status to secured
	// Caller is not the context. Keepalive only a client-less manager connection for this caller.
	if !contextURL.Equal(callerURL, mushroom.HANDLER) {
		hash, err := req.RouteParameters().StringValue("computed-hash")
		if err != nil {
			return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('computed-hash'): %v", err))
		}
		if hash == "" {
			return req.Fail("computed-hash is required")
		}

		callerStatus := m.topologyContexts[contextURL.String()][callerURL.As(mushroom.HANDLER).String()]
		// caller exists as a dep status, but its manager connection has no client? then its outbound connection.
		if callerStatus != nil && callerStatus.managerCon != nil && callerStatus.managerCon.client == nil {
			if callerStatus.managerCon.status.Get() == STATUS_MANAGER_SECURED {
				callerStatus.managerCon.status.Tick()
				// fmt.Printf("on whitelist caller: callerStatus manager connection is secured, so tick\n")
			} else {
				callerStatus.managerCon.status.Set(STATUS_MANAGER_SECURED)
				callerStatus.managerCon.hash = hash
				// fmt.Printf("on whitelist caller: callerStatus manager connection is not secured, so set to secured\n")
				// fmt.Printf("on whitelist caller: secured, and hash set for %s dep, in context of %s\n", callerURL, contextURL)
			}
		} else {
			return req.Fail(fmt.Sprintf("callerStatus does not exist, call the secureOutbound from the context %s", contextURL))
		}
	}

	// Give access to the manager that handshaked.
	for _, cmd := range proxyManagerWhitelistCommands() {
		if err := m.managerSelf.Whitelist(cmd, secret); err != nil {
			return req.Fail(fmt.Sprintf(`handler.Whitelist("%s"): %v`, cmd, err))
		}
	}

	return req.Ok()
}

func (m *NodeHandshake) onEvaluateStatus(req message.RequestInterface) message.ReplyInterface {
	contextURL, callerURL, err := getServiceUrls(req)
	if err != nil {
		return req.Fail(fmt.Sprintf("getServiceUrls(): %v", err))
	}

	var status ServiceStatusMsg
	statusKV, err := req.RouteParameters().NestedValue("dep-status")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().NestedValue('dep-status'): %v", err))
	}
	if err := statusKV.Interface(&status); err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().NestedValue('dep-status').Interface(&status): %v", err))
	}

	if len(status.Outbounds) > 0 {
		if !contextURL.Equal(callerURL, mushroom.HANDLER) {
			for routeURL, outbound := range status.Outbounds {
				status.Outbounds[routeURL] = m.tickOutbound(contextURL.String(), callerURL, outbound)
			}
		} else {
			depStatus, ok := m.topologyContexts[contextURL.String()][callerURL.As(mushroom.HANDLER).String()]
			for routeURL, outbound := range status.Outbounds {
				if !ok {
					outbound.Status = STATUS_ROUTE_NOT_FOUND
				} else {
					// invert caller's outbound to this dependency's inbound
					inboundCon, inboundOK := depStatus.inbounds[outbound.DepURL]
					if !inboundOK {
						outbound.Status = STATUS_ROUTE_NOT_FOUND
					} else {
						inboundStatus := inboundCon.status.Get()
						if inboundStatus == STATUS_ROUTE_SECURED {
							if outbound.CacheHash != inboundCon.cacheHash {
								outbound.Status = STATUS_ROUTE_MISMATCH
							} else {
								outbound.Status = STATUS_ROUTE_SECURED
							}
						} else if outbound.Status != inboundStatus {
							outbound.Status = inboundStatus
						}
					}
				}
				status.Outbounds[routeURL] = outbound
			}
		}
	}
	if len(status.OutboundCons) > 0 {
		// Invert the caller's outbound connection into the outbound target's manager connection.
		// That connection has no client: status, hmac, and computed hash only.
		for routeURL, outboundCon := range status.OutboundCons {
			managerCon := m.getManagerCon(contextURL.String(), outboundCon.DepURL)
			// fmt.Printf("\tonEvaluateStatus: managerCon found=%t for %s in outbound dep, context=%s, caller=%s\n", managerCon != nil, outboundCon.DepURL, contextURL, callerURL)
			if managerCon == nil {
				outboundCon.Status = STATUS_MANAGER_NOT_FOUND
				status.OutboundCons[routeURL] = outboundCon
				continue
			}
			// fmt.Printf("\tonEvaluateStatus: managerCon status=%s, caller's outbound connection status=%s\n", managerCon.status.Get(), outboundCon.Status)
			switch managerCon.status.Get() {
			case STATUS_MANAGER_WAITING:
				outboundCon.Status = STATUS_MANAGER_WAITING
			case STATUS_MANAGER_SECURED:
				if outboundCon.Status == STATUS_MANAGER_SECURED && outboundCon.CacheHash != managerCon.hash {
					outboundCon.Status = STATUS_MANAGER_MISMATCH
				} else if outboundCon.Status == STATUS_MANAGER_ERR {
					managerCon.status.Set(STATUS_MANAGER_UNSET)
				} else {
					// Includes a root that crashed back to unset: return secured and the computed hash.
					outboundCon.Status = STATUS_MANAGER_SECURED
					outboundCon.CacheHash = managerCon.hash
				}
			default:
				outboundCon.Status = managerCon.status.Get()
				managerCon.status.Tick()
			}
			// fmt.Printf("\tonEvaluateStatus: outboundCon status=%s\n", outboundCon.Status)
			status.OutboundCons[routeURL] = outboundCon
		}
	}

	// Outbound edges are sent by the context. A missing inbound is route-not-found.
	// After onSecureOutboundCon records it, the stored status is returned.
	if len(status.OutboundEdges) > 0 {
		for routeURL, edge := range status.OutboundEdges {
			status.OutboundEdges[routeURL] = m.evaluateOutboundEdge(contextURL.String(), edge)
		}
	}
	if len(status.InboundEdges) > 0 {
		for routeURL, edge := range status.InboundEdges {
			status.InboundEdges[routeURL] = m.evaluateInboundEdge(contextURL.String(), edge)
		}
	}
	if len(status.Inbounds) > 0 && !contextURL.Equal(callerURL, mushroom.HANDLER) {
		for routeURL, inbound := range status.Inbounds {
			status.Inbounds[routeURL] = m.tickInbound(contextURL.String(), callerURL, inbound)
		}
	}

	if len(status.InboundCons) > 0 {
		// Invert each inbound connection into the target manager connection.
		// No client yet means the dependency has not been told about this caller.
		for routeURL, inboundCon := range status.InboundCons {
			managerCon := m.getManagerCon(contextURL.String(), inboundCon.DepURL)
			if managerCon == nil || managerCon.client == nil {
				inboundCon.Status = STATUS_MANAGER_NOT_FOUND
			} else if managerCon.status.Get() != STATUS_MANAGER_SECURED {
				inboundCon.Status = managerCon.status.Get()
				if inboundCon.Status == STATUS_MANAGER_NO_WHITELIST {
					inboundCon.Status = STATUS_MANAGER_WAITING
				}
			} else {
				if inboundCon.Status == STATUS_MANAGER_SECURED {
					if inboundCon.CacheHash != managerCon.hash {
						inboundCon.Status = STATUS_MANAGER_MISMATCH
					} else {
						inboundCon.Status = STATUS_MANAGER_SECURED
					}
				} else if inboundCon.Status == STATUS_MANAGER_UNSET {
					inboundCon.Status = STATUS_MANAGER_SECURED
					inboundCon.CacheHash = managerCon.hash
				} else {
					inboundCon.Status = STATUS_MANAGER_SECURED
				}
			}
			status.InboundCons[routeURL] = inboundCon
		}
	}
	// calculate the hash if all are connected
	return req.Ok(datatype.New().Set("dep-status", status))
}

// getManagerCon returns the manager connection from topology context for the dependency.
func (m *NodeHandshake) getManagerCon(contextURL string, depURL string) *ManagerConnection {
	targetURL, err := mushroom.Parse(depURL)
	if err != nil {
		return nil
	}
	managerURL := targetURL.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
	target := m.topologyContexts[contextURL][managerURL.String()]
	if target == nil {
		return nil
	}
	return target.managerCon
}

// evaluateOutboundEdge inverts one root outbound edge onto the outbound target's inbound.
// The target has a manager connection from outbound-connection security, and may have inbounds.
// No manager connection means the dependency does not know the edge yet.
// A known target with no inbound is route-unset.
func (m *NodeHandshake) evaluateOutboundEdge(contextURL string, edge EdgeConnectionMsg) EdgeConnectionMsg {
	targetRoute, err := mushroom.Parse(edge.DepURL)
	if err != nil {
		edge.Status = STATUS_ROUTE_NOT_FOUND
		return edge
	}
	managerURL := targetRoute.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
	target := m.topologyContexts[contextURL][managerURL.String()]
	if target == nil {
		edge.Status = STATUS_ROUTE_NOT_FOUND
		return edge
	}
	inbound, ok := target.inbounds[targetRoute.String()]
	if !ok {
		// The outbound target is known from its manager connection, but this route is not recorded.
		if target.managerCon != nil {
			edge.Status = STATUS_ROUTE_UNSET
			return edge
		}
		edge.Status = STATUS_ROUTE_NOT_FOUND
		return edge
	}
	if inbound.status.Get() != STATUS_ROUTE_SECURED {
		edge.Status = inbound.status.Get()
		return edge
	}
	// A crashed root lost the edge. Return secured and the computed hash so it can restore.
	if edge.Status == STATUS_ROUTE_UNSET {
		edge.Status = STATUS_ROUTE_SECURED
		edge.CacheHash = inbound.cacheHash
		return edge
	}
	if edge.CacheHash != inbound.cacheHash {
		edge.Status = STATUS_ROUTE_MISMATCH
		return edge
	}
	inbound.status.Tick()
	edge.Status = STATUS_ROUTE_SECURED
	edge.CacheHash = inbound.cacheHash
	return edge
}

// evaluateInboundEdge inverts one root inbound edge onto the inbound target's outbound.
// A known target with no outbound is route-unset. No manager connection means the edge is unknown.
func (m *NodeHandshake) evaluateInboundEdge(contextURL string, edge EdgeConnectionMsg) EdgeConnectionMsg {
	targetRoute, err := mushroom.Parse(edge.DepURL)
	if err != nil {
		edge.Status = STATUS_ROUTE_NOT_FOUND
		return edge
	}
	managerURL := targetRoute.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
	target := m.topologyContexts[contextURL][managerURL.String()]
	if target == nil {
		edge.Status = STATUS_ROUTE_NOT_FOUND
		return edge
	}
	outbound, ok := target.outbounds[targetRoute.String()]
	if !ok {
		if target.managerCon != nil {
			edge.Status = STATUS_ROUTE_UNSET
			return edge
		}
		edge.Status = STATUS_ROUTE_NOT_FOUND
		return edge
	}
	if outbound.status.Get() != STATUS_ROUTE_SECURED {
		edge.Status = outbound.status.Get()
		return edge
	}
	if edge.Status == STATUS_ROUTE_UNSET {
		edge.Status = STATUS_ROUTE_SECURED
		edge.CacheHash = outbound.cacheHash
		return edge
	}
	if edge.CacheHash != outbound.cacheHash {
		edge.Status = STATUS_ROUTE_MISMATCH
		return edge
	}
	outbound.status.Tick()
	edge.Status = STATUS_ROUTE_SECURED
	edge.CacheHash = outbound.cacheHash
	return edge
}

// tickOutbound inverts a non-root caller's outbound into this context's inbound and ticks it.
// A missing inbound is route-not-found. Anything short of route-secured is route-mismatch.
func (m *NodeHandshake) tickOutbound(contextURL string, callerURL mushroom.TopologyURL, outbound EdgeConnectionMsg) EdgeConnectionMsg {
	callerStatus := m.topologyContexts[contextURL][callerURL.As(mushroom.HANDLER).String()]
	if callerStatus == nil {
		outbound.Status = STATUS_ROUTE_NOT_FOUND
		return outbound
	}
	inbound, ok := callerStatus.inbounds[outbound.DepURL]
	if !ok {
		outbound.Status = STATUS_ROUTE_NOT_FOUND
		return outbound
	}
	if inbound.status.Get() != STATUS_ROUTE_SECURED {
		outbound.Status = STATUS_ROUTE_MISMATCH
		return outbound
	}
	inbound.status.Tick()
	outbound.Status = STATUS_ROUTE_SECURED
	outbound.CacheHash = inbound.cacheHash
	return outbound
}

// tickInbound inverts a non-root caller's inbound into this context's outbound and ticks it.
// A missing outbound is route-not-found. Anything short of route-secured is route-mismatch.
func (m *NodeHandshake) tickInbound(contextURL string, callerURL mushroom.TopologyURL, inbound EdgeConnectionMsg) EdgeConnectionMsg {
	callerStatus := m.topologyContexts[contextURL][callerURL.As(mushroom.HANDLER).String()]
	if callerStatus == nil {
		inbound.Status = STATUS_ROUTE_NOT_FOUND
		return inbound
	}
	outbound, ok := callerStatus.outbounds[inbound.DepURL]
	if !ok {
		inbound.Status = STATUS_ROUTE_NOT_FOUND
		return inbound
	}
	if outbound.status.Get() != STATUS_ROUTE_SECURED {
		inbound.Status = STATUS_ROUTE_MISMATCH
		return inbound
	}
	outbound.status.Tick()
	inbound.Status = STATUS_ROUTE_SECURED
	inbound.CacheHash = outbound.cacheHash
	return inbound
}

func (m *NodeHandshake) initiateDepServiceStatus(contextURL string, depURL mushroom.TopologyURL) *ServiceStatus {
	if m.topologyContexts == nil {
		m.topologyContexts = Context{}
	}
	if m.topologyContexts[contextURL] == nil {
		m.topologyContexts[contextURL] = make(map[string]*ServiceStatus)
	}
	serviceURL := depURL.String()
	if m.topologyContexts[contextURL][serviceURL] == nil {
		m.topologyContexts[contextURL][serviceURL] = &ServiceStatus{
			serviceURL: depURL,
		}
	}
	return m.topologyContexts[contextURL][serviceURL]
}

func (m *NodeHandshake) onSecureOutbounds(req message.RequestInterface) message.ReplyInterface {
	contextURL, serviceURL, err := getServiceUrls(req)
	if err != nil {
		return req.Fail(fmt.Sprintf("getServiceUrls: %v", err))
	}

	items, err := getSecureItems(req, "outbounds", true)
	if err != nil {
		return req.Fail(fmt.Sprintf("getSecureItems: %v", err))
	}

	replyKeys := datatype.New()
	var firstErr error
	for routeURL, item := range items {
		pubKey, err := m.secureOneOutbound(contextURL, serviceURL, item)
		if err != nil {
			if m.logger != nil {
				m.logger.Error("secureOneOutbound", "contextURL", contextURL.String(), "routeURL", routeURL, "error", err)
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		replyKeys.Set(routeURL, pubKey)
	}
	if len(replyKeys) == 0 {
		return req.Fail(fmt.Sprintf("secure outbounds: %v", firstErr))
	}

	return req.Ok(datatype.New().Set("outbound-route-public-keys", replyKeys))
}

// secureOneOutbound inverts one root outbound into an inbound on this dependency.
func (m *NodeHandshake) secureOneOutbound(contextURL, callerURL mushroom.TopologyURL, item outboundSecureItem) (string, error) {
	sourceURL, err := mushroom.Parse(item.SourceURL)
	if err != nil {
		return "", fmt.Errorf("mushroom.Parse(source-url %q): %w", item.SourceURL, err)
	}
	targetURL, err := mushroom.Parse(item.TargetURL)
	if err != nil {
		return "", fmt.Errorf("mushroom.Parse(target-url %q): %w", item.TargetURL, err)
	}

	// route of outbound should be in this service,
	// while dep is some other connection
	if !sourceURL.Equal(m.serviceURL, mushroom.SERVICE) {
		return "", fmt.Errorf(`routeUrl("%s").Equal(this.serviceURL: "%s")? false`, sourceURL, m.serviceURL)
	}
	// dep should be the caller serviceURL
	if !targetURL.Equal(callerURL, mushroom.SERVICE) {
		return "", fmt.Errorf(`depURL("%s").Equal(callerURL: "%s")? false`, targetURL, callerURL)
	}

	m.publicKeys[targetURL.As(mushroom.HANDLER).String()] = item.PublicKey

	depStatus := m.initiateDepServiceStatus(contextURL.String(), callerURL.As(mushroom.HANDLER))
	if depStatus.inbounds == nil {
		depStatus.inbounds = make(map[string]*InboundConnection)
	}

	depStatus.inbounds[targetURL.String()] = &InboundConnection{
		status: NewConnectionStatus(STATUS_ROUTE_WAITING),
		depURL: sourceURL,
		hmac:   item.HMAC,
	}

	pubKey, err := m.managerSelf.registerOutboundContext(sourceURL, targetURL, item.HMAC, item.PublicKey)
	if err != nil {
		return "", fmt.Errorf("registerOutboundContext(%q): %w", targetURL.String(), err)
	}
	if m.publicKeys[sourceURL.As(mushroom.HANDLER).String()] != pubKey {
		m.publicKeys[sourceURL.As(mushroom.HANDLER).String()] = pubKey
	}
	depStatus.inbounds[targetURL.String()].status.Set(STATUS_ROUTE_SECURED)
	depStatus.inbounds[targetURL.String()].cacheHash = m.computeOutboundCacheHash(sourceURL, targetURL, item.HMAC)

	return pubKey, nil
}

// allowCaller ensures this manager's CURVE public key is listed in dep's
// parameters.allowed so the dep manager handler can authenticate us.
func (m *NodeHandshake) allowCaller(depStatus *ServiceStatus) error {
	if m.topology == nil {
		return fmt.Errorf("topology is nil")
	}
	if m.managerSelf.PublicKey() == "" {
		return fmt.Errorf("manager public key is empty")
	}

	depServiceURL := depStatus.serviceURL.As(mushroom.SERVICE)
	depService, err := m.topology.Service(depServiceURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service(%q): %w", depServiceURL.AsDereference().String(), err)
	}

	// First if public key is not set, set it
	updated := false
	if !mushroom.IsAllowedClientPublicKey(&depService, m.managerSelf.PublicKey(), config.ServiceManagerCategory) {
		mushroom.AddAllowedPublicKey(&depService, m.serviceURL, m.serviceURL.ResourcePublicKey())
		if err := m.topology.SetService(depService); err != nil {
			return fmt.Errorf("topology.SetService(%q): %w", depService.Name, err)
		}
		updated = true
	}

	if depService.Parameters != nil {
		if pubKey, ok := depService.Parameters[ManagerPublicKeyParam].(string); ok && pubKey != "" {
			if m.publicKeys[depStatus.serviceURL.String()] != pubKey {
				m.publicKeys[depStatus.serviceURL.String()] = pubKey

				if depStatus.managerCon.client != nil {
					if err := depStatus.managerCon.client.Close(); err != nil {
						return fmt.Errorf("managerCon.client.Close: %w", err)
					}
				}
				if err := m.setManagerClient(depStatus); err != nil {
					return fmt.Errorf("setManagerClient: %w", err)
				}

				updated = true
			}
		}
	}

	if !updated {
		return fmt.Errorf("the service public key in topology, and dep's public key allowed in managerCon, nothing to update")
	}

	return nil
}

func (m *NodeHandshake) setManagerClient(depStatus *ServiceStatus) error {
	depManagerEndpoint := depStatus.managerCon.endpoint
	if depManagerEndpoint == (message.Endpoint{}) {
		depServiceURL := depStatus.serviceURL.As(mushroom.SERVICE)

		depServiceConfig, err := m.topology.Service(depServiceURL.AsDereference().String())
		if err != nil {
			return fmt.Errorf("topology.Service(%q): %w", depServiceURL.AsDereference().String(), err)
		}
		depManagerEndpoint, err = ManagerEndpointForService(depServiceConfig)
		if err != nil {
			return fmt.Errorf("ManagerEndpointForService(%q): %w", depServiceConfig.Name, err)
		}
		depStatus.managerCon.endpoint = depManagerEndpoint
	}

	socket, err := protocolClient.New(
		depManagerEndpoint.Id,
		depManagerEndpoint.Port,
		protocolClient.SyncReplierType,
	)
	if err != nil {
		return fmt.Errorf("client.New: %w", err)
	}

	node := &topology.Client{Socket: socket}
	if m.publicKeys[depStatus.serviceURL.String()] != "" {
		node.Socket.Allow(m.publicKeys[depStatus.serviceURL.String()])
	}
	node.Socket.Secure(m.managerSelf.getCurveSecret())
	node.Timeout(m.effectiveHandshakeRequestTimeout(depStatus.protocol))
	node.Attempt(1)

	if depStatus.managerCon.hmac != "" {
		for _, cmd := range proxyManagerWhitelistCommands() {
			if err := node.Whitelist(cmd, depStatus.managerCon.hmac); err != nil {
				return fmt.Errorf(`handler.Whitelist("%s"): %v`, cmd, err)
			}
		}
	}

	depStatus.managerCon.client = node

	return nil
}

// whitelistCaller sends WhitelistCaller so this manager is allowed to call the dependency.
func (m *NodeHandshake) whitelistCaller(contextURL string, depStatus *ServiceStatus) error {
	// set the hmac secret for the manager connection
	if depStatus.managerCon.hmac == "" {
		depStatus.managerCon.hmac = message.GenerateSecret()
	}

	if err := m.setManagerClient(depStatus); err != nil {
		return fmt.Errorf("setManagerClient: %w", err)
	}

	params := datatype.New().
		Set("hmac-secret", depStatus.managerCon.hmac).
		Set("service-url", m.serviceURL.String()).
		Set("context-url", contextURL)

	if !m.serviceURL.Equal(contextURL, mushroom.SERVICE) {
		params.Set("computed-hash", depStatus.managerCon.hash)
	}

	msg := message.Request{
		Command:    WhitelistCaller,
		Parameters: params,
	}

	signature, err := message.Sign(msg.String(), m.managerSelf.getCurveSecret())
	if err != nil {
		return fmt.Errorf("message.Sign: %w", err)
	}
	msg.Parameters.Set("signature", signature)

	depStatus.managerCon.client.Timeout(probeTimeout(depStatus.protocol))

	reply, err := depStatus.managerCon.client.Request(&msg)
	if err != nil {
		return fmt.Errorf("socket.Request(%q): %w", WhitelistCaller, err)
	}
	if !reply.IsOK() {
		return fmt.Errorf("reply.Message: %s", reply.ErrorMessage())
	}

	return nil
}

func (m *NodeHandshake) debugSecureOutbounds(contextURL string, msg string) {
	if m.serviceURL.Equal(contextURL, mushroom.HANDLER) {
		return
	}
	fmt.Printf("%v", msg)
}

func (m *NodeHandshake) secureOutbounds(contextURL string, depStatus *ServiceStatus, outboundEvaluations map[string]EdgeConnectionMsg) {
	pending := make(map[string]*OutboundConnection)
	items := datatype.New()
	m.debugSecureOutbounds(contextURL, fmt.Sprintf("\tsecureOutbounds: %d amount\n", len(depStatus.outbounds)))
	for routeURL, outbound := range depStatus.outbounds {
		m.debugSecureOutbounds(contextURL, fmt.Sprintf("\tsecureOutbounds: Securing the %s route's outbound, current status: %s, hmac=%s\n", routeURL, outbound.status.Get(), outbound.hmac))
		if outbound.status.Get() == STATUS_ROUTE_CHECKING {
			m.debugSecureOutbounds(contextURL, fmt.Sprintf("\tsecureOutbounds: checking... skip\n"))
			continue
		}
		if outboundEvaluations[routeURL].Status == STATUS_ROUTE_SECURED {
			if outbound.status.Get() == STATUS_ROUTE_SECURED {
				outbound.status.Tick()
			} else {
				outbound.status.Set(STATUS_ROUTE_SECURED)
			}
			m.debugSecureOutbounds(contextURL, fmt.Sprintf("\tsecureOutbounds: secured... skip\n"))
			continue
		}
		publicKey := m.publicKeys[outbound.depURL.HandlerLink().String()]
		if publicKey == "" || outbound.hmac == "" {
			m.debugSecureOutbounds(contextURL, fmt.Sprintf("\tsecureOutbounds: public key is empty %v? or hmac is empty %v?... skip, the public key looked up at %s\n", publicKey == "", outbound.hmac == "", outbound.depURL.HandlerLink().String()))
			if m.logger != nil {
				m.logger.Error("secureOutbounds: missing public key or hmac", "contextURL", contextURL,
					"routeURL", routeURL, "outboundURL", outbound.depURL.String())
			}
			continue
		}
		outbound.status.Set(STATUS_ROUTE_CHECKING)
		pending[routeURL] = outbound
		items.Set(routeURL, datatype.New().
			Set("public-key", publicKey).
			Set("hmac", outbound.hmac).
			Set("source-url", routeURL).
			Set("target-url", outbound.depURL.String()))
	}
	m.debugSecureOutbounds(contextURL, fmt.Sprintf("\tsecureOutbounds: pending=%d\n", len(pending)))
	if len(pending) == 0 {
		return
	}
	if depStatus.managerCon == nil || depStatus.managerCon.client == nil {
		for _, outbound := range pending {
			outbound.status.Set(STATUS_ROUTE_UNSET)
		}
		if m.logger != nil {
			m.logger.Error("secureOutbounds: manager client is nil", "contextURL", contextURL)
		}
		return
	}

	depStatus.managerCon.lockGoroutine = true
	go func() {
		defer func() {
			depStatus.managerCon.lockGoroutine = false
		}()
		m.debugSecureOutbounds(contextURL, fmt.Sprintf("\tsecureOutbounds: requesting secure %d outbounds\n", len(items)))
		if err := m.requestSecureOutbounds(contextURL, depStatus.managerCon, pending, items); err != nil {
			if m.logger != nil {
				m.logger.Error("requestSecureOutbounds", "contextURL", contextURL, "routes", len(pending), "error", err)
			}
		}
	}()
}

func (m *NodeHandshake) computeOutboundCacheHash(routeURL, depURL mushroom.TopologyURL, hmac string) string {
	routePubKey := m.publicKeys[routeURL.HandlerLink().String()]
	depPubKey := m.publicKeys[depURL.HandlerLink().String()]

	return message.ComputeCacheHash(routeURL.String(), depURL.String(), routePubKey, depPubKey, hmac)
}

// this service as outbound of the dep, it needs to secure its own inbound.
// this one secures and requires security, before handshaking too.
func (m *NodeHandshake) prepareOutbound(outbound *OutboundConnection) error {
	outbound.hmac = message.GenerateSecret()

	// Secure inbound in this service, if its dep's outbound.
	cmd := outbound.depURL.AdditionalProps["command"]
	handlerCategory := outbound.depURL.HandlerLink().HandlerCategory()
	if handlerCategory == config.ServiceManagerCategory {
		if err := m.managerSelf.Whitelist(cmd, outbound.hmac); err != nil {
			return fmt.Errorf("Interface.Whitelist(%q): %w", cmd, err)
		}
	} else {
		publicKey, err := m.managerSelf.requireHandlerSecure(handlerCategory, 100*time.Millisecond)
		if err != nil {
			fmt.Printf("\t\tprepareOutbound: require secure for %s category failed: %v\n", handlerCategory, err)
			return fmt.Errorf("control.RequireSecure(%q): %w", handlerCategory, err)
		}
		if publicKey == "" {
			fmt.Printf("\t\tprepareOutbound: public key is empty for %s category\n", handlerCategory)
			return fmt.Errorf("control.RequireSecure(%q): public key is empty", handlerCategory)
		}
		zap.AuthDynamicAllow(outbound.depURL.HandlerLink().String())
		if err := m.managerSelf.requireHandlerWhitelist(handlerCategory, cmd, outbound.hmac, 100*time.Millisecond); err != nil {
			return fmt.Errorf("control.RequireWhitelist(%q): %w", cmd, err)
		}
		// the m's other handler is secured. expected it to be the root service.
		fmt.Printf("\t\tprepareOutbound: public key = %s for %s\n", publicKey, outbound.depURL.HandlerLink().String())
		m.publicKeys[outbound.depURL.HandlerLink().String()] = publicKey
	}

	return nil
}

func (m *NodeHandshake) requestSecureOutbounds(contextURL string, con *ManagerConnection, pending map[string]*OutboundConnection, items datatype.KeyValue) error {
	req := message.Request{
		Command: SecureOutbounds,
		Parameters: datatype.New().
			Set("context-url", contextURL).
			Set("service-url", m.serviceURL.String()).
			Set("outbounds", items),
	}

	unsetAll := func() {
		for _, outbound := range pending {
			outbound.status.Set(STATUS_ROUTE_UNSET)
		}
	}

	rep, err := con.client.Request(&req)
	fmt.Printf("\t\t\trequestSecureOutbounds: request(secure-outbounds) reply: %v, error: %v\n", rep.ErrorMessage(), err)
	if err != nil {
		unsetAll()
		return fmt.Errorf("request(secure-outbounds): %w", err)
	}
	if !rep.IsOK() {
		unsetAll()
		return fmt.Errorf("request(secure-outbounds): reply: %s", rep.ErrorMessage())
	}

	rawKeys, err := rep.ReplyParameters().NestedValue("outbound-route-public-keys")
	fmt.Printf("\t\t\trequestSecureOutbounds: rawKeys: %v, error: %v\n", rawKeys.String(), err)
	if err != nil {
		unsetAll()
		return fmt.Errorf("request(secure-outbounds).ReplyParameters().NestedValue('outbound-route-public-keys'): %w", err)
	}
	keys := map[string]string{}
	if err := rawKeys.Interface(&keys); err != nil {
		unsetAll()
		return fmt.Errorf("outbound-route-public-keys.Interface: %w", err)
	}

	for routeURL, outbound := range pending {
		pubKey := keys[routeURL]
		if pubKey == "" {
			outbound.status.Set(STATUS_ROUTE_UNSET)
			if m.logger != nil {
				m.logger.Error("secureOutbounds: dependency did not secure route", "contextURL", contextURL, "routeURL", routeURL)
			}
			continue
		}
		routeTopology, err := mushroom.Parse(routeURL)
		if err != nil {
			outbound.status.Set(STATUS_ROUTE_UNSET)
			if m.logger != nil {
				m.logger.Error("secureOutbounds: mushroom.Parse", "contextURL", contextURL, "routeURL", routeURL, "error", err)
			}
			continue
		}
		m.publicKeys[routeTopology.As(mushroom.HANDLER).String()] = pubKey
		zap.AuthCurveAdd(outbound.depURL.As(mushroom.HANDLER).String(), pubKey, routeTopology.As(mushroom.HANDLER))
		outbound.status.Set(STATUS_ROUTE_SECURED)
		outbound.cacheHash = m.computeOutboundCacheHash(routeTopology, outbound.depURL, outbound.hmac)
	}

	return nil
}

func (m *NodeHandshake) evaluateStatus(node *topology.Client, contextURL string, depStatus *ServiceStatus) (ServiceStatusMsg, error) {
	node.Attempt(1)
	node.Timeout(m.effectiveHandshakeRequestTimeout(depStatus.protocol))
	rep, err := node.Request(&message.Request{
		Command: EvaluateStatus,
		Parameters: datatype.New().
			Set("context-url", contextURL).
			Set("service-url", m.serviceURL.String()).
			Set("dep-status", depStatus.toMsg()),
	})
	if err != nil {
		return ServiceStatusMsg{}, err
	}
	if !rep.IsOK() {
		return ServiceStatusMsg{}, fmt.Errorf("reply.Message: %s", rep.ErrorMessage())
	}

	var status ServiceStatusMsg
	statusKV, err := rep.ReplyParameters().NestedValue("dep-status")
	if err != nil {
		return ServiceStatusMsg{}, fmt.Errorf("reply.ReplyParameters().NestedValue(%q): %w", "dep-status", err)
	}
	err = statusKV.Interface(&status)
	if err != nil {
		return ServiceStatusMsg{}, fmt.Errorf("json.Unmarshal(%q): %w", statusKV.String(), err)
	}

	return status, nil
}

func (m *NodeHandshake) connectManager(contextURL string, depStatus *ServiceStatus, recursive ...bool) error {
	if depStatus.managerCon.halt {
		return nil
	}

	if len(recursive) == 0 {
		depStatus.managerCon.lockGoroutine = true
		defer func() {
			depStatus.managerCon.lockGoroutine = false
		}()
	}

	status := depStatus.managerCon.status.Get()

	if status == STATUS_MANAGER_UNSET || status == STATUS_MANAGER_NO_WHITELIST {
		err := m.whitelistCaller(contextURL, depStatus)
		if err != nil {
			if errors.Is(err, message.ErrNoCurveKey) {
				depStatus.managerCon.status.Set(STATUS_MANAGER_NOT_AUTH)
				return m.connectManager(contextURL, depStatus, true)
			} else {
				if status == STATUS_MANAGER_UNSET {
					depStatus.managerCon.status.Tick()
				} else {
					depStatus.managerCon.status.Set(STATUS_MANAGER_UNSET)
				}
			}
			return nil
		}
		depStatus.managerCon.status.Set(STATUS_MANAGER_WAITING)
		return nil
	} else if status == STATUS_MANAGER_NOT_AUTH {
		if err := m.topology.Reload(); err != nil {
			return fmt.Errorf("topology.Reload: %w", err)
		}

		err := m.allowCaller(depStatus)
		if err != nil {
			if errors.Is(err, message.ErrNoCurveKey) {
				depStatus.managerCon.status.Tick()
				// return m.connectManager(contextURL, depStatus, true)
				return fmt.Errorf("allowCaller(%q): message.ErrNoCurveKey: %w", depStatus.serviceURL.String(), err)
			} else {
				depStatus.managerCon.status.Set(STATUS_MANAGER_UNSET)
				// return m.connectManager(contextURL, depStatus, true)
				return fmt.Errorf("allowCaller(%q): other error: %w", depStatus.serviceURL.String(), err)
			}
		} else {
			// After setting the service, it needs to set the hmac keys
			depStatus.managerCon.status.Set(STATUS_MANAGER_UNSET)
			return m.connectManager(contextURL, depStatus, true)
		}
	} else {
		running, err := probeServiceRunning(depStatus.managerCon.client, depStatus.serviceURL)
		if err != nil {
			if errors.Is(err, message.ErrNoCurveKey) {
				depStatus.managerCon.status.Set(STATUS_MANAGER_NOT_AUTH)
				return fmt.Errorf("probeServiceRunning(%q): message.ErrNoCurveKey: %w", depStatus.serviceURL.String(), err)
			} else if errors.Is(err, message.ErrAccessDenied) {
				depStatus.managerCon.status.Set(STATUS_MANAGER_NO_WHITELIST)
				return fmt.Errorf("probeServiceRunning(%q): message.ErrAccessDenied: %w", depStatus.serviceURL.String(), err)
			} else {
				if m.logger != nil {
					m.logger.Error("probeServiceRunning", "contextURL", contextURL, "error", err)
				}
				if status == STATUS_MANAGER_UNSET {
					depStatus.managerCon.status.Tick()
				} else {
					depStatus.managerCon.status.Set(STATUS_MANAGER_UNSET)
				}
				return fmt.Errorf("probeServiceRunning(%q): %w", depStatus.serviceURL.String(), err)
			}
		}
		if !running {
			if status == STATUS_MANAGER_ERR {
				depStatus.managerCon.status.Tick()
			} else {
				depStatus.managerCon.status.Set(STATUS_MANAGER_ERR)
			}
			return fmt.Errorf("service %q is not running", depStatus.serviceURL.String())
		} else {
			depStatus.managerCon.status.Set(STATUS_MANAGER_SECURED)
		}
	}
	return nil
}

// securedDep returns depURL's service status in this context once its manager is connected.
func (m *NodeHandshake) getDepStatus(contextURL string, depURL mushroom.TopologyURL) *ServiceStatus {
	deps := m.topologyContexts[contextURL]

	for _, dep := range deps {
		if dep != nil && dep.serviceURL.Equal(depURL, mushroom.SERVICE) {
			return dep
		}
	}
	return nil
}

// securedDep returns depURL's service status in this context once its manager is connected.
func (m *NodeHandshake) securedDep(contextURL string, depURL mushroom.TopologyURL) (*ServiceStatus, error) {
	target := m.getDepStatus(contextURL, depURL)
	if target == nil {
		return nil, fmt.Errorf("dependency %q is not in context %q", depURL.String(), contextURL)
	}
	if target.managerCon == nil || target.managerCon.status.Get() != STATUS_MANAGER_SECURED {
		return nil, errDepManagerNotConnected
	}
	return target, nil
}

// getSecuredDepPublicKey returns the manager public key of depURL from this context's
// dependency list. The dependency's manager must already be connected by this handshaking node.
func (m *NodeHandshake) getSecuredDepPublicKey(contextURL string, depURL mushroom.TopologyURL) (string, error) {
	target, err := m.securedDep(contextURL, depURL)
	if err != nil {
		return "", err
	}

	pubKey := m.publicKeys[target.serviceURL.String()]
	if pubKey == "" {
		return "", fmt.Errorf("context %q dependency %q has no manager public key", contextURL, target.serviceURL.String())
	}
	return pubKey, nil
}

// secureOutboundCons asks the dependency A to allow dependency B to call it.
// Depdendency A has the outbounds to dependency B.
// According to the noPerfection principle, securety established by the inbounds always.
//
// Requires dependency B to be established before this call, checked in getPublicKey.
// Outbound edges whose route service matches an outbound connection are secured here too.
// A secured connection with a changed edge sends only the edges.
func (m *NodeHandshake) secureOutboundCons(contextURL string, depStatus *ServiceStatus, outboundEvaluations map[string]EdgeConnectionMsg, edgeEvaluations map[string]EdgeConnectionMsg) {
	pending := make(map[string]*OutboundConnection)
	items := datatype.New()
	// Routes whose manager connection is already known, or is included in this request.
	readyRoutes := map[string]struct{}{}
	for routeURL, outboundCon := range depStatus.outboundCons {
		evaluatedMsg := outboundEvaluations[routeURL]
		evaluated := evaluatedMsg.Status
		if evaluated == STATUS_MANAGER_SECURED || evaluated == STATUS_MANAGER_WAITING {
			// A crashed caller lost its outbound connection. The secured evaluation restores it.
			if evaluated == STATUS_MANAGER_SECURED && outboundCon.status.Get() == STATUS_MANAGER_UNSET {
				outboundCon.status.Set(STATUS_MANAGER_SECURED)
				outboundCon.cacheHash = evaluatedMsg.CacheHash
			} else if evaluated == STATUS_MANAGER_WAITING {
				outboundCon.status.Set(STATUS_MANAGER_WAITING)
			} else {
				if outboundCon.status.Get() == STATUS_MANAGER_SECURED {
					outboundCon.status.Tick()
				} else {
					outboundCon.status.Set(STATUS_MANAGER_SECURED)
				}
			}
			readyRoutes[routeURL] = struct{}{}
			continue
		}
		publicKey, err := m.getSecuredDepPublicKey(contextURL, outboundCon.depURL)
		if errors.Is(err, errDepManagerNotConnected) {
			fmt.Printf("\tsecureOutboundCons: inbound is not ready. trying to get pubkey of %s, which is outbound con of %s\n", depStatus.serviceURL.String(), outboundCon.depURL.String())
			continue
		}
		if err != nil {
			if m.logger != nil {
				m.logger.Error("secureOutboundCons: getDepPublicKey", "contextURL", contextURL, "routeURL", routeURL, "error", err)
			} else {
				fmt.Printf("\tsecureOutboundCons: get pub key err: %v\n", err)
			}
			continue
		}
		pending[routeURL] = outboundCon
		readyRoutes[routeURL] = struct{}{}
		items.Set(routeURL, datatype.New().
			Set("public-key", publicKey).
			Set("source-url", routeURL).
			Set("target-url", outboundCon.depURL.String()))
	}

	pendingEdges := make(map[string]*OutboundConnection)
	edgeItems := datatype.New()
	if edgeEvaluations != nil {
		for edgeRoute, edge := range depStatus.outboundEdges {
			if !outboundEdgeMatchesConnection(edgeRoute, readyRoutes) {
				continue
			}
			if !includeOutboundEdge(edge, edgeEvaluations[edgeRoute]) {
				fmt.Printf("\tsecureOutboundCons: included outbound edge failed, skip, edgeRoute=%s, evaluated=%s\n", edgeRoute, edgeEvaluations[edgeRoute].Status)
				continue
			}
			if edge.depURL.String() == "" {
				continue
			}
			pendingEdges[edgeRoute] = edge
			edgeItems.Set(edgeRoute, datatype.New().
				Set("source-url", edgeRoute).
				Set("target-url", edge.depURL.String()))
		}
	}
	if len(pending) == 0 && len(pendingEdges) == 0 {
		return
	}
	if depStatus.managerCon == nil || depStatus.managerCon.client == nil {
		if m.logger != nil {
			m.logger.Error("secureOutboundCons: manager client is nil", "contextURL", contextURL)
		}
		return
	}

	depStatus.managerCon.lockGoroutine = true
	go func() {
		defer func() {
			depStatus.managerCon.lockGoroutine = false
		}()
		fmt.Printf("\tsecureOutboundCons: request outbound con security\n")
		if err := m.requestSecureOutboundCons(contextURL, depStatus.managerCon.client, pending, items, pendingEdges, edgeItems); err != nil {
			if m.logger != nil {
				m.logger.Error("requestSecureOutboundCons", "contextURL", contextURL, "connections", len(pending), "edges", len(pendingEdges), "error", err)
			}
		}
	}()
}

// includeOutboundEdge applies the evaluated edge status on the root.
// route-unset becomes route-waiting and is not sent again.
// route-secured is already done. Every other status is sent with the outbound connection.
func includeOutboundEdge(edge *OutboundConnection, evaluated EdgeConnectionMsg) bool {
	fmt.Printf("\t\tincludeOutboundEdge: edgeRoute=%s, evaluated=%s\n", edge.status.Get(), evaluated.Status)
	switch evaluated.Status {
	case STATUS_ROUTE_SECURED:
		if edge.status.Get() == STATUS_ROUTE_SECURED {
			edge.status.Tick()
		} else {
			edge.status.Set(STATUS_ROUTE_SECURED)
			edge.cacheHash = evaluated.CacheHash
		}
		return false
	case STATUS_ROUTE_UNSET:
		edge.status.Set(STATUS_ROUTE_WAITING)
		return false
	default:
		if evaluated.Status != "" {
			edge.status.Set(evaluated.Status)
		}
		return true
	}
}

// outboundEdgeMatchesConnection reports whether an edge's route belongs to an outbound connection
// on the same service. Equal route keys match as well, including keys that are not mushroom URLs.
func outboundEdgeMatchesConnection(edgeRoute string, routes map[string]struct{}) bool {
	for conRoute := range routes {
		if edgeRoute == conRoute {
			return true
		}
		same, ok := sameRouteService(edgeRoute, conRoute)
		if ok && same {
			return true
		}
	}
	return false
}

func sameRouteService(a, b string) (bool, bool) {
	aURL, errA := mushroom.Parse(a)
	bURL, errB := mushroom.Parse(b)
	if errA != nil || errB != nil {
		return false, false
	}
	return aURL.As(mushroom.SERVICE).String() == bURL.As(mushroom.SERVICE).String(), true
}

// requestSecureOutboundCons sends every pending outbound connection to the one
// dependency in a single SecureOutboundCon request. The dependency applies each
// item on its own. A connection missing from the reply is set back to manager-unset.
// Pending edges travel in the same request as outbounds. Accepted edges become route-unset.
func (m *NodeHandshake) requestSecureOutboundCons(contextURL string, con *topology.Client, pending map[string]*OutboundConnection, items datatype.KeyValue, pendingEdges map[string]*OutboundConnection, edgeItems datatype.KeyValue) error {
	unsetAll := func() {
		for _, outboundCon := range pending {
			outboundCon.status.Set(STATUS_MANAGER_UNSET)
		}
	}

	fmt.Printf("\t\trequestSecureOutboundCons: request secure outbound connections >\n")

	params := datatype.New().
		Set("context-url", contextURL).
		Set("service-url", m.serviceURL.String())
	if len(pending) > 0 {
		params.Set("outbound-cons", items)
	}
	if len(pendingEdges) > 0 {
		params.Set("outbounds", edgeItems)
	}
	reply, err := con.Request(&message.Request{
		Command:    SecureOutboundCon,
		Parameters: params,
	})
	fmt.Printf("\t\trequestSecureOutboundCons: request secure outbound connections <\n")

	if err != nil {
		unsetAll()
		return fmt.Errorf("socket.Request(%q): %w", SecureOutboundCon, err)
	}
	if !reply.IsOK() {
		unsetAll()
		return fmt.Errorf("reply.Message: %s", reply.ErrorMessage())
	}

	if len(pending) > 0 {
		raw, err := reply.ReplyParameters().NestedValue("outbound-cons")
		if err != nil {
			unsetAll()
			return fmt.Errorf("reply.ReplyParameters().NestedValue('outbound-cons'): %w", err)
		}
		accepted := map[string]string{}
		if err := raw.Interface(&accepted); err != nil {
			unsetAll()
			return fmt.Errorf("outbound-cons.Interface: %w", err)
		}
		for routeURL, outboundCon := range pending {
			if accepted[routeURL] == "" {
				fmt.Printf("\t\trequestSecureOutboundCons: request secure outbound connections: unset %s\n", outboundCon.depURL.String())

				outboundCon.status.Set(STATUS_MANAGER_UNSET)
				continue
			}
			fmt.Printf("\t\trequestSecureOutboundCons: request secure outbound connections: waiting %s\n", outboundCon.depURL.String())
			outboundCon.status.Set(STATUS_MANAGER_WAITING)
		}
	}
	if len(pendingEdges) > 0 {
		raw, err := reply.ReplyParameters().NestedValue("outbounds")
		if err != nil {
			return fmt.Errorf("reply.ReplyParameters().NestedValue('outbounds'): %w", err)
		}
		accepted := map[string]string{}
		if err := raw.Interface(&accepted); err != nil {
			return fmt.Errorf("outbounds.Interface: %w", err)
		}

		// Edges the dependency recorded become route-unset. A missing edge stays as evaluated.
		acceptOutboundEdges(pendingEdges, accepted)
	}
	return nil
}

// acceptOutboundEdges marks edges the dependency recorded. A missing edge is left as evaluated.
func acceptOutboundEdges(pending map[string]*OutboundConnection, accepted map[string]string) {
	for routeURL, edge := range pending {
		if accepted[routeURL] == "" {
			continue
		}
		edge.status.Set(STATUS_ROUTE_UNSET)
	}
}

// onSecureOutboundCon is the dependency side of secureOutboundCon.
// The context should already exist from connectManager or evaluate-status.
// The other dependency is stored as a manager connection, not as an edge.
// This manager does not handshake that entry: it is an inbound caller, and
// only the context owner may call it.
func (m *NodeHandshake) onSecureOutboundCon(req message.RequestInterface) message.ReplyInterface {
	fmt.Printf("onSecureOutboundCon: >\n")
	contextURL, _, err := getServiceUrls(req)
	if err != nil {
		return req.Fail(fmt.Sprintf("getServiceUrls: %v", err))
	}

	accepted := datatype.New()
	acceptedEdges := datatype.New()
	var firstErr error
	if _, err := req.RouteParameters().NestedValue("outbound-cons"); err == nil {
		items, err := getSecureItems(req, "outbound-cons", false)
		if err != nil {
			firstErr = err
		} else {
			for routeURL, item := range items {
				if err := m.secureOneOutboundCon(contextURL, item); err != nil {
					if m.logger != nil {
						m.logger.Error("secureOneOutboundCon", "contextURL", contextURL.String(), "routeURL", routeURL, "error", err)
					}
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				fmt.Printf("onSecureOutboundCon: accepted %s\n", routeURL)
				accepted.Set(routeURL, STATUS_MANAGER_WAITING)
			}
		}
	}
	if _, err := req.RouteParameters().NestedValue("outbounds"); err == nil {
		items, err := getEdgeItems(req, "outbounds")
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			for routeURL, item := range items {
				if err := m.secureOneOutboundEdge(contextURL, item); err != nil {
					if m.logger != nil {
						m.logger.Error("secureOneOutboundEdge", "contextURL", contextURL.String(), "routeURL", routeURL, "error", err)
					}
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				fmt.Printf("onSecureOutboundCon: accepted edge %s\n", routeURL)
				acceptedEdges.Set(routeURL, STATUS_ROUTE_UNSET)
			}
		}
	}
	if len(accepted) == 0 && len(acceptedEdges) == 0 {
		return req.Fail(fmt.Sprintf("secure outbound connections: %v", firstErr))
	}
	reply := datatype.New()
	if len(accepted) > 0 {
		reply.Set("outbound-cons", accepted)
	}
	if len(acceptedEdges) > 0 {
		reply.Set("outbounds", acceptedEdges)
	}
	return req.Ok(reply)
}

// secureOneOutboundCon lets one outbound target's manager call this dependency.
func (m *NodeHandshake) secureOneOutboundCon(contextURL mushroom.TopologyURL, item outboundSecureItem) error {
	outboundDepURL, err := mushroom.Parse(item.TargetURL)
	if err != nil {
		return fmt.Errorf("mushroom.Parse(%q): %w", item.TargetURL, err)
	}

	managerLink := outboundDepURL.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
	zap.AuthCurveAdd(m.serviceURL.As(mushroom.HANDLER).String(), item.PublicKey, managerLink.As(mushroom.HANDLER))
	m.publicKeys[managerLink.String()] = item.PublicKey

	depStatus := m.initiateDepServiceStatus(contextURL.String(), managerLink)
	if depStatus.managerCon == nil {
		depStatus.managerCon = &ManagerConnection{}
		depStatus.managerCon.client = nil
	}
	if item.HMAC != "" {
		depStatus.managerCon.hmac = item.HMAC
	}
	depStatus.managerCon.status.Set(STATUS_MANAGER_WAITING)
	return nil
}

// secureOneOutboundEdge inverts one outbound edge into an inbound on the outbound target.
// The inbound waits at route-unset until a later handshake secures the route.
func (m *NodeHandshake) secureOneOutboundEdge(contextURL mushroom.TopologyURL, item outboundSecureItem) error {
	sourceURL, err := mushroom.Parse(item.SourceURL)
	if err != nil {
		return fmt.Errorf("mushroom.Parse(source-url %q): %w", item.SourceURL, err)
	}
	targetURL, err := mushroom.Parse(item.TargetURL)
	if err != nil {
		return fmt.Errorf("mushroom.Parse(target-url %q): %w", item.TargetURL, err)
	}

	managerLink := targetURL.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
	depStatus := m.initiateDepServiceStatus(contextURL.String(), managerLink)
	if depStatus.inbounds == nil {
		depStatus.inbounds = make(map[string]*InboundConnection)
	}
	depStatus.inbounds[targetURL.String()] = &InboundConnection{
		status: NewConnectionStatus(STATUS_ROUTE_UNSET),
		depURL: sourceURL,
	}
	return nil
}

// secureInboundCons asks the dependency that receives the inbound to open a manager
// connection back to the caller. It runs only when evaluation reports the caller is
// not known yet, or when a previous attempt was told the dependency is busy.
func (m *NodeHandshake) secureInboundCons(contextURL string, depStatus *ServiceStatus, inboundEvaluations map[string]EdgeConnectionMsg, edgeEvaluations map[string]EdgeConnectionMsg) {
	pending := make(map[string]*InboundConnection)
	items := datatype.New()
	readyRoutes := map[string]struct{}{}
	for routeURL, inboundCon := range depStatus.inboundCons {
		evaluatedMsg := inboundEvaluations[routeURL]
		evaluated := evaluatedMsg.Status
		// recover this service's status after the crash.
		if evaluated == STATUS_MANAGER_SECURED && inboundCon.status.Get() == STATUS_MANAGER_UNSET {
			fmt.Printf("\tsecureInboundCons: secured\n recovering")
			inboundCon.status.Set(STATUS_MANAGER_SECURED)
			inboundCon.cacheHash = evaluatedMsg.CacheHash
			readyRoutes[routeURL] = struct{}{}
			continue
		}
		if evaluated == STATUS_MANAGER_BUSY || evaluated == STATUS_MANAGER_WAITING || evaluated == STATUS_MANAGER_SECURED {
			inboundCon.status.Set(evaluated)
			readyRoutes[routeURL] = struct{}{}
			continue
		}
		target, err := m.securedDep(contextURL, inboundCon.depURL)
		if errors.Is(err, errDepManagerNotConnected) {
			fmt.Printf("\tsecureInboundCons: failed to get public key, target is not secured\n")
			inboundCon.status.Set(STATUS_MANAGER_UNSET)
			continue
		}
		if err != nil {
			if m.logger != nil {
				m.logger.Error("secureInboundCons: securedDep", "contextURL", contextURL, "routeURL", routeURL, "error", err)
			}
			continue
		}
		// The outbound needs to be secured.
		outboundCon, ok := target.outboundCons[inboundCon.depURL.String()]
		if !ok {
			inboundCon.status.Set(STATUS_MANAGER_UNSET)
			fmt.Printf("\tsecureInboundCons: outbound not found %s\n", inboundCon.depURL.String())
			continue
		}
		if outboundCon.status.Get() != STATUS_MANAGER_SECURED && outboundCon.status.Get() != STATUS_MANAGER_WAITING {
			inboundCon.status.Set(STATUS_MANAGER_UNSET)
			fmt.Printf("\tsecureInboundCons: outbound not secured and not waiting, skip... %s\n", inboundCon.depURL.String())
			continue
		}
		fmt.Printf("\tsecureInboundCons: outbound secured or waiting %s\n", inboundCon.depURL.String())
		publicKey := m.publicKeys[target.serviceURL.String()]
		endpoint := target.managerCon.endpoint
		if publicKey == "" || endpoint == (message.Endpoint{}) {
			inboundCon.status.Set(STATUS_MANAGER_UNSET)
			if m.logger != nil {
				m.logger.Error("secureInboundCons: missing public key or endpoint", "contextURL", contextURL, "routeURL", routeURL, "depURL", inboundCon.depURL.String())
			}
			continue
		}
		pending[routeURL] = inboundCon
		readyRoutes[routeURL] = struct{}{}
		items.Set(routeURL, datatype.New().
			Set("public-key", publicKey).
			Set("source-url", routeURL).
			Set("target-url", inboundCon.depURL.String()).
			Set("endpoint-id", endpoint.Id).
			Set("endpoint-port", fmt.Sprint(endpoint.Port)),
		)
	}

	pendingEdges := make(map[string]*InboundConnection)
	edgeItems := datatype.New()
	if edgeEvaluations != nil {
		for edgeRoute, edge := range depStatus.inboundEdges {
			if !outboundEdgeMatchesConnection(edgeRoute, readyRoutes) {
				continue
			}
			targetEdge := m.targetOutboundEdge(contextURL, edge)
			fmt.Printf("\tsecureInboundCons: get target outbound edge found? %v\n", targetEdge != nil)
			if !includeInboundEdge(edge, edgeEvaluations[edgeRoute], targetEdge) {
				fmt.Printf("\tsecureInboundCons: included inbound edge failed, skip, target edge found %v, evaluated=%s\n", targetEdge != nil, edgeEvaluations[edgeRoute].Status)
				continue
			}
			if edge.depURL.String() == "" {
				continue
			}
			pendingEdges[edgeRoute] = edge
			edgeItems.Set(edgeRoute, datatype.New().
				Set("source-url", edgeRoute).
				Set("target-url", edge.depURL.String()))
		}
	}
	fmt.Printf("\tsecureInboundCons: pending=%d, pendingEdges=%d to request\n", len(pending), len(pendingEdges))
	if len(pending) == 0 && len(pendingEdges) == 0 {
		return
	}

	depStatus.managerCon.lockGoroutine = true
	go func() {
		defer func() {
			depStatus.managerCon.lockGoroutine = false
		}()
		if err := m.requestSecureInboundCons(contextURL, depStatus.managerCon.client, pending, items, pendingEdges, edgeItems); err != nil {
			if m.logger != nil {
				m.logger.Error("requestSecureInboundCons", "contextURL", contextURL, "connections", len(pending), "edges", len(pendingEdges), "error", err)
			}
		}
	}()
}

// includeInboundEdge applies the evaluated inbound edge on the root.
// route-unset becomes route-waiting. route-secured is skipped, ticking when the root already matches.
// Any other status is sent. A status taken from evaluation also stores the computed hash on this edge
// and on the target's outbound edge.
func includeInboundEdge(edge *InboundConnection, evaluated EdgeConnectionMsg, targetEdge *OutboundConnection) bool {
	setHash := func() {
		if evaluated.CacheHash == "" {
			return
		}
		edge.cacheHash = evaluated.CacheHash
		if targetEdge != nil {
			targetEdge.cacheHash = evaluated.CacheHash
		}
	}
	switch evaluated.Status {
	case STATUS_ROUTE_SECURED:
		if edge.status.Get() == STATUS_ROUTE_SECURED {
			edge.status.Tick()
		} else {
			edge.status.Set(STATUS_ROUTE_SECURED)
			setHash()
		}
		return false
	case STATUS_ROUTE_UNSET:
		edge.status.Set(STATUS_ROUTE_WAITING)
		return false
	default:
		if evaluated.Status == "" {
			return true
		}
		if edge.status.Get() == evaluated.Status {
			edge.status.Tick()
		} else {
			edge.status.Set(evaluated.Status)
		}
		setHash()
		return true
	}
}

// targetOutboundEdge is the outbound edge on the inbound edge's target service.
func (m *NodeHandshake) targetOutboundEdge(contextURL string, edge *InboundConnection) *OutboundConnection {
	target := m.getDepStatus(contextURL, edge.depURL)
	if target == nil {
		return nil
	}
	return target.outboundEdges[edge.depURL.String()]
}

// requestSecureInboundCons sends every pending inbound connection to the one
// dependency in a single SecureInboundCon request. The reply maps each route to
// the hash the dependency computed. A connection missing from the reply is set
// back to manager-unset.
func (m *NodeHandshake) requestSecureInboundCons(contextURL string, con *topology.Client, pending map[string]*InboundConnection, items datatype.KeyValue, pendingEdges map[string]*InboundConnection, edgeItems datatype.KeyValue) error {
	unsetAll := func() {
		for _, inboundCon := range pending {
			inboundCon.status.Set(STATUS_MANAGER_UNSET)
		}
	}

	params := datatype.New().
		Set("context-url", contextURL).
		Set("service-url", m.serviceURL.String())
	if len(pending) > 0 {
		params.Set("inbound-cons", items)
	}
	if len(pendingEdges) > 0 {
		params.Set("inbounds", edgeItems)
	}
	reply, err := con.Request(&message.Request{
		Command:    SecureInboundCon,
		Parameters: params,
	})
	if err != nil {
		unsetAll()
		return fmt.Errorf("socket.Request(%q): %w", SecureInboundCon, err)
	}
	if !reply.IsOK() {
		unsetAll()
		return fmt.Errorf("reply.Message: %s", reply.ErrorMessage())
	}

	if len(pending) > 0 {
		raw, err := reply.ReplyParameters().NestedValue("inbound-cons")
		if err != nil {
			unsetAll()
			return fmt.Errorf("reply.ReplyParameters().NestedValue('inbound-cons'): %w", err)
		}
		accepted := map[string]string{}
		if err := raw.Interface(&accepted); err != nil {
			unsetAll()
			return fmt.Errorf("inbound-cons.Interface: %w", err)
		}
		for routeURL, inboundCon := range pending {
			hash := accepted[routeURL]
			if hash == "" {
				inboundCon.status.Set(STATUS_MANAGER_UNSET)
				continue
			}
			inboundCon.cacheHash = hash
			inboundCon.status.Set(STATUS_MANAGER_WAITING)

			target, _ := m.securedDep(contextURL, inboundCon.depURL)
			if target != nil {
				target.outboundCons[inboundCon.depURL.String()].cacheHash = hash
			}
		}
	}
	if len(pendingEdges) > 0 {
		raw, err := reply.ReplyParameters().NestedValue("inbounds")
		if err != nil {
			return fmt.Errorf("reply.ReplyParameters().NestedValue('inbounds'): %w", err)
		}
		accepted := map[string]string{}
		if err := raw.Interface(&accepted); err != nil {
			return fmt.Errorf("inbounds.Interface: %w", err)
		}
		acceptInboundEdges(pendingEdges, accepted)
	}
	return nil
}

// acceptInboundEdges marks edges the dependency recorded. A missing edge is left as evaluated.
func acceptInboundEdges(pending map[string]*InboundConnection, accepted map[string]string) {
	for routeURL, edge := range pending {
		if accepted[routeURL] == "" {
			continue
		}
		edge.status.Set(STATUS_ROUTE_UNSET)
	}
}

// onSecureInboundCon is the dependency side of secureInboundCons.
// Each accepted caller is stored as a manager connection with a client.
// handshakeDep connects that client afterwards.
func (m *NodeHandshake) onSecureInboundCon(req message.RequestInterface) message.ReplyInterface {
	fmt.Printf("onSecureInboundCon: >\n")
	contextURL, _, err := getServiceUrls(req)
	if err != nil {
		return req.Fail(fmt.Sprintf("getServiceUrls: %v", err))
	}

	accepted := datatype.New()
	acceptedEdges := datatype.New()
	var firstErr error
	if _, err := req.RouteParameters().NestedValue("inbound-cons"); err == nil {
		items, err := getSecureItems(req, "inbound-cons", false)
		if err != nil {
			firstErr = err
		} else {
			for routeURL, item := range items {
				hash, err := m.secureOneInboundCon(contextURL, item)
				if err != nil {
					if m.logger != nil && !errors.Is(err, errManagerConnectionBusy) {
						m.logger.Error("secureOneInboundCon", "contextURL", contextURL.String(), "routeURL", routeURL, "error", err)
					}
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				accepted.Set(routeURL, hash)
			}
		}
	}
	if _, err := req.RouteParameters().NestedValue("inbounds"); err == nil {
		items, err := getEdgeItems(req, "inbounds")
		fmt.Printf("onSecureInboundCon: inbounds parameter: %d amount, err? %v\n", len(items), err != nil)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			for routeURL, item := range items {
				if err := m.secureOneInboundEdge(contextURL, item); err != nil {
					if m.logger != nil {
						m.logger.Error("secureOneInboundEdge", "contextURL", contextURL.String(), "routeURL", routeURL, "error", err)
					}
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				acceptedEdges.Set(routeURL, STATUS_ROUTE_UNSET)
			}
		}
	} else {
		fmt.Printf("onSecureInboundCon: no inbound parameter\n")
	}
	if len(accepted) == 0 && len(acceptedEdges) == 0 {
		return req.Fail(fmt.Sprintf("secure inbound connections: %v", firstErr))
	}
	reply := datatype.New()
	if len(accepted) > 0 {
		reply.Set("inbound-cons", accepted)
	}
	if len(acceptedEdges) > 0 {
		reply.Set("inbounds", acceptedEdges)
		m.maybeStartBackgroundHandshake()
	}
	fmt.Printf("onSecureInboundCon: < %d accepted edges, %d accepted cons\n", len(acceptedEdges), len(accepted))
	return req.Ok(reply)
}

// secureOneInboundCon opens one manager connection to the inbound caller.
// A locked client is left in place and reported busy so the root comes back later.
func (m *NodeHandshake) secureOneInboundCon(contextURL mushroom.TopologyURL, item outboundSecureItem) (string, error) {
	if item.EndpointID == "" {
		return "", fmt.Errorf("endpoint-id is required")
	}
	port, err := strconv.ParseUint(item.EndpointPort, 10, 64)
	if err != nil {
		return "", fmt.Errorf("endpoint-port: %w", err)
	}
	inboundDepURL, err := mushroom.Parse(item.TargetURL)
	if err != nil {
		return "", fmt.Errorf("mushroom.Parse(%q): %w", item.TargetURL, err)
	}

	managerLink := inboundDepURL.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
	zap.AuthCurveAdd(m.serviceURL.As(mushroom.HANDLER).String(), item.PublicKey, managerLink.As(mushroom.HANDLER))
	m.publicKeys[managerLink.String()] = item.PublicKey

	depStatus := m.initiateDepServiceStatus(contextURL.String(), managerLink)
	if depStatus.managerCon != nil && depStatus.managerCon.client != nil && depStatus.managerCon.lockGoroutine {
		depStatus.managerCon.halt = true
		depStatus.managerCon.status.Set(STATUS_MANAGER_BUSY)
		return "", errManagerConnectionBusy
	}
	if depStatus.managerCon == nil {
		depStatus.managerCon = &ManagerConnection{}
	}
	depStatus.managerCon.halt = false
	if depStatus.managerCon.client != nil {
		_ = depStatus.managerCon.client.Close()
		depStatus.managerCon.client = nil
	}
	depStatus.managerCon.endpoint = message.NewEndpoint(item.EndpointID, port)
	depStatus.managerCon.hmac = message.GenerateSecret()
	if endpoint := depStatus.managerCon.endpoint; endpoint.IsIpc() {
		depStatus.protocol = "ipc"
	} else if endpoint.IsRemote() {
		depStatus.protocol = "tcp"
	} else {
		depStatus.protocol = "inproc"
	}
	if err := m.setManagerClient(depStatus); err != nil {
		return "", fmt.Errorf("setManagerClient: %w", err)
	}

	hash := message.ComputeCacheHash(
		m.serviceURL.String(),
		managerLink.String(),
		m.publicKeys[m.serviceURL.As(mushroom.HANDLER).String()],
		item.PublicKey,
		depStatus.managerCon.hmac,
	)
	depStatus.managerCon.hash = hash
	depStatus.managerCon.status.Set(STATUS_MANAGER_NO_WHITELIST)
	fmt.Printf("\tsecureOneInboundCon: set dep status at context=%s, depURL=%s\n", contextURL.String(), managerLink.String())
	fmt.Printf("\tsecureOneInboundCon: topology context status: %s\n", m.topologyContexts[contextURL.String()][managerLink.String()].managerCon.status.Get())

	return hash, nil
}

// secureOneInboundEdge inverts one inbound edge into an outbound on the inbound target.
func (m *NodeHandshake) secureOneInboundEdge(contextURL mushroom.TopologyURL, item outboundSecureItem) error {
	sourceURL, err := mushroom.Parse(item.SourceURL)
	if err != nil {
		return fmt.Errorf("mushroom.Parse(source-url %q): %w", item.SourceURL, err)
	}
	targetURL, err := mushroom.Parse(item.TargetURL)
	if err != nil {
		return fmt.Errorf("mushroom.Parse(target-url %q): %w", item.TargetURL, err)
	}

	managerLink := targetURL.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
	depStatus := m.initiateDepServiceStatus(contextURL.String(), managerLink)
	if depStatus.outbounds == nil {
		depStatus.outbounds = make(map[string]*OutboundConnection)
	}
	outbound := &OutboundConnection{
		status: NewConnectionStatus(STATUS_ROUTE_UNSET),
		depURL: sourceURL,
	}
	depStatus.outbounds[targetURL.String()] = outbound
	fmt.Printf("\t\tsecureOneInboundEdge: prepare outbound for target, received public key? %s\n", item.PublicKey)
	if err := m.prepareOutbound(outbound); err != nil {
		return fmt.Errorf("prepareOutbound(%q): %w", sourceURL.String(), err)
	}
	fmt.Printf("\t\tsecureOneInboundEdge: prepared outbound for target hmac is %s in depStatus[%s] = %s\n\n\n\n", outbound.hmac, targetURL.String(), depStatus.outbounds[targetURL.String()].hmac)
	return nil
}

func (m *NodeHandshake) handshakeDep(contextURL string, depStatus *ServiceStatus) {
	preStatus := depStatus.managerCon.status.Get()
	// first we ensure the manager is connected
	if err := m.connectManager(contextURL, depStatus); err != nil {
		if m.logger != nil {
			m.logger.Error("connectManager", "contextURL", contextURL, "error", err)
		}
	}
	afterStatus := depStatus.managerCon.status.Get()
	if preStatus != afterStatus {
		// dependency disconnected
		if preStatus == STATUS_MANAGER_SECURED {
			fmt.Printf("\thandshakeDep: !!!! Dependency disconnected after secure establishment. URL=%s, status=%s\n", depStatus.serviceURL.String(), afterStatus)
			if len(depStatus.inboundCons) > 0 {
				fmt.Printf("\thandshakeDep: Has inbound connections to reset\n")
				for _, inboundCon := range depStatus.inboundCons {
					inboundCon.status.Set(STATUS_MANAGER_UNSET)
					inboundCon.cacheHash = ""
					inboundCon.hmac = ""
					target := m.getDepStatus(contextURL, inboundCon.depURL)
					fmt.Printf("\thandshakeDep: resetting the outbound connection. outbound con: %s found? %v\n", inboundCon.depURL.String(), target != nil)
					if target == nil {
						if m.logger != nil {
							m.logger.Error("disconnected: getManagerCon(inboundCon.target) not found")
						} else {
							fmt.Printf("\thandshakeDep: disconnected: getManagerCon(inboundCon.target) not found")
						}
					} else {
						_, ok := target.outboundCons[inboundCon.depURL.String()]
						if !ok {
							fmt.Printf("\thandshakeDep: outbound connection not found\n")
						} else {
							fmt.Printf("\thandshakeDep: resetting outbound cons too\n")
							target.outboundCons[inboundCon.depURL.String()].status.Set(STATUS_MANAGER_ERR)
							target.outboundCons[inboundCon.depURL.String()].cacheHash = ""
							target.outboundCons[inboundCon.depURL.String()].hmac = ""
						}
					}
				}
			}

			if len(depStatus.outboundCons) > 0 {
				fmt.Printf("\thandshakeDep: Has outbound connections to reset\n")
				for _, inboundCon := range depStatus.outboundCons {
					inboundCon.status.Set(STATUS_MANAGER_UNSET)
					inboundCon.cacheHash = ""
					inboundCon.hmac = ""
					target := m.getDepStatus(contextURL, inboundCon.depURL)
					fmt.Printf("\thandshakeDep: resetting the inbound connection. outbound con: %s found? %v\n", inboundCon.depURL.String(), target != nil)
					if target == nil {
						if m.logger != nil {
							m.logger.Error("disconnected: getManagerCon(inboundCon.target) not found")
						} else {
							fmt.Printf("\thandshakeDep: disconnected: getManagerCon(inboundCon.target) not found")
						}
					} else {
						_, ok := target.inboundCons[inboundCon.depURL.String()]
						if !ok {
							fmt.Printf("\thandshakeDep: inbound connection not found\n")
						} else {
							target.inboundCons[inboundCon.depURL.String()].status.Set(STATUS_MANAGER_ERR)
							target.inboundCons[inboundCon.depURL.String()].cacheHash = ""
							target.inboundCons[inboundCon.depURL.String()].hmac = ""
						}
					}
				}
			}
		} else {
			fmt.Printf("\thandshakeDep: !!!Dependency status changed. StatusChange(%s -> %s), URL=%s\n", preStatus, afterStatus, depStatus.serviceURL.String())
		}
	}

	if depStatus.managerCon.halt {
		return
	}

	if depStatus.managerCon.status.Get() == STATUS_MANAGER_SECURED {
		// Just in case if evaluateStatus is taking longer time
		depStatus.managerCon.lockGoroutine = true
		status, err := m.evaluateStatus(depStatus.managerCon.client, contextURL, depStatus)
		depStatus.managerCon.lockGoroutine = false
		if err != nil { // do not check for error about connection issue, since connectManager should do it
			if m.logger != nil {
				m.logger.Error("evaluateStatus", "contextURL", contextURL, "error", err)
			}
		} else {
			if len(depStatus.outbounds) > 0 {
				m.debugSecureOutbounds(contextURL, fmt.Sprintf("handshakeDep: has outbounds connect them. service = %s\n", depStatus.serviceURL.String()))
				if status.Outbounds == nil {
					if m.logger != nil {
						m.logger.Error("dependency not returned evaluated outbounds when trying to call secureOutbounds", "contextURL", contextURL, "depURL", depStatus.serviceURL.String())
					}
				} else {
					m.secureOutbounds(contextURL, depStatus, status.Outbounds)
				}
			}
			if len(depStatus.inboundCons) > 0 {
				if status.InboundCons == nil {
					if m.logger != nil {
						m.logger.Error("dependency not returned evaluated inbound connections when trying to call secureInboundCons", "contextURL", contextURL, "depURL", depStatus.serviceURL.String())
					}
				} else {
					fmt.Printf("handshakedep: has inbound connections. service = %s\n", depStatus.serviceURL.String())
					for _, inboundCon := range depStatus.inboundCons {
						fmt.Printf("               inbound URL = %s, status = %s\n", inboundCon.depURL.String(), inboundCon.status.Get())
					}
					for edgeRoute, inboundEdge := range depStatus.inboundEdges {
						fmt.Printf("               inbound edge %s -> %s, status = %s\n", edgeRoute, inboundEdge.depURL.String(), inboundEdge.status.Get())
					}
					if len(depStatus.inboundEdges) > 0 && status.InboundEdges == nil && m.logger != nil {
						m.logger.Error("dependency not returned evaluated inbound edges when trying to call secureInboundCon", "contextURL", contextURL, "depURL", depStatus.serviceURL.String())
					}
					m.secureInboundCons(contextURL, depStatus, status.InboundCons, status.InboundEdges)
				}
			}
			if len(depStatus.outboundCons) > 0 {
				if status.OutboundCons == nil {
					if m.logger != nil {
						m.logger.Error("dependency not returned evaluated outbound connections when trying to call secureOutboundCon", "contextURL", contextURL, "depURL", depStatus.serviceURL.String())
					}
				} else {
					fmt.Printf("handshakedep: has outbound connections. service = %s\n", depStatus.serviceURL.String())
					for _, outboundCon := range depStatus.outboundCons {
						fmt.Printf("               outbound URL = %s, status = %s\n", outboundCon.depURL.String(), outboundCon.status.Get())
					}
					for edgeRoute, outboundEdge := range depStatus.outboundEdges {
						fmt.Printf("               outbound edge %s -> %s, status = %s\n", edgeRoute, outboundEdge.depURL.String(), outboundEdge.status.Get())
					}
					if len(depStatus.outboundEdges) > 0 && status.OutboundEdges == nil && m.logger != nil {
						m.logger.Error("dependency not returned evaluated outbound edges when trying to call secureOutboundCon", "contextURL", contextURL, "depURL", depStatus.serviceURL.String())
					}
					m.secureOutboundCons(contextURL, depStatus, status.OutboundCons, status.OutboundEdges)
				}
			}
		}
	}
}

// Handshake waits for deps to become running and exchanges HMAC secrets.
func (m *NodeHandshake) Handshake() error {
	m.handshakeMu.Lock()
	defer m.handshakeMu.Unlock()

	for contextURL, deps := range m.topologyContexts {
		for _, depStatus := range deps {
			// if context is dependency, then context setter handshakes with it so skip here.
			if !depStatus.isHandshakeable(contextURL, m.serviceURL.String()) {
				fmt.Printf("Dependency not handshakeable, skipping... service = %s, context = %s\n", depStatus.serviceURL.String(), contextURL)
				continue
			}

			if !depStatus.managerCon.lockGoroutine {
				go m.handshakeDep(contextURL, depStatus)
			}
		}
	}

	m.maybeStartBackgroundHandshake()
	return nil
}
