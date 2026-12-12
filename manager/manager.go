// Package manager is the manager of the service.
package manager

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/log"
	"github.com/noPerfection/protocol/client"
	protocolClient "github.com/noPerfection/protocol/client"
	protocolHandler "github.com/noPerfection/protocol/handler"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/service/zap"
	"github.com/noPerfection/topology"
	"github.com/noPerfection/topology/config"
)

const (
	IsServiceRunning          = topology.IsServiceRunning
	StartService              = topology.StartService
	StopService               = topology.StopService
	Service                   = topology.Service
	Services                  = topology.Services
	InprocTopologyServiceName = "inproc-topology"

	// WhitelistCaller is the manager route that lets a caller whitelist itself.
	// It is intentionally excluded from RequireWhitelist enforcement.
	WhitelistCaller     = "whitelist-caller"
	EvaluateStatus      = "evaluate-status"
	HandshakeStatus     = "handshake-status"
	SecureOutbounds     = "secure-outbounds"
	SecureInbounds      = "secure-inbounds"
	SecureOutboundEdges = "secure-outbound-edges"
	SecureInboundEdges  = "secure-inbound-edges"
	// SecureOutboundCon tells a dependency to allow another dependency's manager to call it.
	SecureOutboundCon = "secure-outbound-con"
	// SecureInboundCon tells a dependency to open a manager connection for an inbound caller.
	SecureInboundCon = "secure-inbound-con"
	// InboundPublicKeys is the SecureInboundCon reply map of inbound edge target-url to that dependency's handler public key.
	InboundPublicKeys = "inbound-public-keys"

	// ManagerPublicKeyParam is the service Parameters key under which the manager's
	// CURVE public key is stored by service.allowServiceManager.
	ManagerPublicKeyParam = "public-key"
)

// DefaultIndependentManagerEndpoint returns the default endpoint for an independent service's manager.
func DefaultIndependentManagerEndpoint() message.Endpoint {
	return message.NewEndpoint(config.ServiceManagerCategory, 0)
}

// DefaultExtensionManagerEndpoint returns the default endpoint for a service's extension manager.
func DefaultExtensionManagerEndpoint(serviceName string) message.Endpoint {
	return message.NewEndpoint(serviceName+"_ext_"+config.ServiceManagerCategory, 0)
}

// ManagerEndpointForService returns the manager endpoint for a service.
// When the service record has a manager handler, that endpoint is used;
// otherwise the default endpoint for the service type is returned.
func ManagerEndpointForService(service config.Service) (message.Endpoint, error) {
	managerHandler, err := service.HandlerByCategory(config.ServiceManagerCategory)
	if err == nil {
		handler, ok := managerHandler.AsIndependentHandler()
		if !ok {
			return message.Endpoint{}, fmt.Errorf("service %q manager handler is not independent", service.Name)
		}
		return handler.Endpoint, nil
	}

	switch service.Type {
	case config.ProxyType:
		return DefaultProxyManagerEndpoint(service.Name), nil
	case config.ExtensionType:
		return DefaultExtensionManagerEndpoint(service.Name), nil
	case config.IndependentType:
		return DefaultIndependentManagerEndpoint(), nil
	default:
		return message.Endpoint{}, err
	}
}

// DefaultManagerHandlerForService returns the default manager handler config for a service.
// When the service record has a manager handler, that config is returned;
// otherwise the default config for the service type is returned.
func DefaultManagerHandlerForService(service config.Service) (config.Handler, error) {
	endpoint, err := ManagerEndpointForService(service)
	if err != nil {
		return nil, err
	}
	return config.IndependentHandler{
		Type:     config.ReplierType,
		Category: config.ServiceManagerCategory,
		Endpoint: endpoint,
	}, nil
}

var _ topology.NodeInterface = (*Manager)(nil)

