package manager

import (
	"errors"
	"fmt"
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
	handshakeMu             sync.Mutex
}

// outboundSecureItem is one route inside a SecureOutbounds request.
// The request map is keyed by the dependency route URL, which is also source-url.
type outboundSecureItem struct {
	PublicKey string `json:"public-key"`
	HMAC      string `json:"hmac"`
	SourceURL string `json:"source-url"`
	TargetURL string `json:"target-url"`
}

// errDepManagerNotConnected means the dependency's manager is not connected yet.
var errDepManagerNotConnected = errors.New("dependency manager is not connected")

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
						err = h.prepareOutbound(contextURL, route, &outboundConnection)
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

func (m *NodeHandshake) onWhitelistCaller(req message.RequestInterface) message.ReplyInterface {
	if m.topology == nil {
		return req.Fail("topology is nil")
	}
	_, callerURL, err := getServiceUrls(req)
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
	if len(status.OutboundCons) > 0 {
		if contextURL.Equal(callerURL, mushroom.HANDLER) {
			// Invert the caller's outbound connection into the outbound target's manager connection.
			// That connection has no client: status, hmac, and computed hash only.
			for routeURL, outboundCon := range status.OutboundCons {
				managerCon := m.getManagerCon(contextURL, outboundCon.DepURL)
				if managerCon == nil {
					outboundCon.Status = STATUS_MANAGER_NOT_FOUND
					status.OutboundCons[routeURL] = outboundCon
					continue
				}
				switch managerCon.status.Get() {
				case STATUS_MANAGER_WAITING:
					outboundCon.Status = STATUS_MANAGER_WAITING
				case STATUS_MANAGER_SECURED:
					if outboundCon.Status == STATUS_MANAGER_SECURED && outboundCon.CacheHash != managerCon.hash {
						outboundCon.Status = STATUS_MANAGER_MISMATCH
					} else {
						// Includes a root that crashed back to unset: return secured and the computed hash.
						outboundCon.Status = STATUS_MANAGER_SECURED
						outboundCon.CacheHash = managerCon.hash
					}
				default:
					outboundCon.Status = managerCon.status.Get()
				}
				status.OutboundCons[routeURL] = outboundCon
			}
		} else {
			// Caller is not the context. Keepalive only a client-less manager connection for this caller.
			callerStatus := m.topologyContexts[contextURL.String()][callerURL.As(mushroom.HANDLER).String()]
			if callerStatus != nil && callerStatus.managerCon != nil && callerStatus.managerCon.client == nil {
				if callerStatus.managerCon.status.Get() == STATUS_MANAGER_SECURED {
					callerStatus.managerCon.status.Tick()
				} else {
					for routeURL, outboundCon := range status.OutboundCons {
						if outboundCon.Status == STATUS_MANAGER_CHECKING {
							continue
						}
						outboundCon.Status = STATUS_MANAGER_NOT_FOUND
						status.OutboundCons[routeURL] = outboundCon
					}
				}
			}
		}
	}
	// calculate the hash if all are connected
	return req.Ok(datatype.New().Set("dep-status", status))
}

// getManagerCon returns the manager connection from topology context for the dependency.
func (m *NodeHandshake) getManagerCon(contextURL mushroom.TopologyURL, depURL string) *ManagerConnection {
	targetURL, err := mushroom.Parse(depURL)
	if err != nil {
		return nil
	}
	managerURL := targetURL.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
	target := m.topologyContexts[contextURL.String()][managerURL.String()]
	if target == nil {
		return nil
	}
	return target.managerCon
}

// func (m *NodeHandshake) onSecureInbounds(req message.RequestInterface) message.ReplyInterface {
// 	if m.topology == nil {
// 		return req.Fail("topology is nil")
// 	}
// 	managerRawURL, err := req.RouteParameters().StringValue("service-url")
// 	if err != nil {
// 		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('manager-url'): %v", err))
// 	}
// 	if managerRawURL == "" {
// 		return req.Fail("manager-url is required")
// 	}
// 	managerURL, err := mushroom.Parse(managerRawURL)
// 	if err != nil {
// 		return req.Fail(fmt.Sprintf("mushroom.Parse(%q): %v", managerRawURL, err))
// 	}
// 	if !managerURL.IsHandlerExist() {
// 		return req.Fail("manager-url must include a handler category")
// 	}
// 	if managerURL.HandlerCategory() != config.ServiceManagerCategory {
// 		return req.Fail(fmt.Sprintf("manager-url handler category must be %q", config.ServiceManagerCategory))
// 	}

// 	inboundsRaw, err := req.RouteParameters().NestedValue("in-inbounds")
// 	if err != nil {
// 		return req.Fail(fmt.Sprintf("req.RouteParameters().NestedValue('in-inbounds'): %v", err))
// 	}
// 	inbounds := make(map[string]RouteCredential)
// 	if err := inboundsRaw.Interface(&inbounds); err != nil {
// 		return req.Fail(fmt.Sprintf("inboundsRaw.Interface: %v", err))
// 	}

// 	selfService, err := m.managerSelf.selfService()
// 	if err != nil {
// 		return req.Fail(fmt.Sprintf("selfService: %v", err))
// 	}
// 	controlTimeout := handlerControlTimeout(selfService)

// 	replyInbounds := make(map[string]string, len(inbounds))
// 	for depRoute, cred := range inbounds {
// 		routeURL, err := mushroom.Parse(depRoute)
// 		if err != nil {
// 			return req.Fail(fmt.Sprintf("mushroom.Parse(%q): %v", depRoute, err))
// 		}
// 		pubKey, err := m.secureInbound(routeURL, cred.Secret, controlTimeout)
// 		if err != nil {
// 			return req.Fail(fmt.Sprintf("secureInbound(%q): %v", depRoute, err))
// 		}
// 		if cred.PublicKey != "" {
// 			if err := m.allowPublicKey(cred.RouteURL, routeURL, cred.PublicKey); err != nil {
// 				return req.Fail(fmt.Sprintf("allowPublicKey(%q): %v", depRoute, err))
// 			}
// 		}
// 		replyInbounds[depRoute] = pubKey
// 	}

// 	return req.Ok(datatype.New().Set("inbounds", replyInbounds).Set("outbounds", replyOutbounds))
// }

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

	// return req.Ok(datatype.New().Set("inbounds", replyInbounds).Set("outbounds", replyOutbounds))

	// func (m *NodeHandshake) onSecureEdges(req message.RequestInterface) message.ReplyInterface {
	// 	if m.topology == nil {
	// 		return req.Fail("topology is nil")
	// 	}

	// 	progress, _ := req.RouteParameters().StringValue(SecureEdgesProgressParam)
	// 	if progress == "" {
	// 		return req.Fail("progress is required")
	// 	}

	//		switch progress {
	//		case SecureEdgesProgressManagerInDeps:
	//			outboundsRaw, err := req.RouteParameters().NestedValue("outbounds")
	//			if err != nil {
	//				return req.Fail(fmt.Sprintf("req.RouteParameters().NestedValue('outbounds'): %v", err))
	//			}
	//			outbounds := make(map[string]string)
	//			if err := outboundsRaw.Interface(&outbounds); err != nil {
	//				return req.Fail(fmt.Sprintf("outboundsRaw.Interface: %v", err))
	//			}
	//			for depRoute, depURL := range outbounds {
	//				if depURL == "" {
	//					return req.Fail(fmt.Sprintf("outbound %q has no dep", depRoute))
	//				}
	//				if err := m.allowOutboundManager(depURL); err != nil {
	//					return req.Fail(fmt.Sprintf("allowOutboundManager(%q from %q): %v", depURL, depRoute, err))
	//				}
	//			}
	//			return req.Ok(datatype.New())
	//		case SecureEdgesProgressDepsInDeps:
	//			inboundsRaw, err := req.RouteParameters().NestedValue("inbounds")
	//			if err != nil {
	//				return req.Fail(fmt.Sprintf("req.RouteParameters().NestedValue('inbounds'): %v", err))
	//			}
	//			inbounds := make(map[string]string)
	//			if err := inboundsRaw.Interface(&inbounds); err != nil {
	//				return req.Fail(fmt.Sprintf("inboundsRaw.Interface: %v", err))
	//			}
	//			grouped := make(map[string]map[string]string)
	//			for protectedRouteURL, inboundRouteURL := range inbounds {
	//				inboundURL, err := asTopologyURL(inboundRouteURL, m.topology)
	//				if err != nil {
	//					return req.Fail(fmt.Sprintf("asTopologyURL(%q): %v", inboundRouteURL, err))
	//				}
	//				depURL := inboundURL.As(mushroom.SERVICE).AsDereference().String()
	//				if grouped[depURL] == nil {
	//					grouped[depURL] = make(map[string]string)
	//				}
	//				grouped[depURL][protectedRouteURL] = inboundRouteURL
	//			}
	//			for depURL, callerInbounds := range grouped {
	//				if err := m.handshakeCallerInboundDep(depURL, callerInbounds); err != nil {
	//					return req.Fail(fmt.Sprintf("handshakeCallerInboundDep(%q): %v", depURL, err))
	//				}
	//			}
	//			return req.Ok(datatype.New())
	//		default:
	//			return req.Fail(fmt.Sprintf("unknown secure-edges progress %q", progress))
	//		}
	//	}
}

// func (m *NodeHandshake) allowOutboundManager(outboundRouteURL string) error {
// 	outboundURL, err := mushroom.Parse(outboundRouteURL)
// 	if err != nil {
// 		return fmt.Errorf("mushroom.Parse(%q): %w", outboundRouteURL, err)
// 	}

// 	managerLink := outboundURL.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
// 	pubKey, err := getPublicKeyFromConfig(managerLink.String(), m.topology)
// 	if err != nil {
// 		return fmt.Errorf("getPublicKeyFromConfig(%q): %w", managerLink.String(), err)
// 	}
// 	if pubKey == "" {
// 		return fmt.Errorf("manager public key is empty for %q", managerLink.String())
// 	}

// 	zap.AuthCurveAdd(m.serviceURL.As(mushroom.HANDLER).String(), pubKey, managerLink.As(mushroom.HANDLER))
// 	return nil
// }

// // inbound url within this service is secured. Whitelist is set.
// //
// // Example (dep-service: entrypoint-proxy, this-service: hello-world)
// //
// //	Outbounds[entrypoint-proxy.main.hello] = {
// //	  RouteURL: entrypoint-proxy.main.hello,
// //	  PublicKey: hello-world.main.public-key,
// //	  Secret: hello-world.main.secret,
// //	}
// //
// // Outbounds to this service from dep. On WhitelistCaller, the service registers inOutbounds.
// // onWhitelistCaller should return the public key of the entrypoint-proxy.main.hello handler.
// // And here it will be recorded as allow via a control.
// func (m *NodeHandshake) secureInbound(inboundURL mushroom.TopologyURL, secret string, controlTimeout time.Duration) (string, error) {
// 	if !inboundURL.IsRouteExist() {
// 		return "", fmt.Errorf("inboundURL.IsRouteExist() is false: %q", inboundURL.String())
// 	}
// 	selfServiceURL, err := asTopologyURL(m.serviceURL.String(), m.topology)
// 	if err != nil {
// 		return "", fmt.Errorf("asTopologyURL(self): %w", err)
// 	}
// 	if !inboundURL.Equal(selfServiceURL, mushroom.SERVICE) {
// 		return "", fmt.Errorf("inbound route %q is not on this service", inboundURL.String())
// 	}