// The Manager keeps all necessary parameters of the service.
// Manage this service from other parts.
type Manager struct {
	protocolHandler.Interface
	*NodeHandshake
	// mushroomURL of this service in the topology mycelium
	serviceURL mushroom.TopologyURL
	// handler category -> handler control
	handlerControls map[string]*client.Control
	topology        *topology.Client
	blocker         **sync.WaitGroup
	started         bool
	running         bool
	curveSecretKey  string
	pubKey          string
	mu              sync.Mutex
	// manager url (dep service derefence) -> HMAC secret
	outboundHmacSecrets            map[string]string
	selfServiceName                string
	logger                         *log.Logger
	pendingHandshakeInterval       time.Duration
	pendingHandshakeRequestTimeout time.Duration
}

// New creates a manager for an independent service.
// serviceURL is the mushroomURL used to locate this service in the topology mycelium
// (a plain symbol such as "main", or a full dereference URL).
// managerEndpoint is the socket other processes use to start, stop, and probe this service.
// New creates a manager for an independent service.
// An optional secretKey may be provided; if given, the public key is derived from it.
// If omitted, a fresh CURVE keypair is generated.
func New(serviceURL mushroom.TopologyURL, managerEndpoint message.Endpoint, secretKey ...string) (*Manager, error) {
	topology, err := topology.NewClient()
	if err != nil {
		return nil, fmt.Errorf("topology.NewClient: %w", err)
	}

	var pub, sec string
	if len(secretKey) > 0 && secretKey[0] != "" {
		sec = secretKey[0]
		pub, err = message.DerivePublicKey(sec)
		if err != nil {
			return nil, fmt.Errorf("message.DerivePublicKey: %w", err)
		}
	} else {
		pub, sec, err = message.GenerateCurveKey()
		if err != nil {
			return nil, fmt.Errorf("message.GenerateCurveKey: %w", err)
		}
	}
	topology.Secure(sec)

	handler := protocolHandler.NewReplier()

	h := &Manager{
		Interface:                      handler,
		handlerControls:                make(map[string]*client.Control),
		topology:                       topology,
		serviceURL:                     serviceURL,
		curveSecretKey:                 sec,
		pubKey:                         pub,
		outboundHmacSecrets:            make(map[string]string),
		pendingHandshakeInterval:       -1,
		pendingHandshakeRequestTimeout: -1,
	}
	nodeHandshake, err := NewHandshake(serviceURL.New(config.ServiceManagerCategory), h)
	if err != nil {
		return nil, fmt.Errorf("NewHandshake: %w", err)
	}
	h.NodeHandshake = nodeHandshake

	handler.SetEndpoint(managerEndpoint)

	return h, nil
}

// PublicKey returns the CURVE public key for this manager's handler.
func (m *Manager) PublicKey() string {
	return m.pubKey
}

// SetHandshakeInterval sets how often the background handshake runs.
// A given interval must be between 50ms and 5 minutes.
func (m *Manager) SetHandshakeInterval(interval time.Duration) {
	m.pendingHandshakeInterval = interval
}

// SetHandshakeRequestTimeout sets the per-request timeout for handshake RPCs to dependency managers.
// Zero clears the override (protocol-based default applies).
func (m *Manager) SetHandshakeRequestTimeout(timeout time.Duration) {
	m.pendingHandshakeRequestTimeout = timeout
}

// GetHandshakeInterval returns the effective background handshake interval.
func (m *Manager) GetHandshakeInterval() time.Duration {
	if m == nil || m.NodeHandshake == nil {
		return DefaultHandshakeInterval()
	}
	return m.NodeHandshake.handshakeInterval
}

// GetHandshakeRequestTimeout returns the effective per-request handshake RPC timeout.
func (m *Manager) GetHandshakeRequestTimeout() time.Duration {
	if m == nil || m.NodeHandshake == nil {
		return DefaultHandshakeRequestTimeout()
	}
	return m.NodeHandshake.effectiveHandshakeRequestTimeout("")
}

// StopBackgroundHandshake stops the dependency handshake so a shutdown does not
// restart a dependency that this process is in the middle of stopping.
func (m *Manager) StopBackgroundHandshake() {
	if m == nil || m.NodeHandshake == nil {
		return
	}
	m.stopBackgroundHandshake()
}

func managerWhitelistCommands() []string {
	return []string{
		IsServiceRunning,
		StartService,
		StopService,
		Service,
		Services,
		EvaluateStatus,
		HandshakeStatus,
		SecureOutbounds,
		SecureInbounds,
		SecureOutboundEdges,
		SecureInboundEdges,
		SecureOutboundCon,
		SecureInboundCon,
	}
}

func (m *Manager) getCurveSecret() string {
	return m.curveSecretKey
}

func (m *Manager) requireHandlerWhitelist(handlerCategory string, cmd string, secret string, controlTimeout time.Duration) error {
	control, ok := m.handlerControls[handlerCategory]
	if !ok {
		return fmt.Errorf("handler control of %s category is not found", handlerCategory)
	}

	control.Timeout(controlTimeout)
	control.Attempt(2)
	if err := control.RequireWhitelist(cmd, secret); err != nil {
		return fmt.Errorf("control.RequireWhitelist(%q): %w", cmd, err)
	}
	return nil
}

func (m *Manager) requireHandlerSecureOutbound(handlerCategory string, controlTimeout time.Duration) (string, error) {
	control, ok := m.handlerControls[handlerCategory]
	if !ok {
		return "", fmt.Errorf("handler control of %s category is not found", handlerCategory)
	}
	control.Timeout(controlTimeout)
	control.Attempt(2)
	return control.SecureOutbound()
}

func (m *Manager) requireHandlerSecure(handlerCategory string, controlTimeout time.Duration) (string, error) {
	control, ok := m.handlerControls[handlerCategory]
	if !ok {
		return "", fmt.Errorf("handler control of %s category is not found", handlerCategory)
	}
	control.Timeout(controlTimeout)
	control.Attempt(2)
	return control.RequireSecure()
}

func (m *Manager) registerHandlerOutbounds(handlerCategory string, endpoint message.Endpoint, publicKey string, cmd string, secret string, outboundURL string, localCmd string, controlTimeout time.Duration) error {
	control, ok := m.handlerControls[handlerCategory]
	if !ok {
		return fmt.Errorf("handler control of %s category is not found", handlerCategory)
	}
	control.Timeout(controlTimeout)
	control.Attempt(2)
	return control.RegisterOutbounds(endpoint, publicKey, map[string]string{cmd: secret}, outboundURL, localCmd)
}

// RequireWhitelist marks every manager route except whitelist-caller as requiring a whitelist entry.
func (m *Manager) RequireWhitelist() {
	for _, cmd := range managerWhitelistCommands() {
		m.Interface.RequireWhitelist(cmd)
	}
}

// SetLogger sets the optional logger for this manager.
func (m *Manager) SetLogger(logger *log.Logger) error {
	m.logger = logger
	if err := m.Interface.SetLogger(logger); err != nil {
		return fmt.Errorf("manager SetLogger: %w", err)
	}
	m.NodeHandshake.SetLogger(logger)
	return nil
}

func (m *Manager) SetSharedBlocker(blocker **sync.WaitGroup) {
	m.blocker = blocker
}

// NpacPushAnyContext pushes message.Any for functionPath onto npac's handler context stack.
func (m *Manager) NpacPushAnyContext(functionPath any) error {
	ac, ok := protocolHandler.AsAutocontextHandler(m.Interface)
	if !ok {
		return fmt.Errorf("manager handler %T has no autocontext", m.Interface)
	}
	return ac.NpacPushAnyContext(functionPath)
}

// NpacPopAnyContext pops the message.Any route for functionPath from npac's context stack.
func (m *Manager) NpacPopAnyContext(functionPath any) error {
	ac, ok := protocolHandler.AsAutocontextHandler(m.Interface)
	if !ok {
		return fmt.Errorf("manager handler %T has no autocontext", m.Interface)
	}
	return ac.NpacPopAnyContext(functionPath)
}