// 	cmd := inboundURL.AdditionalProps["command"]

// 	handlerCategory := inboundURL.HandlerLink().HandlerCategory()
// 	if handlerCategory == config.ServiceManagerCategory {
// 		if err := m.managerSelf.Whitelist(cmd, secret); err != nil {
// 			return "", fmt.Errorf("Interface.Whitelist(%q): %w", cmd, err)
// 		}
// 		return m.managerSelf.PublicKey(), nil
// 	}

// 	publicKey, err := m.managerSelf.requireHandlerSecure(handlerCategory, controlTimeout)
// 	if err != nil {
// 		return "", fmt.Errorf("control.RequireSecure(%q): %w", handlerCategory, err)
// 	}
// 	zap.AuthDynamicAllow(inboundURL.HandlerLink().String())
// 	if err := m.managerSelf.requireHandlerWhitelist(handlerCategory, cmd, secret, controlTimeout); err != nil {
// 		return "", fmt.Errorf("control.RequireWhitelist(%q): %w", cmd, err)
// 	}
// 	return publicKey, nil
// }

// func (m *NodeHandshake) managerControlClient() (*protocolClient.Control, error) {
// 	service, err := m.managerSelf.selfService()
// 	if err != nil {
// 		return nil, fmt.Errorf("selfService: %w", err)
// 	}
// 	managerHandler, err := service.HandlerByCategory(config.ServiceManagerCategory)
// 	if err != nil {
// 		return nil, fmt.Errorf("manager handler: %w", err)
// 	}
// 	ind, ok := managerHandler.AsIndependentHandler()
// 	if !ok {
// 		return nil, fmt.Errorf("manager handler is not independent")
// 	}
// 	controlEndpoint := protocolHandler.NewInternalControlEndpoint(ind.Endpoint)
// 	return protocolClient.NewControl(controlEndpoint.Id, controlEndpoint.Port)
// }