func (m *Manager) getHmacSecret(serviceURL string) string {
	key, err := asTopologyURL(serviceURL, m.topology)
	if err != nil {
		return ""
	}
	return m.outboundHmacSecrets[key.As(mushroom.SERVICE).AsDereference().String()]
}

func (m *Manager) selfService() (config.Service, error) {
	if m.topology == nil {
		return config.Service{}, fmt.Errorf("topology is nil")
	}
	return m.topology.Service(m.serviceURL.AsDereference().String())
}

// matchesSelf reports whether serviceURL refers to this manager's service.
// Empty serviceURL means this process. Both URLs are resolved through topology
// and compared with config.Service.Equal (name and manager endpoint).
func (m *Manager) matchesSelf(serviceURL string) (bool, error) {
	if serviceURL == "" {
		return true, nil
	}
	if m.selfServiceName != "" && serviceURL == m.selfServiceName {
		return true, nil
	}
	if m.topology == nil {
		return false, fmt.Errorf("topology is nil")
	}

	selfLink, err := m.topology.GetLink(m.serviceURL.AsDereference().String())
	if err != nil {
		return false, err
	}
	otherLink, err := m.topology.GetLink(serviceURL)
	if err != nil {
		return false, err
	}
	return selfLink == otherLink, nil
}

func (m *Manager) StartService(serviceURL string) (string, error) {
	match, err := m.matchesSelf(serviceURL)
	if err != nil {
		return "", err
	}
	if match {
		return "", fmt.Errorf("can't start itself: service is already running")
	}
	// Snapshot the client. StopService clears the field while a restart is in flight.
	tp := m.topology
	if tp == nil {
		return "", fmt.Errorf("topology is nil")
	}
	record, err := tp.Service(serviceURL)
	if err != nil {
		return "", err
	}
	// A live manager means the process is up and only its main handler may be stopped.
	// Ask that manager to start the handler again instead of spawning another process.
	if record.IsIpc() || record.IsInproc() {
		running, probeErr := m.IsServiceRunning(serviceURL, 1)
		if probeErr == nil && running {
			if m.NodeHandshake == nil {
				return "", fmt.Errorf("service %q is running but has no manager connection", record.Name)
			}
			return m.NodeHandshake.startRemoteService(record.Name)
		}
	}
	if record.IsInproc() {
		endpoint, handlerType, err := inprocTopologyExtensionEndpoint(tp)
		if err != nil {
			return "", err
		}
		return startInprocService(endpoint, handlerType, record.Name)
	}
	return tp.StartService(serviceURL)
}

func (m *Manager) IsServiceRunning(serviceURL string, attempts ...int) (bool, error) {
	match, err := m.matchesSelf(serviceURL)
	if err != nil {
		return false, err
	}
	if match {
		return m.running, nil
	}
	if m.topology == nil {
		return false, fmt.Errorf("topology is nil")
	}
	record, err := m.topology.Service(serviceURL)
	if err != nil {
		return false, fmt.Errorf("topology.Service(%q): %w", serviceURL, err)
	}
	endpoint, err := ManagerEndpointForService(record)
	if err != nil {
		return false, err
	}
	tries := 1
	if len(attempts) > 0 && attempts[0] > 0 {
		tries = attempts[0]
	}
	var last error
	for i := 0; i < tries; i++ {
		running, probeErr := probeRemoteManager(endpoint, record, serviceURL)
		if probeErr == nil {
			return running, nil
		}
		last = probeErr
		if managerProbeMeansUp(probeErr) {
			return true, nil
		}
		if i+1 < tries {
			time.Sleep(150 * time.Millisecond)
		}
	}
	if last != nil && managerProbeMeansDown(last) {
		return false, nil
	}
	if last != nil {
		return false, last
	}
	return false, nil
}

// probeRemoteManager asks serviceURL's manager whether that service is running.
// A missing manager socket times out. A curve or access error means the manager answered.
func probeRemoteManager(endpoint message.Endpoint, record config.Service, serviceURL string) (bool, error) {
	return probeRemoteManagerTimeout(endpoint, record, serviceURL, managerProbeTimeout(record))
}

func probeRemoteManagerTimeout(endpoint message.Endpoint, record config.Service, serviceURL string, timeout time.Duration) (bool, error) {
	node, err := protocolClient.NewSyncReplier(endpoint.Id, endpoint.Port)
	if err != nil {
		return false, err
	}
	defer node.Close()
	node.Attempt(1)
	if timeout <= 0 {
		timeout = managerProbeTimeout(record)
	}
	node.Timeout(timeout)
	reply, err := node.Request(&message.Request{
		Command:    IsServiceRunning,
		Parameters: datatype.New().Set("service", serviceURL),
	})
	if err != nil {
		return false, err
	}
	if !reply.IsOK() {
		return false, fmt.Errorf("reply.Message: %s", reply.ErrorMessage())
	}
	running, err := reply.ReplyParameters().BoolValue("running")
	if err != nil {
		return false, err
	}
	return running, nil
}

func managerProbeMeansUp(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, message.ErrAccessDenied) || errors.Is(err, message.ErrNoCurveKey) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "access-denied") || strings.Contains(lower, "no-curve-key") || strings.Contains(lower, "nocurvekey")
}

func managerProbeMeansDown(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, message.ErrReqTimeout) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "timeout") || strings.Contains(lower, "connection refused")
}

// Stops and unlocks the blocker of the service.
// If the service is watched using service.Watch(), then it will be unlocked.
// To start this service, call the Start() method. Or StartService from its parent.
func (m *Manager) StopService(serviceURL string) error {
	if !m.running && m.started {
		return nil
	}

	match, err := m.matchesSelf(serviceURL)
	if err != nil {
		return err
	}
	if serviceURL != "" && !match {
		if m.topology == nil {
			return fmt.Errorf("topology is nil")
		}
		service, err := m.topology.Service(serviceURL)
		if err != nil {
			return err
		}
		if err := m.NodeHandshake.stopRemoteService(serviceURL); err != nil {
			return err
		}
		// IPC and inproc stays in its process. Stop only halts the main handler.
		// The manager socket remains so a later StartService can bring the handler back.
		// A killed process is restarted by handshake, not by this stop.
		if service.IsIpc() || service.IsInproc() {
			return nil
		}
		return m.topology.StopService(serviceURL)
	}

	m.stopBackgroundHandshake()

	if m.topology != nil {
		if err := m.topology.Close(); err != nil {
			return fmt.Errorf("topology.Close: %w", err)
		}
		m.topology = nil
	}
	for _, control := range m.handlerControls {
		if err := control.HandlerStop(); err != nil {
			return fmt.Errorf("handlerControl.HandlerClose: %w", err)
		}
		if err := control.Close(); err != nil {
			return fmt.Errorf("handlerControl.Close: %w", err)
		}
	}
	m.handlerControls = make(map[string]*client.Control)

	wasRunning := m.running
	m.running = false
	if wasRunning && m.blocker != nil && *m.blocker != nil {
		(*m.blocker).Done()
	}

	if m.Interface != nil {
		if err := m.Interface.Close(); err != nil {
			return fmt.Errorf("manager handler close: %w", err)
		}
	}

	return nil
}

func (m *Manager) Running() bool {
	return m.running
}

func (m *Manager) onIsServiceRunning(req message.RequestInterface) message.ReplyInterface {
	serviceName, err := req.RouteParameters().StringValue("service")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('service'): %v", err))
	}

	if serviceName == m.selfServiceName || serviceName == "" {
		return req.Ok(datatype.New().Set("running", m.running))
	}

	match, err := m.matchesSelf(serviceName)
	if err != nil {
		return req.Fail(fmt.Sprintf("manager.matchesSelf('%s'): %v", serviceName, err))
	}
	if match {
		return req.Ok(datatype.New().Set("running", m.running))
	}

	running, err := m.IsServiceRunning(serviceName)
	if err != nil {
		return req.Fail(fmt.Sprintf("manager.IsServiceRunning('%s'): %v", serviceName, err))
	}

	return req.Ok(datatype.New().Set("running", running))
}