func (m *NodeHandshake) allowPublicKey(inboundURL, routeURL mushroom.TopologyURL, routePublicKey string) error {
	return nil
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
	node.Timeout(handshakeRequestTimeoutByProtocol(depStatus.protocol))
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

	msg := message.Request{
		Command: WhitelistCaller,
		Parameters: datatype.New().
			Set("hmac-secret", depStatus.managerCon.hmac).
			Set("service-url", m.serviceURL.String()).
			Set("context-url", contextURL),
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

func (m *NodeHandshake) secureInbounds(contextURL string, depStatus *ServiceStatus, inboundUpdates map[string]EdgeConnectionMsg) {
	for routeURL, inbound := range depStatus.inbounds {
		if inbound.status.Get() == STATUS_ROUTE_CHECKING {
			continue
		} else if inboundUpdates != nil && inboundUpdates[routeURL].Status == STATUS_ROUTE_SECURED {
			continue
		} else {
			// go func() {
			// 	if err := m.secureInbound(contextURL, routeURL, depStatus.managerCon, inbound); err != nil {
			// 		if m.logger != nil {
			// 			m.logger.Error("m.secureOutbound", "contextURL", contextURL,
			// 				"routeURL", routeURL, "outboundURL", inbound.depURL.String())
			// 		}
			// 	}
			// }()
		}
	}
}

func (m *NodeHandshake) secureOutbounds(contextURL string, depStatus *ServiceStatus, outboundEvaluations map[string]EdgeConnectionMsg) {
	pending := make(map[string]*OutboundConnection)
	items := datatype.New()
	for routeURL, outbound := range depStatus.outbounds {
		if outbound.status.Get() == STATUS_ROUTE_CHECKING {
			continue
		}
		if outboundEvaluations[routeURL].Status == STATUS_ROUTE_SECURED {
			if outbound.status.Get() == STATUS_ROUTE_SECURED {
				outbound.status.Tick()
			} else {
				outbound.status.Set(STATUS_ROUTE_SECURED)
			}
			continue
		}
		publicKey := m.publicKeys[outbound.depURL.HandlerLink().String()]
		if publicKey == "" || outbound.hmac == "" {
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
func (m *NodeHandshake) prepareOutbound(contextURL string, routeURL string, outbound *OutboundConnection) error {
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
			return fmt.Errorf("control.RequireSecure(%q): %w", handlerCategory, err)
		}
		zap.AuthDynamicAllow(outbound.depURL.HandlerLink().String())
		if err := m.managerSelf.requireHandlerWhitelist(handlerCategory, cmd, outbound.hmac, 100*time.Millisecond); err != nil {
			return fmt.Errorf("control.RequireWhitelist(%q): %w", cmd, err)
		}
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
	if err != nil {
		unsetAll()
		return fmt.Errorf("request(secure-outbounds): %w", err)
	}
	if !rep.IsOK() {
		unsetAll()
		return fmt.Errorf("request(secure-outbounds): reply: %s", rep.ErrorMessage())
	}

	rawKeys, err := rep.ReplyParameters().NestedValue("outbound-route-public-keys")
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

	// func (m *NodeHandshake) secureInbounds(depStatus *ServiceStatus) error {
	// 	inboundsAreMe, err := filterTopologyInbounds(m.topologyInbounds, depStatus.serviceURL, m.serviceURL, false)
	// 	if err != nil {
	// 		return fmt.Errorf("filterTopologyInbounds: %w", err)
	// 	}

	// 	inInbounds := make(map[string]RouteCredential)
	// 	for depRouteURL, inboundURL := range inboundsAreMe {
	// 		hmacSecret := message.GenerateSecret()
	// 		publicKey, err := m.prepareOutboundContext(inboundURL)
	// 		if err != nil {
	// 			return fmt.Errorf("prepareInboundCredential: %w", err)
	// 		}
	// 		inInbounds[depRouteURL] = RouteCredential{
	// 			RouteURL:  inboundURL.String(),
	// 			PublicKey: publicKey,
	// 			Secret:    hmacSecret,
	// 		}
	// 	}

	// 	msg := message.Request{
	// 		Command: WhitelistCaller,
	// 		Parameters: datatype.New().
	// 			Set("in-inbounds", inInbounds).
	// 	}

	// 	signature, err := message.Sign(msg.String(), m.curveSecretKey)
	// 	if err != nil {
	// 		return fmt.Errorf("message.Sign: %w", err)
	// 	}
	// 	msg.Parameters.Set("signature", signature)

	// 	reply, err := node.Request(&msg)
	// 	if err != nil {
	// 		return fmt.Errorf("socket.Request(%q): %w", WhitelistCaller, err)
	// 	}
	// 	if !reply.IsOK() {
	// 		return fmt.Errorf("reply.Message: %s", reply.ErrorMessage())
	// 	}

	// 	replyInboundsKV, err := reply.ReplyParameters().NestedValue("inbounds")
	// 	if err != nil {
	// 		replyInboundsKV = datatype.New()
	// 	}

	// 	for depRouteURL, cred := range inInbounds {
	// 		inboundInMeURL := cred.RouteURL
	// 		depPublicKey, err := replyInboundsKV.StringValue(depRouteURL)
	// 		if err != nil {
	// 			return fmt.Errorf("reply inbounds public key for %q: %w", depRouteURL, err)
	// 		}
	// 		if err := m.registerOutboundContext(cred.RouteURL, depRouteURL, cred.Secret, depPublicKey); err != nil {
	// 			return fmt.Errorf("registerOutboundContext(%q): %w", inboundInMeURL, err)
	// 		}
	// 	}

	return nil
}

// func (m *NodeHandshake) handshakeCallerInboundDep(depURL string, callerInbounds map[string]string) error {
// 	depFullURL, err := asTopologyURL(depURL, m.topology)
// 	if err != nil {
// 		return fmt.Errorf("asTopologyURL(%q): %w", depURL, err)
// 	}

// 	depServiceURL := depFullURL.As(mushroom.SERVICE)
// 	secret := message.GenerateSecret()

// 	m.managerSelf.setOutboundHmacSecret(depServiceURL.AsDereference().String(), secret)

// 	managerLink := m.serviceURL.New(config.ServiceManagerCategory)

// 	depServiceConfig, err := m.topology.Service(depServiceURL.AsDereference().String())
// 	if err != nil {
// 		return fmt.Errorf("topology.Service(%q): %w", depServiceURL.AsDereference().String(), err)
// 	}

// 	depManagerConfig, err := depServiceConfig.HandlerByCategory(config.ServiceManagerCategory)
// 	if err != nil {
// 		return fmt.Errorf("dep %q manager handler: %w", depServiceConfig.Name, err)
// 	}
// 	depManagerAsIndependent, ok := depManagerConfig.AsIndependentHandler()
// 	if !ok {
// 		return fmt.Errorf("dep %q manager handler is invalid", depServiceConfig.Name)
// 	}

// 	socket, err := protocolClient.New(
// 		depManagerAsIndependent.Endpoint.Id,
// 		depManagerAsIndependent.Endpoint.Port,
// 		protocolClient.HandlerType(depManagerAsIndependent.Type),
// 	)
// 	if err != nil {
// 		return fmt.Errorf("client.New: %w", err)
// 	}
// 	defer socket.Close()

// 	node := &topology.Client{Socket: socket}
// 	if depServiceConfig.Parameters != nil {
// 		if pubKey, ok := depServiceConfig.Parameters[ManagerPublicKeyParam].(string); ok && pubKey != "" {
// 			node.Socket.Allow(pubKey)
// 		}
// 	}
// 	node.Socket.Secure(m.curveSecretKey)
// 	node.Timeout(handshakeRequestTimeout(depServiceConfig))
// 	node.Attempt(1)

// 	selfService, err := m.managerSelf.selfService()
// 	if err != nil {
// 		return fmt.Errorf("selfService: %w", err)
// 	}

// 	inOutbounds := make(map[string]RouteCredential)
// 	for protectedRouteURL, inboundRouteURL := range callerInbounds {
// 		protectedURL, err := asTopologyURL(protectedRouteURL, m.topology)
// 		if err != nil {
// 			return fmt.Errorf("asTopologyURL(%q): %w", protectedRouteURL, err)
// 		}
// 		inboundURL, err := asTopologyURL(inboundRouteURL, m.topology)
// 		if err != nil {
// 			return fmt.Errorf("asTopologyURL(%q): %w", inboundRouteURL, err)
// 		}
// 		hmacSecret := message.GenerateSecret()
// 		publicKey, err := m.secureInbound(protectedURL, hmacSecret, handlerControlTimeout(selfService))
// 		if err != nil {
// 			return fmt.Errorf("secureInbound(%q): %w", protectedRouteURL, err)
// 		}
// 		inOutbounds[inboundURL.String()] = RouteCredential{
// 			RouteURL:  protectedURL.String(),
// 			PublicKey: publicKey,
// 			Secret:    hmacSecret,
// 		}
// 	}

// 	msg := message.Request{
// 		Command: WhitelistCaller,
// 		Parameters: datatype.New().
// 			Set("manager-hmac-secret", secret).
// 			Set("manager-url", managerLink.String()).
// 			Set("in-inbounds", map[string]RouteCredential{}).
// 			Set("in-outbounds", inOutbounds),
// 	}
// 	signature, err := message.Sign(msg.String(), m.curveSecretKey)
// 	if err != nil {
// 		return fmt.Errorf("message.Sign: %w", err)
// 	}
// 	msg.Parameters.Set("signature", signature)

// 	reply, err := node.Request(&msg)
// 	if err != nil {
// 		return fmt.Errorf("socket.Request(%q): %w", WhitelistCaller, err)
// 	}
// 	if !reply.IsOK() {
// 		return fmt.Errorf("reply.Message: %s", reply.ErrorMessage())
// 	}

// 	replyOutboundsKV, err := reply.ReplyParameters().NestedValue("outbounds")
// 	if err != nil {
// 		replyOutboundsKV = datatype.New()
// 	}

// 	for _, cred := range inOutbounds {
// 		protectedURL, err := mushroom.Parse(cred.RouteURL)
// 		if err != nil {
// 			return fmt.Errorf("mushroom.Parse(%q): %w", cred.RouteURL, err)
// 		}
// 		depPublicKey, err := replyOutboundsKV.StringValue(cred.RouteURL)
// 		if err != nil {
// 			return fmt.Errorf("reply outbounds public key for %q: %w", cred.RouteURL, err)
// 		}
// 		if err := m.allowPublicKey(cred.RouteURL, protectedURL, depPublicKey); err != nil {
// 			return fmt.Errorf("allowPublicKey(%q): %w", cred.RouteURL, err)
// 		}
// 	}

// 	return nil
// }

// func (m *NodeHandshake) whitelistDepsInDeps(depURL string) error {
// 	depFullURL, err := asTopologyURL(depURL, m.topology)
// 	if err != nil {
// 		return fmt.Errorf("asTopologyURL(%q): %w", depURL, err)
// 	}

// 	depServiceURL := depFullURL.As(mushroom.SERVICE)

// 	secret := m.managerSelf.getOutboundHmacSecret(depServiceURL.AsDereference().String())
// 	if secret == "" {
// 		return fmt.Errorf("dep %q has no self-in-deps handshake`` secret", depURL)
// 	}

// 	depServiceConfig, err := m.topology.Service(depServiceURL.AsDereference().String())
// 	if err != nil {
// 		return fmt.Errorf("topology.Service(%q): %w", depServiceURL.AsDereference().String(), err)
// 	}

// 	depManagerConfig, err := depServiceConfig.HandlerByCategory(config.ServiceManagerCategory)
// 	if err != nil {
// 		return fmt.Errorf("dep %q manager handler: %w", depServiceConfig.Name, err)
// 	}
// 	depManagerAsIndependent, ok := depManagerConfig.AsIndependentHandler()
// 	if !ok {
// 		return fmt.Errorf("dep %q manager handler is invalid", depServiceConfig.Name)
// 	}

// 	socket, err := protocolClient.New(
// 		depManagerAsIndependent.Endpoint.Id,
// 		depManagerAsIndependent.Endpoint.Port,
// 		protocolClient.HandlerType(depManagerAsIndependent.Type),
// 	)
// 	if err != nil {
// 		return fmt.Errorf("client.New: %w", err)
// 	}
// 	defer socket.Close()

// 	node := &topology.Client{Socket: socket}
// 	depManagerLink := depServiceURL.New(config.ServiceManagerCategory)
// 	pubKey, err := getPublicKeyFromConfig(depManagerLink.String(), m.topology)
// 	if err != nil {
// 		return fmt.Errorf("getPublicKeyFromConfig(%q): %w", depManagerLink.String(), err)
// 	}
// 	node.Socket.Allow(pubKey)
// 	node.Socket.Secure(m.curveSecretKey)
// 	node.Timeout(handshakeRequestTimeout(depServiceConfig))
// 	node.Attempt(1)

// 	depInbounds, err := filterTopologyInbounds(m.topologyInbounds, depServiceURL, m.serviceURL, true)
// 	if err != nil {
// 		return fmt.Errorf("filterTopologyInbounds: %w", err)
// 	}

// 	inbounds := make(map[string]string, len(depInbounds))
// 	for route, inboundURL := range depInbounds {
// 		inbounds[route] = inboundURL.String()
// 	}
// 	if len(inbounds) == 0 {
// 		return nil
// 	}

// 	if err := node.Socket.Whitelist(message.Any, secret); err != nil {
// 		return fmt.Errorf("socket.Whitelist(%q): %w", message.Any, err)
// 	}

// 	msg := message.Request{
// 		Command: SecureEdges,
// 		Parameters: datatype.New().
// 			Set(SecureEdgesProgressParam, SecureEdgesProgressDepsInDeps).
// 			Set("inbounds", inbounds),
// 	}

// 	reply, err := node.Request(&msg)
// 	if err != nil {
// 		return fmt.Errorf("socket.Request(%q): %w", SecureEdges, err)
// 	}
// 	if !reply.IsOK() {
// 		return fmt.Errorf("reply.Message: %s", reply.ErrorMessage())
// 	}
// 	return nil
// }

func (m *NodeHandshake) evaluateStatus(node *topology.Client, contextURL string, depStatus *ServiceStatus) (ServiceStatusMsg, error) {
	node.Attempt(1)
	node.Timeout(handshakeRequestTimeoutByProtocol(depStatus.protocol))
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

// getSecuredDepPublicKey returns the manager public key of depURL from this context's
// dependency list. The dependency's manager must already be connected by this handshaking node.
func (m *NodeHandshake) getSecuredDepPublicKey(contextURL string, depURL mushroom.TopologyURL) (string, error) {
	deps := m.topologyContexts[contextURL]
	if len(deps) == 0 {
		return "", fmt.Errorf("context %q has no dependencies", contextURL)
	}

	var target *ServiceStatus
	for _, dep := range deps {
		if dep != nil && dep.serviceURL.Equal(depURL, mushroom.SERVICE) {
			target = dep
			break
		}
	}
	if target == nil {
		return "", fmt.Errorf("dependency %q is not in context %q", depURL.String(), contextURL)
	}
	if target.managerCon == nil || target.managerCon.status.Get() != STATUS_MANAGER_SECURED {
		return "", errDepManagerNotConnected
	}

	pubKey := m.publicKeys[target.serviceURL.String()]
	if pubKey == "" {
		return "", fmt.Errorf("context %q dependency %q has no manager public key", contextURL, target.serviceURL.String())
	}
	return pubKey, nil
}

// inboundTargetOutboundEdge returns the outbound edge on the inbound caller
// that pairs with inboundEdge. The caller is inboundEdge.depURL. That outbound
// must be connected before this manager can secure the inbound edge.
// If manager is not connected then it returns nil.
func (m *NodeHandshake) inboundTargetOutboundEdge(contextURL, inboundRouteURL string, inboundEdge *InboundConnection) *OutboundConnection {
	if inboundEdge == nil {
		return nil
	}
	deps := m.topologyContexts[contextURL]
	var target *ServiceStatus
	for _, dep := range deps {
		if dep != nil && dep.serviceURL.Equal(inboundEdge.depURL, mushroom.SERVICE) {
			target = dep
			break
		}
	}
	if target == nil || target.managerCon.status.Get() != STATUS_MANAGER_SECURED {
		return nil
	}

	var byCallerRoute, byCalleeRoute *OutboundConnection
	for outboundRoute, outboundEdge := range target.outboundEdges {
		if outboundEdge == nil {
			continue
		}
		if inboundEdge.depURL.Equal(outboundRoute, mushroom.ROUTE) {
			byCallerRoute = outboundEdge

		}
		if outboundEdge.depURL.Equal(inboundRouteURL, mushroom.ROUTE) {
			byCalleeRoute = outboundEdge
		}
	}
	if byCallerRoute != nil {
		return byCallerRoute
	}
	return byCalleeRoute
}

// secureOutboundCons asks the dependency A to allow dependency B to call it.
// Depdendency A has the outbounds to dependency B.
// According to the noPerfection principle, securety established by the inbounds always.
//
// Requires dependency B to be established before this call, checked in getPublicKey.
func (m *NodeHandshake) secureOutboundCons(contextURL string, depStatus *ServiceStatus, outboundEvaluations map[string]EdgeConnectionMsg) {
	pending := make(map[string]*OutboundConnection)
	items := datatype.New()
	for routeURL, outboundCon := range depStatus.outboundCons {
		if outboundCon == nil || outboundCon.status.Get() == STATUS_MANAGER_CHECKING {
			continue
		}
		evaluatedMsg := outboundEvaluations[routeURL]
		evaluated := evaluatedMsg.Status
		if evaluated == STATUS_MANAGER_SECURED || evaluated == STATUS_MANAGER_WAITING {
			// A crashed caller lost its outbound connection. The secured evaluation restores it.
			if evaluated == STATUS_MANAGER_SECURED && outboundCon.status.Get() == STATUS_MANAGER_UNSET {
				outboundCon.status.Set(STATUS_MANAGER_SECURED)
				outboundCon.cacheHash = evaluatedMsg.CacheHash
			}
			continue
		}
		publicKey, err := m.getSecuredDepPublicKey(contextURL, outboundCon.depURL)
		if errors.Is(err, errDepManagerNotConnected) {
			continue
		}
		if err != nil {
			if m.logger != nil {
				m.logger.Error("secureOutboundCons: getDepPublicKey", "contextURL", contextURL, "routeURL", routeURL, "error", err)
			}
			continue
		}
		outboundCon.status.Set(STATUS_MANAGER_CHECKING)
		pending[routeURL] = outboundCon
		items.Set(routeURL, datatype.New().
			Set("public-key", publicKey).
			Set("source-url", routeURL).
			Set("target-url", outboundCon.depURL.String()))
	}
	if len(pending) == 0 {
		return
	}

	depStatus.managerCon.lockGoroutine = true
	go func() {
		defer func() {
			depStatus.managerCon.lockGoroutine = false
		}()
		if err := m.requestSecureOutboundCons(contextURL, depStatus.managerCon.client, pending, items); err != nil {
			if m.logger != nil {
				m.logger.Error("requestSecureOutboundCons", "contextURL", contextURL, "connections", len(pending), "error", err)
			}
		}
	}()
}

// requestSecureOutboundCons sends every pending outbound connection to the one
// dependency in a single SecureOutboundCon request. The dependency applies each
// item on its own. A connection missing from the reply is set back to manager-unset.
func (m *NodeHandshake) requestSecureOutboundCons(contextURL string, con *topology.Client, pending map[string]*OutboundConnection, items datatype.KeyValue) error {
	unsetAll := func() {
		for _, outboundCon := range pending {
			outboundCon.status.Set(STATUS_MANAGER_UNSET)
		}
	}

	fmt.Printf("request secure outbound connections >\n")

	reply, err := con.Request(&message.Request{
		Command: SecureOutboundCon,
		Parameters: datatype.New().
			Set("context-url", contextURL).
			Set("service-url", m.serviceURL.String()).
			Set("outbound-cons", items),
	})
	fmt.Printf("request secure outbound connections <\n")

	if err != nil {
		unsetAll()
		return fmt.Errorf("socket.Request(%q): %w", SecureOutboundCon, err)
	}
	if !reply.IsOK() {
		unsetAll()
		return fmt.Errorf("reply.Message: %s", reply.ErrorMessage())
	}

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
			fmt.Printf("request secure outbound connections: unset %s\n", outboundCon.depURL.String())

			outboundCon.status.Set(STATUS_MANAGER_UNSET)
			continue
		}
		fmt.Printf("request secure outbound connections: waiting %s\n", outboundCon.depURL.String())
		outboundCon.status.Set(STATUS_MANAGER_WAITING)
	}
	return nil
}

// onSecureOutboundCon is the dependency side of secureOutboundCon.
// The context should already exist from connectManager or evaluate-status.
// The other dependency is stored as a manager connection, not as an edge.
// This manager does not handshake that entry: it is an inbound caller, and
// only the context owner may call it.
func (m *NodeHandshake) onSecureOutboundCon(req message.RequestInterface) message.ReplyInterface {
	fmt.Printf("on secure outbound con >\n")
	contextURL, _, err := getServiceUrls(req)
	if err != nil {
		return req.Fail(fmt.Sprintf("getServiceUrls: %v", err))
	}

	items, err := getSecureItems(req, "outbound-cons", false)
	if err != nil {
		return req.Fail(fmt.Sprintf("getSecureItems: %v", err))
	}

	accepted := datatype.New()
	var firstErr error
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
		fmt.Printf("on secure outbound con: accepted %s\n", routeURL)
		accepted.Set(routeURL, STATUS_MANAGER_WAITING)
	}
	if len(accepted) == 0 {
		return req.Fail(fmt.Sprintf("secure outbound connections: %v", firstErr))
	}
	return req.Ok(datatype.New().Set("outbound-cons", accepted))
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

// secureInboundCon asks the dependency that owns the inbound edge to
// whitelist the route for the outbound caller and track that handshake.
func (m *NodeHandshake) secureInboundCon(contextURL string, depStatus *ServiceStatus, routeURL string, edge *InboundConnection, outboundPublicKey string) error {
	if depStatus.managerCon == nil || depStatus.managerCon.client == nil {
		return fmt.Errorf("manager client for %q is not connected", depStatus.serviceURL.String())
	}

	reply, err := depStatus.managerCon.client.Request(&message.Request{
		Command: SecureInboundEdgeCon,
		Parameters: datatype.New().
			Set("context-url", contextURL).
			Set("service-url", m.serviceURL.String()).
			Set("outbound-public-key", outboundPublicKey).
			Set("inbound-dep-url", edge.depURL.String()).
			Set("inbound-route-url", routeURL),
	})
	if err != nil {
		return fmt.Errorf("socket.Request(%q): %w", SecureInboundEdgeCon, err)
	}
	if !reply.IsOK() {
		return fmt.Errorf("reply.Message: %s", reply.ErrorMessage())
	}
	edge.status.Set(STATUS_ROUTE_SECURED)
	return nil
}

// onSecureInboundCon is the dependency side of secureInboundCon.
// It records the inbound on the caller dependency, whitelists that route
// (the deps-in-deps half of SecureEdges), then handshakes that caller and
// connects its manager.
func (m *NodeHandshake) onSecureInboundCon(req message.RequestInterface) message.ReplyInterface {
	contextURL, _, err := getServiceUrls(req)
	if err != nil {
		return req.Fail(fmt.Sprintf("getServiceUrls: %v", err))
	}

	publicKey, err := req.RouteParameters().StringValue("outbound-public-key")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('outbound-public-key'): %v", err))
	}
	if publicKey == "" {
		return req.Fail("outbound-public-key is required")
	}

	rawRouteURL, err := req.RouteParameters().StringValue("inbound-route-url")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('inbound-route-url'): %v", err))
	}
	if rawRouteURL == "" {
		return req.Fail("inbound-route-url is required")
	}
	inboundRoute, err := mushroom.Parse(rawRouteURL)
	if err != nil {
		return req.Fail(fmt.Sprintf("mushroom.Parse(%q): %v", rawRouteURL, err))
	}
	if !inboundRoute.Equal(m.serviceURL, mushroom.SERVICE) {
		return req.Fail(fmt.Sprintf("inbound route %q is not on this service", inboundRoute.String()))
	}

	rawDepURL, err := req.RouteParameters().StringValue("inbound-dep-url")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('inbound-dep-url'): %v", err))
	}
	if rawDepURL == "" {
		return req.Fail("inbound-dep-url is required")
	}
	inboundDepURL, err := mushroom.Parse(rawDepURL)
	if err != nil {
		return req.Fail(fmt.Sprintf("mushroom.Parse(%q): %v", rawDepURL, err))
	}

	managerLink := inboundDepURL.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
	zap.AuthCurveAdd(m.serviceURL.As(mushroom.HANDLER).String(), publicKey, managerLink.As(mushroom.HANDLER))
	zap.AuthCurveAdd(inboundRoute.As(mushroom.HANDLER).String(), publicKey, managerLink.As(mushroom.HANDLER))
	m.publicKeys[managerLink.String()] = publicKey

	depStatus := m.initiateDepServiceStatus(contextURL.String(), managerLink)
	if depStatus.managerCon == nil {
		depStatus.managerCon = &ManagerConnection{}
	}

	// Route secret whitelists the inbound. A separate manager secret is what
	// the handshake loop tracks for this caller.
	routeHmac := message.GenerateSecret()
	if depStatus.managerCon.hmac == "" {
		depStatus.managerCon.hmac = message.GenerateSecret()
	}

	selfService, err := m.managerSelf.selfService()
	if err != nil {
		return req.Fail(fmt.Sprintf("selfService: %v", err))
	}
	if _, err := m.managerSelf.secureInbound(inboundRoute, routeHmac, handlerControlTimeout(selfService)); err != nil {
		return req.Fail(fmt.Sprintf("secureInbound(%q): %v", inboundRoute.String(), err))
	}

	if depStatus.managerCon.client != nil {
		_ = depStatus.managerCon.client.Close()
		depStatus.managerCon.client = nil
	}

	depStatus.managerCon.lockGoroutine = true
	defer func() {
		depStatus.managerCon.lockGoroutine = false
	}()

	if depStatus.inbounds == nil {
		depStatus.inbounds = make(map[string]*InboundConnection)
	}
	depStatus.inbounds[inboundDepURL.String()] = &InboundConnection{
		status: NewConnectionStatus(STATUS_ROUTE_WAITING),
		depURL: inboundRoute,
		hmac:   routeHmac,
	}

	if err := m.whitelistCaller(contextURL.String(), depStatus); err != nil {
		return req.Fail(fmt.Sprintf("whitelistCaller(%q): %v", managerLink.String(), err))
	}
	depStatus.managerCon.status.Set(STATUS_MANAGER_WAITING)
	if err := m.connectManager(contextURL.String(), depStatus); err != nil {
		return req.Fail(fmt.Sprintf("connectManager(%q): %v", managerLink.String(), err))
	}
	fmt.Printf("onSecureInboundCon: handshake includes initiator %s for inbound %s (context %s)\n", managerLink.String(), inboundRoute.String(), contextURL.String())
	return req.Ok()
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
		fmt.Printf("Dependency status changed. StatusChange(%s -> %s), URL=%s\n", preStatus, afterStatus, depStatus.serviceURL.String())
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
			if len(depStatus.inbounds) > 0 {
				fmt.Printf("dep has inbound for this service secure it\n")
			}
			if len(depStatus.outbounds) > 0 {
				if status.Outbounds == nil {
					if m.logger != nil {
						m.logger.Error("dependency not returned evaluated outbounds when trying to call secureOutbounds", "contextURL", contextURL, "depURL", depStatus.serviceURL.String())
					}
				} else {
					m.secureOutbounds(contextURL, depStatus, status.Outbounds)
				}
			}
			// if depStatus.inboundEdges != nil {
			// 	for routeURL, inboundEdge := range depStatus.inboundEdges {
			// 		outboundEdge := m.inboundTargetOutboundEdge(contextURL, routeURL, inboundEdge)
			// 		if outboundEdge == nil {
			// 			fmt.Printf("waiting for outbound to allow inbound edge (%s) since its nil\n", inboundEdge.depURL.String())
			// 			if m.logger != nil {
			// 				m.logger.Error("handshakeDep.inboundEdges: inboundTargetOutboundEdge: outbound edge is nil", "contextURL", contextURL, "routeURL", routeURL, "inboundURL", inboundEdge.depURL.String())
			// 			}
			// 			continue
			// 		}
			// 		outboundStatus := outboundEdge.status.Get()
			// 		// the inbound securing requires the outbound to whitelist inbound manager
			// 		if outboundStatus != STATUS_ROUTE_SECURED && outboundStatus != STATUS_ROUTE_WAITING {
			// 			fmt.Printf("waiting for outbound to allow inbound edge (%s)\n", inboundEdge.depURL.String())
			// 			continue
			// 		}
			// 		fmt.Printf("inboundEdge connection >: %s\n", outboundStatus)
			// 		if inboundEdge.status.Get() == STATUS_ROUTE_SECURED || inboundEdge.status.Get() == STATUS_ROUTE_WAITING {
			// 			continue
			// 		}
			// 		pubKey, err := m.getDepPublicKey(contextURL, inboundEdge.depURL)
			// 		fmt.Printf("inboundEdge connection public key retreival: %s\n", outboundStatus)
			// 		if errors.Is(err, errDepManagerNotConnected) {
			// 			fmt.Printf("waiting for outbound to allow inbound edge (%s)\n", inboundEdge.depURL.String())
			// 			continue
			// 		}
			// 		if err != nil {
			// 			if m.logger != nil {
			// 				m.logger.Error("getDepPublicKey", "contextURL", contextURL, "routeURL", routeURL, "error", err)
			// 			}
			// 			continue
			// 		}
			// 		fmt.Printf("secureInboundCon(%s)\n", inboundEdge.depURL.String())
			// 		if err := m.secureInboundCon(contextURL, depStatus, routeURL, inboundEdge, pubKey); err != nil {
			// 			fmt.Printf("secureInboundCon(%s): %v\n", inboundEdge.depURL.String(), err)
			// 			if m.logger != nil {
			// 				m.logger.Error("secureInboundCon", "contextURL", contextURL, "routeURL", routeURL, "error", err)
			// 			}
			// 		}
			// 	}
			// }
			if len(depStatus.outboundCons) > 0 {
				if status.OutboundCons == nil {
					if m.logger != nil {
						m.logger.Error("dependency not returned evaluated outbound connections when trying to call secureOutboundCon", "contextURL", contextURL, "depURL", depStatus.serviceURL.String())
					}
				} else {
					m.secureOutboundCons(contextURL, depStatus, status.OutboundCons)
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
				continue
			}

			if !depStatus.managerCon.lockGoroutine {
				go m.handshakeDep(contextURL, depStatus)
			}
		}
	}

	// selfInDepsDone := make([]string, 0, len(depURLs))
	// 1. whitelist, and probe service running

	// 2. whitelist manager in deps
	// managerInDepWhitelisted := make(map[string]bool, len(selfInDepsDone))
	// for _, depURL := range selfInDepsDone {
	// 	wg.Add(1)
	// 	go func(depURL string) {
	// 		defer wg.Done()
	// 		if err := m.whitelistManagerInDeps(depURL); err != nil {
	// 			errCh <- fmt.Errorf("whitelistManagerInDeps(%q): %w", depURL, err)
	// 			return
	// 		}
	// 		mu.Lock()
	// 		managerInDepWhitelisted[depURL] = true
	// 		mu.Unlock()
	// 	}(depURL)
	// }
	// wg.Wait()

	// for _, depURL := range selfInDepsDone {
	// 	if !managerInDepWhitelisted[depURL] {
	// 		continue
	// 	}
	// 	wg.Add(1)
	// 	go func(depURL string) {
	// 		defer wg.Done()
	// 		if err := m.whitelistDepsInDeps(depURL); err != nil {
	// 			errCh <- fmt.Errorf("whitelistDepsInDeps(%q): %w", depURL, err)
	// 		}
	// 	}(depURL)
	// }
	// wg.Wait()
	// close(errCh)

	// for e := range errCh {
	// 	return e
	// }

	m.maybeStartBackgroundHandshake()
	return nil
}