func (m *Manager) onStartService(req message.RequestInterface) message.ReplyInterface {
	serviceName, err := req.RouteParameters().StringValue("service")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('service'): %v", err))
	}

	id, err := m.StartService(serviceName)
	if err != nil {
		return req.Fail(fmt.Sprintf("manager.StartService('%s'): %v", serviceName, err))
	}

	return req.Ok(datatype.New().Set("id", id))
}

func (m *Manager) onStopService(req message.RequestInterface) message.ReplyInterface {
	serviceName, err := req.RouteParameters().StringValue("service")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('service'): %v", err))
	}

	if err := m.StopService(serviceName); err != nil {
		return req.Fail(fmt.Sprintf("manager.StopService('%s'): %v", serviceName, err))
	}

	return req.Ok(datatype.New())
}

func (m *Manager) onService(req message.RequestInterface) message.ReplyInterface {
	if m.topology == nil {
		return req.Fail("topology is nil")
	}
	serviceName, err := req.RouteParameters().StringValue("service")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('service'): %v", err))
	}
	record, err := m.topology.Service(serviceName)
	if err != nil {
		return req.Fail(fmt.Sprintf("topology.Service(%q): %v", serviceName, err))
	}
	return req.Ok(datatype.New().Set("service", record))
}

func (m *Manager) onServices(req message.RequestInterface) message.ReplyInterface {
	if m.topology == nil {
		return req.Fail("topology is nil")
	}

	services, err := m.topology.Services()
	if err != nil {
		return req.Fail(fmt.Sprintf("topology.Services: %v", err))
	}

	return req.Ok(datatype.New().Set("services", services))
}

func (m *Manager) managerControlClient() (*protocolClient.Control, error) {
	service, err := m.selfService()
	if err != nil {
		return nil, fmt.Errorf("selfService: %w", err)
	}
	managerHandler, err := service.HandlerByCategory(config.ServiceManagerCategory)
	if err != nil {
		return nil, fmt.Errorf("manager handler: %w", err)
	}
	ind, ok := managerHandler.AsIndependentHandler()
	if !ok {
		return nil, fmt.Errorf("manager handler is not independent")
	}
	controlEndpoint := protocolHandler.NewInternalControlEndpoint(ind.Endpoint)
	return protocolClient.NewControl(controlEndpoint.Id, controlEndpoint.Port)
}

// registerOutboundContext secures one route between inboundURL (this service) and outboundURL (caller or target).
// The inboundURL must belong to this manager.
//
// Proxies and independents register an outbound client toward outboundURL.
// Extensions are a list of available services, not a chain: they whitelist the local
// command for inbound callers and publish themselves in npac (no outbound to the caller).
func (m *Manager) registerOutboundContext(inboundURL, outboundURL mushroom.TopologyURL, secret, outboundPublicKey string) (string, error) {
	handlerCategory := inboundURL.HandlerLink().HandlerCategory()

	publicKey := ""
	var control *protocolClient.Control
	var err error
	if handlerCategory == config.ServiceManagerCategory {
		publicKey, _ = m.Interface.PublicKey()

		control, err = m.managerControlClient()
		if err != nil {
			return "", fmt.Errorf("m.managerControlClient: %w", err)
		}
		control.Timeout(1 * time.Second)
		control.Attempt(1)
		defer func() { _ = control.Close() }()
	} else {
		var ok bool
		control, ok = m.handlerControls[handlerCategory]
		if !ok {
			return "", fmt.Errorf("handler control of %s category is not found", handlerCategory)
		}
		control.Timeout(1 * time.Second)
		control.Attempt(1)
		publicKey, err = control.SecureOutbound()
		if err != nil {
			return "", fmt.Errorf("control.SecureOutbound(%q): %w", handlerCategory, err)
		}
	}

	localCmd := inboundURL.AdditionalProps["command"]
	self, err := m.selfService()
	if err != nil {
		return "", fmt.Errorf("selfService: %w", err)
	}
	if self.Type == config.ExtensionType {
		if localCmd == "" {
			return "", fmt.Errorf("extension route %q has no command", inboundURL)
		}
		if err := control.RequireWhitelist(localCmd, secret); err != nil {
			return "", fmt.Errorf("control.RequireWhitelist(%q): %w", localCmd, err)
		}
		if outboundPublicKey != "" {
			zap.AuthCurveAdd(inboundURL.As(mushroom.HANDLER).String(), outboundPublicKey)
		}
		extEndpoint, err := endpointForRouteURL(inboundURL.String(), m.topology)
		if err != nil {
			return "", fmt.Errorf("endpointForRouteURL(%q): %w", inboundURL, err)
		}
		autocontext := protocolClient.NewAutocontext()
		if autocontext == nil {
			return "", fmt.Errorf("failed to create npac autocontext")
		}
		defer func() { _ = autocontext.Close() }()
		extHandlerURL := inboundURL.As(mushroom.HANDLER).String()
		if err := autocontext.RegisterOutbound(extEndpoint, extHandlerURL, publicKey); err != nil {
			if !strings.Contains(err.Error(), "already registered") {
				return "", fmt.Errorf("npac.RegisterOutbound(%q): %w", extHandlerURL, err)
			}
		}
		return publicKey, nil
	}

	cmd := outboundURL.AdditionalProps["command"]
	endpoint, err := endpointForRouteURL(outboundURL.String(), m.topology)
	if err != nil {
		return "", fmt.Errorf("endpointForRouteURL(%q): %w", outboundURL, err)
	}

	if err := control.RegisterOutbounds(endpoint, outboundPublicKey, map[string]string{cmd: secret}, outboundURL.String(), localCmd); err != nil {
		return "", fmt.Errorf("control.RegisterOutbounds(%q): %w", outboundURL, err)
	}

	autocontext := protocolClient.NewAutocontext()
	if autocontext == nil {
		return "", fmt.Errorf("failed to create npac autocontext")
	}
	defer func() { _ = autocontext.Close() }()

	remoteHandlerURL := outboundURL.As(mushroom.HANDLER).String()
	if err := autocontext.RegisterOutbound(endpoint, remoteHandlerURL, outboundPublicKey); err != nil {
		if !strings.Contains(err.Error(), "already registered") {
			return "", fmt.Errorf("npac.RegisterOutbound(%q): %w", remoteHandlerURL, err)
		}
	}

	return publicKey, nil
}

func (m *Manager) ensureTopologyClient() error {
	if m.topology != nil {
		return nil
	}
	topologyClient, err := topology.NewClient()
	if err != nil {
		return fmt.Errorf("topology.NewClient: %w", err)
	}
	if m.curveSecretKey != "" {
		topologyClient.Secure(m.curveSecretKey)
	}
	m.topology = topologyClient
	return nil
}

func (m *Manager) setHandlerControls() error {
	if m.topology == nil {
		return fmt.Errorf("topology is nil")
	}

	service, err := m.selfService()
	if err != nil {
		return fmt.Errorf("topology.Service(%q): %w", m.serviceURL, err)
	}

	m.handlerControls = make(map[string]*client.Control, len(service.Handlers))
	for _, handlerVariant := range service.Handlers {
		handler, ok := handlerVariant.AsIndependentHandler()
		if !ok {
			continue
		}
		if handler.Category == config.ServiceManagerCategory {
			continue
		}

		controlEndpoint := protocolHandler.NewInternalControlEndpoint(handler.Endpoint)
		control, err := client.NewControl(controlEndpoint.Id, controlEndpoint.Port)
		if err != nil {
			return fmt.Errorf("client.NewControl('%s'): %w", controlEndpoint.Id, err)
		}
		m.handlerControls[handler.Category] = control
	}

	return nil
}

// Start registers manager routes and connects handler controls for this service.
// notAddedLinks are full topology links of dependencies that were not in the topology at allow time.
func (m *Manager) Start(notAddedLinks []string) error {
	// StopService closes the topology client; recreate it on a subsequent Start
	// (same pattern as ProxyManager.Start).
	if err := m.ensureTopologyClient(); err != nil {
		return fmt.Errorf("ensureTopologyClient: %w", err)
	}

	if err := m.Interface.Route(IsServiceRunning, m.onIsServiceRunning); err != nil {
		return fmt.Errorf(`handler.Route("%s"): %w`, IsServiceRunning, err)
	}
	if err := m.Interface.Route(StartService, m.onStartService); err != nil {
		return fmt.Errorf(`handler.Route("%s"): %w`, StartService, err)
	}
	if err := m.Interface.Route(StopService, m.onStopService); err != nil {
		return fmt.Errorf(`handler.Route("%s"): %w`, StopService, err)
	}
	if err := m.Interface.Route(Service, m.onService); err != nil {
		return fmt.Errorf(`handler.Route("%s"): %w`, Service, err)
	}
	if err := m.Interface.Route(Services, m.onServices); err != nil {
		return fmt.Errorf(`handler.Route("%s"): %w`, Services, err)
	}
	if err := m.Interface.Route(WhitelistCaller, m.NodeHandshake.onWhitelistCaller); err != nil {
		return fmt.Errorf(`handler.Route("%s"): %w`, WhitelistCaller, err)
	}
	if err := m.Interface.Route(EvaluateStatus, m.NodeHandshake.onEvaluateStatus); err != nil {
		return fmt.Errorf(`handler.Route("%s"): %w`, EvaluateStatus, err)
	}
	if err := m.Interface.Route(HandshakeStatus, m.NodeHandshake.onHandshakeStatus); err != nil {
		return fmt.Errorf(`handler.Route("%s"): %w`, HandshakeStatus, err)
	}
	if err := m.Interface.Route(SecureOutbounds, m.NodeHandshake.onSecureOutbounds); err != nil {
		return fmt.Errorf(`handler.Route("%s"): %w`, SecureOutbounds, err)
	}
	if err := m.Interface.Route(SecureOutboundCon, m.NodeHandshake.onSecureOutboundCon); err != nil {
		return fmt.Errorf(`handler.Route("%s"): %w`, SecureOutboundCon, err)
	}
	if err := m.Interface.Route(SecureInboundCon, m.NodeHandshake.onSecureInboundCon); err != nil {
		return fmt.Errorf(`handler.Route("%s"): %w`, SecureInboundCon, err)
	}

	if err := m.setHandlerControls(); err != nil {
		return fmt.Errorf("setHandlerControls: %w", err)
	}

	self, err := m.selfService()
	if err != nil {
		return fmt.Errorf("selfService: %w", err)
	}
	m.selfServiceName = self.Name

	handlerLink := m.serviceURL.New(config.ServiceManagerCategory)
	m.Interface.SetMushroomURL(handlerLink.String())

	m.Interface.Secure(m.curveSecretKey)
	zap.AuthDynamicAllow(handlerLink.String())

	if err := m.Interface.Start(); err != nil {
		return fmt.Errorf("this manager.Start: %w", err)
	}
	if m.pendingHandshakeInterval != -1 {
		if err := m.NodeHandshake.setHandshakeInterval(m.pendingHandshakeInterval); err != nil {
			return fmt.Errorf("setHandshakeInterval: %w", err)
		}
	}
	if m.pendingHandshakeRequestTimeout != -1 {
		if err := m.NodeHandshake.setHandshakeRequestTimeout(m.pendingHandshakeRequestTimeout); err != nil {
			return fmt.Errorf("setHandshakeRequestTimeout: %w", err)
		}
	}
	if err := m.NodeHandshake.start(); err != nil {
		return fmt.Errorf("NodeHandshake.start: %w", err)
	}
	if m.logger != nil {
		m.NodeHandshake.Print()
	}

	m.started = true
	m.running = true

	return nil
}
