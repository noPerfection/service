package handlers

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/log"
	protocolClient "github.com/noPerfection/protocol/client"
	protocolHandler "github.com/noPerfection/protocol/handler"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/topology"
	topologyConfig "github.com/noPerfection/topology/config"
)

const (
	ProxyHandlersCategory           = "_proxy_setup"
	SetProxyHandlerCommand          = "set-proxy-handler-command"
	IsProxyHandlerExistCommand      = "is-proxy-handler-exist-command"
	IsProxyHandlerRunningCommand    = "is-proxy-handler-running-command"
	StartProxyHandlerCommand        = "start-proxy-handler-command"
	StopProxyHandlerCommand         = "stop-proxy-handler-command"
	StartProxyHandlersCommand       = "start-proxy-handlers-command"
	StopProxyHandlersCommand        = "stop-proxy-handlers-command"
	CloseProxyHandlersCommand       = "close-proxy-handlers-command"
	RemoveProxyHandlerCommand       = "remove-proxy-handler-command"
	CommandsCommand                 = "commands-command"
	RequireSecureHandlerCommand     = "require-secure-handler-command"
	RequireInboundWhitelistCommand  = "require-inbound-whitelist-command"
	RegisterHandlerOutboundsCommand = "register-handler-outbounds-command"

	proxyBroadcastListenTimeout = 5 * time.Minute
	proxyReceiveAttempt         = uint8(0)
)

// Proxy services work with a special type of requests and replies.
// And handles them in a special way: ProxyHandleFunc
// They are all following the message.RequestInterface and message.ReplyInterface interfaces.
// Where is ProxyHandleFunc is concrete case of noPerfection/protocol/handler.HandleFunc
type ProxyRequest struct {
	message.Request
	proxifiedHandler string
	outboundURL      string
	handlersSetup    *ProxySetup
}
type ProxyReply struct {
	message.Reply
}

type ProxyHandleFunc func(req ProxyRequest) ProxyReply

type Category string

type ProxifiedHandler struct {
	handler          protocolHandler.Interface
	handlerSecret    string
	handlerPublicKey string
	outboundClients  map[string]outboundClient
	// outboundCmdSecrets accumulates HMAC secrets per handler-link client key so
	// SecureOutbounds for multiple commands (and peer restarts) keep every command
	// whitelisted on the shared outbound client.
	outboundCmdSecrets map[string]map[string]string
	routes             map[string]ProxyHandleFunc  // command => handleFunc; user can do whatever he wants
	proxyConfig        topologyConfig.ProxyHandler // handler's information
	running            bool
	wasStarted         bool
}

type outboundClient interface {
	Close() error
	Allow(handlerPublicKey string)
	Whitelist(cmd string, secrets ...string) error
	Secure(secret string)
	HandlerType() topologyConfig.HandlerType
}

var _ outboundClient = &syncReplierOutbound{}

type syncReplierOutbound struct {
	*protocolClient.SyncReplierClient
	handlerType topologyConfig.HandlerType
}

func (c *syncReplierOutbound) HandlerType() topologyConfig.HandlerType {
	return c.handlerType
}

func (c *syncReplierOutbound) Allow(handlerPublicKey string) {
	c.SyncReplierClient.Allow(handlerPublicKey)
}

func (c *syncReplierOutbound) Secure(secret string) {
	c.SyncReplierClient.Secure(secret)
}

var _ outboundClient = &syncReplierOutbound{}

type replierOutbound struct {
	*protocolClient.ReplierClient
	handlerType topologyConfig.HandlerType
}

func (c *replierOutbound) Allow(handlerPublicKey string) {
	c.ReplierClient.Allow(handlerPublicKey)
}

func (c *replierOutbound) Secure(secret string) {
	c.ReplierClient.Secure(secret)
}

func (c *replierOutbound) HandlerType() topologyConfig.HandlerType {
	return c.handlerType
}

var _ outboundClient = &replierOutbound{}

type publisherOutbound struct {
	*protocolClient.PublisherClient
	handlerType topologyConfig.HandlerType
}

func (c *publisherOutbound) Allow(handlerPublicKey string) {
	c.PublisherClient.Allow(handlerPublicKey)
}

func (c *publisherOutbound) Secure(secret string) {
	c.PublisherClient.Secure(secret)
}

func (c *publisherOutbound) HandlerType() topologyConfig.HandlerType {
	return c.handlerType
}

var _ outboundClient = &publisherOutbound{}

type pairOutbound struct {
	*protocolClient.PairClient
	handlerType topologyConfig.HandlerType
}

func (c *pairOutbound) Allow(handlerPublicKey string) {
	c.PairClient.Allow(handlerPublicKey)
}

func (c *pairOutbound) Secure(secure string) {
	c.PairClient.Secure(secure)
}

func (c *pairOutbound) HandlerType() topologyConfig.HandlerType {
	return c.handlerType
}

var _ outboundClient = &pairOutbound{}

type workerOutbound struct {
	*protocolClient.WorkerClient
	handlerType topologyConfig.HandlerType
}

func (c *workerOutbound) Allow(handlerPublicKey string) {
	c.WorkerClient.Allow(handlerPublicKey)
}

func (c *workerOutbound) Secure(secret string) {
	c.Secure(secret)
}

func (c *workerOutbound) HandlerType() topologyConfig.HandlerType {
	return c.handlerType
}

var _ outboundClient = &workerOutbound{}

type outboundReceiveOptions interface {
	Timeout(time.Duration)
	Attempt(uint8)
}

// ProxySetup owns the proxy handler registry and lifecycle.
// The proxy is a service, only difference from other types of services
// is using noPerfection/topology/config.ProxyHandler instead noPerfection/topology/config.Handler
type ProxySetup struct {
	protocolHandler.Interface
	serviceName string
	serviceLink string
	handlers    map[Category]*ProxifiedHandler
	routes      map[string]ProxyHandleFunc
	logger      *log.Logger
	running     bool

	outboundRequestTimeout time.Duration
	outboundRequestAttempt uint8
}

var _ message.ReplyInterface = (*ProxyReply)(nil)
var _ message.RequestInterface = (*ProxyRequest)(nil)
var _ message.Packer = (*ProxySetup)(nil)

// Proxy's Request functions
// Forward sends the request to an outbound already listed on this proxy.
// An optional mushroom URL chooses one of those outbounds for this call.
// A symbolic URL (not a pkg: link) is a command name: the first listed outbound
// whose command matches that name is used. A URL that is not in the list is rejected.
func (request *ProxyRequest) Forward(outbound ...string) (ProxyReply, error) {
	explicitTarget := len(outbound) > 0 && outbound[0] != ""
	if explicitTarget {
		proxifiedHandler, outboundURL, err := request.handlersSetup.resolveForwardTarget(request.proxifiedHandler, outbound[0])
		if err != nil {
			return ProxyReply{}, err
		}
		request.proxifiedHandler = proxifiedHandler
		request.outboundURL = outboundURL
	} else if request.outboundURL == "" {
		proxifiedHandler, outboundURL, err := request.handlersSetup.defaultOutbound()
		if err != nil {
			return ProxyReply{}, err
		}
		request.proxifiedHandler = proxifiedHandler
		request.outboundURL = outboundURL
	}

	proxified := request.handlersSetup.handlers[Category(request.proxifiedHandler)]
	if proxified == nil {
		return ProxyReply{}, fmt.Errorf("handler of %s category is not found", request.proxifiedHandler)
	}
	client := proxified.outboundClients[request.outboundURL]
	if client == nil && len(proxified.proxyConfig.Outbounds) == 0 {
		_, _, err := request.handlersSetup.defaultOutbound()
		if err != nil {
			return ProxyReply{}, err
		}
	}
	// Outbound URLs are often handler links (no command). Keep the inbound command
	// unless the URL encodes one, or the caller named a command via Forward(cmd).
	if command := commandFromOutboundURL(request.outboundURL); command != "" {
		request.Command = command
	} else if explicitTarget && !strings.Contains(outbound[0], "pkg:") {
		request.Command = outbound[0]
	}
	// Command-dep edges secure a target route command (e.g. greeting→host.forward).
	// Outbound URLs are handler links, so rewrite to the sole secured command when
	// the inbound command is not whitelisted on this client.
	if secrets := proxified.outboundCmdSecrets[request.outboundURL]; len(secrets) == 1 {
		if _, ok := secrets[request.Command]; !ok {
			for cmd := range secrets {
				request.Command = cmd
			}
		}
	}

	switch c := client.(type) {
	case protocolClient.RequestInterface:
		reply, err := c.Request(&request.Request)
		if err != nil {
			return ProxyReply{}, fmt.Errorf("forward(RequestInterface): %w", err)
		}
		return proxyReplyFromReply(reply)
	case *pairOutbound:
		if err := c.Send(&request.Request); err != nil {
			return ProxyReply{}, fmt.Errorf("forward(PairOutbound): %w", err)
		}
		return ProxyReply{Reply: *request.Ok(datatype.New()).(*message.Reply)}, nil
	case *replierOutbound:
		newReq := message.Request{
			Command:    request.Request.Command,
			Parameters: request.Request.Parameters,
		}
		if err := c.ReplierClient.Send(&newReq); err != nil {
			return ProxyReply{}, fmt.Errorf("forward-timeout: %w", err)
		}
		reply := <-c.ReplierClient.Receive()

		return proxyReplyFromReply(reply)
	case protocolClient.SendInterface:
		if err := c.Send(&request.Request); err != nil {
			return ProxyReply{}, fmt.Errorf("forward(SendInterface): %w", err)
		}
		return ProxyReply{Reply: *request.Ok(datatype.New()).(*message.Reply)}, nil
	case protocolClient.ReceiveInterface:
		return receiveProxyReply(c.Receive())
	default:
		return ProxyReply{}, fmt.Errorf("unsupported outbound client for %q", request.outboundURL)
	}
}

func commandFromOutboundURL(outboundURL string) string {
	parsed, err := mushroom.Parse(outboundURL)
	if err != nil || parsed.AdditionalProps == nil {
		return ""
	}
	return parsed.AdditionalProps["command"]
}

func proxyReplyFromReply(reply message.ReplyInterface) (ProxyReply, error) {
	messageReply, ok := reply.(*message.Reply)
	if !ok {
		return ProxyReply{}, fmt.Errorf("outbound reply has unexpected type %T", reply)
	}
	return ProxyReply{Reply: *messageReply}, nil
}

func receiveProxyReply(replies <-chan message.ReplyInterface) (ProxyReply, error) {
	timer := time.NewTimer(proxyBroadcastListenTimeout)
	defer timer.Stop()

	select {
	case reply, ok := <-replies:
		if !ok {
			return ProxyReply{}, fmt.Errorf("outbound receive channel closed")
		}
		return proxyReplyFromReply(reply)
	case <-timer.C:
		return ProxyReply{}, fmt.Errorf("forward-timeout")
	}
}

// Proxy's Reply functions
func (reply ProxyReply) IsProxyOk() bool {
	return false
}

// NewProxyHandlers creates an empty proxy handlers setup.
func NewProxyHandlers(serviceName string) *ProxySetup {
	if strings.HasPrefix(serviceName, "tmp") {
		panic("serviceName can not start with tmp, since it will turn handler into ipc protocol please change it")
	}
	handlersSetup := protocolHandler.NewPair()
	handlersSetup.SetEndpoint(message.NewEndpoint(serviceName+ProxyHandlersCategory, 0))

	return &ProxySetup{
		Interface:   handlersSetup,
		serviceName: serviceName,
		handlers:    make(map[Category]*ProxifiedHandler),
		routes:      make(map[string]ProxyHandleFunc),
	}
}

/*
This is overwriting any handler's routes to go through the proxy.
*/
func (setup *ProxySetup) handleFunc(request message.RequestInterface) message.ReplyInterface {
	proxyRequest, ok := request.(*ProxyRequest)
	if !ok {
		return request.Fail("proxy request has unexpected type")
	}

	proxified, allowed := setup.proxifiedForCommand(request.CommandName())
	if !allowed {
		return request.Fail("unavailable-route")
	}

	var handleFunc ProxyHandleFunc
	if proxified != nil {
		if err := setup.applyConfiguredForward(proxified, proxyRequest); err != nil {
			return request.Fail(err.Error())
		}
		handleFunc = proxified.routes[request.CommandName()]
		if handleFunc == nil && request.CommandName() != message.Any {
			handleFunc = proxified.routes[message.Any]
		}
	}
	if handleFunc == nil {
		handleFunc = setup.routes[request.CommandName()]
	}
	if handleFunc == nil && request.CommandName() != message.Any {
		handleFunc = setup.routes[message.Any]
	}
	if handleFunc == nil {
		return request.Fail("can not find the proxy handler")
	}

	reply := handleFunc(*proxyRequest)
	return &reply
}

func (setup *ProxySetup) applyConfiguredForward(proxified *ProxifiedHandler, request *ProxyRequest) error {
	if proxified == nil || proxified.proxyConfig.Category == "" {
		return nil
	}

	var ref string
	for _, url := range proxified.proxyConfig.Outbounds[request.CommandName()] {
		if url != "" {
			ref = url
			break
		}
	}
	if ref == "" {
		return nil
	}

	resolvedHandler, resolvedURL, err := proxified.resolveConfiguredForward(ref)
	if err != nil {
		return fmt.Errorf("forward outbound %q: %w", ref, err)
	}
	request.proxifiedHandler = resolvedHandler
	request.outboundURL = resolvedURL

	return nil
}

func (proxified *ProxifiedHandler) resolveConfiguredForward(forwardURL string) (string, string, error) {
	for _, outboundURL := range proxified.proxyConfig.OutboundURLs() {
		if outboundURL == forwardURL {
			return proxified.proxyConfig.Category, outboundURL, nil
		}
	}

	return "", "", fmt.Errorf("outbound %q not found", forwardURL)
}

func (setup *ProxySetup) proxifiedForCommand(command string) (*ProxifiedHandler, bool) {
	hasDeniedProxy := false
	for _, proxified := range setup.handlers {
		if proxified.proxyConfig.Category == "" {
			continue
		}
		if proxyHandlerAllowsCommand(proxified, command) {
			return proxified, true
		}
		hasDeniedProxy = true
	}
	if hasDeniedProxy {
		return nil, false
	}

	return nil, true
}

func proxyHandlerAllowsCommand(proxified *ProxifiedHandler, command string) bool {
	if proxified == nil || len(proxified.routes) == 0 {
		return true
	}
	if _, ok := proxified.routes[command]; ok {
		return true
	}
	if _, ok := proxified.routes[message.Any]; ok {
		return true
	}
	return false
}

// SetOutboundRequestOptions configures timeout and retry count for outbound forward
// clients (SyncReplier, Replier, etc.). Zero timeout or attempt leaves that setting
// at the protocol client default.
func (setup *ProxySetup) SetOutboundRequestOptions(timeout time.Duration, attempt uint8) {
	setup.outboundRequestTimeout = timeout
	setup.outboundRequestAttempt = attempt
}

// ProxifiedHandlerPublicKey returns the CURVE public key the proxified handler uses when
// dialing outbound targets (set when outbounds are registered).
func (setup *ProxySetup) ProxifiedHandlerPublicKey(category Category) (string, error) {
	proxified := setup.handlers[category]
	if proxified == nil || proxified.handler == nil {
		return "", fmt.Errorf("handler of %s category is not found", category)
	}
	if proxified.handlerPublicKey == "" {
		return "", fmt.Errorf("handler of %s category has no outbound route public key yet", category)
	}
	return proxified.handlerPublicKey, nil
}

func (setup *ProxySetup) configureOutboundRequest(client outboundClient) {
	if setup.outboundRequestTimeout <= 0 && setup.outboundRequestAttempt == 0 {
		return
	}
	options, ok := client.(outboundReceiveOptions)
	if !ok {
		return
	}
	if setup.outboundRequestTimeout > 0 {
		options.Timeout(setup.outboundRequestTimeout)
	}
	if setup.outboundRequestAttempt > 0 {
		options.Attempt(setup.outboundRequestAttempt)
	}
}

// Route the request. Optionally define the handler type.
// Adds a new proxified handler if it doesn't exist
func (setup *ProxySetup) Route(command string, handleFunc ProxyHandleFunc, handlerCategory ...string) error {
	if setup.running {
		return fmt.Errorf("I cant route when its already started. Please stop the handler first or the best way to route before starting the handler")
	}
	if len(handlerCategory) > 1 {
		return fmt.Errorf("too many handler categories")
	}
	if handleFunc == nil {
		return fmt.Errorf("proxy handle function is required when command is '%s'", command)
	}
	if len(handlerCategory) == 0 || handlerCategory[0] == "" {
		if setup.routes == nil {
			setup.routes = make(map[string]ProxyHandleFunc)
		}
		setup.routes[command] = handleFunc
		return nil
	}

	category := Category(handlerCategory[0])
	proxified := setup.handlers[category]
	if proxified == nil {
		proxified = &ProxifiedHandler{
			routes: make(map[string]ProxyHandleFunc),
		}
		p, s, _ := message.GenerateCurveKey()
		proxified.handlerSecret = s
		proxified.handlerPublicKey = p
		setup.handlers[category] = proxified
	}
	proxified.routes[command] = handleFunc

	return nil
}

// RouteCommands returns the commands registered for category.
// Commands registered without a category are included, because every handler can fall back to them.
func (setup *ProxySetup) RouteCommands(category string) ([]string, error) {
	if setup == nil {
		return nil, fmt.Errorf("proxy handlers setup is nil")
	}
	if category == "" {
		return nil, fmt.Errorf("handler category is empty")
	}
	proxified := setup.handlers[Category(category)]
	if proxified == nil {
		return nil, fmt.Errorf("handler of %s category is not found", category)
	}
	seen := make(map[string]struct{}, len(proxified.routes)+len(setup.routes))
	commands := make([]string, 0, len(proxified.routes)+len(setup.routes))
	for command := range proxified.routes {
		seen[command] = struct{}{}
		commands = append(commands, command)
	}
	for command := range setup.routes {
		if _, ok := seen[command]; ok {
			continue
		}
		commands = append(commands, command)
	}
	sort.Strings(commands)
	return commands, nil
}

// SetLogger sets the optional logger for this handlers setup and all registered handlers.
func (setup *ProxySetup) SetLogger(logger *log.Logger) error {
	setup.logger = logger

	if setup.Interface != nil {
		if err := setup.Interface.SetLogger(logger); err != nil {
			return fmt.Errorf("proxy handlers setup SetLogger: %w", err)
		}
	}

	for category, proxified := range setup.handlers {
		if proxified.handler == nil {
			continue
		}
		if err := proxified.handler.SetLogger(logger); err != nil {
			return fmt.Errorf("handler(category: '%s').SetLogger: %w", category, err)
		}
	}

	return nil
}

func (setup *ProxySetup) GetHandlersAmount() int {
	return len(setup.handlers)
}

// Start starts proxy handlers when any are registered.
func (setup *ProxySetup) Start(serviceLink string) error {
	if setup.Interface == nil {
		return fmt.Errorf("proxy handlers setup interface is nil, please create this handlers setup using NewProxyHandlers(serviceName)")
	}
	if setup.running {
		return fmt.Errorf("proxy handlers setup is already started")
	}
	setup.serviceLink = serviceLink
	if err := setup.Interface.Route(SetProxyHandlerCommand, setup.onSetProxyHandler); err != nil {
		return fmt.Errorf("proxy handlers setup Route('%s'): %w", SetProxyHandlerCommand, err)
	}
	if err := setup.Interface.Route(IsProxyHandlerExistCommand, setup.onIsProxyHandlerExist); err != nil {
		return fmt.Errorf("proxy handlers setup Route('%s'): %w", IsProxyHandlerExistCommand, err)
	}
	if err := setup.Interface.Route(IsProxyHandlerRunningCommand, setup.onIsProxyHandlerRunning); err != nil {
		return fmt.Errorf("proxy handlers setup Route('%s'): %w", IsProxyHandlerRunningCommand, err)
	}
	if err := setup.Interface.Route(StartProxyHandlerCommand, setup.onStartProxyHandler); err != nil {
		return fmt.Errorf("proxy handlers setup Route('%s'): %w", StartProxyHandlerCommand, err)
	}
	if err := setup.Interface.Route(StopProxyHandlerCommand, setup.onStopProxyHandler); err != nil {
		return fmt.Errorf("proxy handlers setup Route('%s'): %w", StopProxyHandlerCommand, err)
	}
	if err := setup.Interface.Route(StartProxyHandlersCommand, setup.onStartProxyHandlers); err != nil {
		return fmt.Errorf("proxy handlers setup Route('%s'): %w", StartProxyHandlersCommand, err)
	}
	if err := setup.Interface.Route(StopProxyHandlersCommand, setup.onStopProxyHandlers); err != nil {
		return fmt.Errorf("proxy handlers setup Route('%s'): %w", StopProxyHandlersCommand, err)
	}
	if err := setup.Interface.Route(CloseProxyHandlersCommand, setup.onCloseProxyHandlers); err != nil {
		return fmt.Errorf("proxy handlers setup Route('%s'): %w", CloseProxyHandlersCommand, err)
	}
	if err := setup.Interface.Route(RemoveProxyHandlerCommand, setup.onRemoveProxyHandler); err != nil {
		return fmt.Errorf("proxy handlers setup Route('%s'): %w", RemoveProxyHandlerCommand, err)
	}
	if err := setup.Interface.Route(CommandsCommand, setup.onCommands); err != nil {
		return fmt.Errorf("proxy handlers setup Route('%s'): %w", CommandsCommand, err)
	}
	if err := setup.Interface.Route(RequireSecureHandlerCommand, setup.onRequireSecureHandler); err != nil {
		return fmt.Errorf("proxy handlers setup Route('%s'): %w", RequireSecureHandlerCommand, err)
	}

	if err := setup.Interface.Route(RequireInboundWhitelistCommand, setup.onRequireInboundWhitelist); err != nil {
		return fmt.Errorf("proxy handlers setup Route('%s'): %w", RequireInboundWhitelistCommand, err)
	}
	if err := setup.Interface.Route(RegisterHandlerOutboundsCommand, setup.onRegisterHandlerOutbounds); err != nil {
		return fmt.Errorf("proxy handlers setup Route('%s'): %w", RegisterHandlerOutboundsCommand, err)
	}
	mushroomURL, err := mushroom.As(serviceLink, ProxyHandlersCategory)
	if err != nil {
		return fmt.Errorf("handlers.AsHandlerLink('%s'): %w", ProxyHandlersCategory, err)
	}
	setup.Interface.SetMushroomURL(mushroomURL.String())
	if err := setup.Interface.Start(); err != nil {
		return fmt.Errorf("proxy handlers setup Start: %w", err)
	}

	setup.running = true
	return nil
}

// Close closes all registered handlers.
func (setup *ProxySetup) Close() error {
	if setup.Interface == nil {
		return fmt.Errorf("proxy handlers setup interface is nil, please create this handlers setup using NewProxyHandlers(serviceName)")
	}

	if err := setup.closeProxifiedHandlers(); err != nil {
		return err
	}

	if err := setup.Interface.Close(); err != nil {
		return fmt.Errorf("proxy setup Close: %w", err)
	}
	setup.running = false

	return nil
}

// Requires 'category' (string) parameter, returns 'commands' ([]string).
func (setup *ProxySetup) onCommands(req message.RequestInterface) message.ReplyInterface {
	category, err := req.RouteParameters().StringValue("category")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('category'): %v", err))
	}

	proxified := setup.handlers[Category(category)]
	if proxified == nil {
		return req.Fail(fmt.Sprintf("handler of %s category is not found", category))
	}
	if proxified.handler == nil {
		return req.Fail(fmt.Sprintf("handler of %s category is nil", category))
	}

	commands := make([]string, 0, len(proxified.routes))
	for cmd := range proxified.routes {
		commands = append(commands, cmd)
	}
	sort.Strings(commands)
	return req.Ok(datatype.New().Set("commands", commands))
}

func controlTimeoutFromParams(params datatype.KeyValue, fallback time.Duration) time.Duration {
	if params == nil {
		return fallback
	}
	v, ok := params["timeout"]
	if !ok {
		return fallback
	}
	ns, ok := v.(uint64)
	if !ok || ns == 0 {
		return fallback
	}
	return time.Duration(ns)
}

func (setup *ProxySetup) proxifiedHandlerControl(category Category, controlTimeout time.Duration) (*protocolClient.Control, error) {
	proxified := setup.handlers[category]
	if proxified == nil || proxified.handler == nil {
		return nil, fmt.Errorf("handler of %s category is not found", category)
	}
	return newHandlerControlClient(proxified.handler, controlTimeout)
}

func (setup *ProxySetup) onRequireSecureHandler(req message.RequestInterface) message.ReplyInterface {
	category, err := req.RouteParameters().StringValue("category")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('category'): %v", err))
	}
	controlTimeout := controlTimeoutFromParams(req.RouteParameters(), time.Second)

	proxified := setup.handlers[Category(category)]
	if proxified == nil || proxified.handler == nil {
		return req.Fail(fmt.Sprintf("handler of %s category is not found", category))
	}

	if proxified.handler.IsSecure() {
		pubKey := proxified.handlerPublicKey
		return req.Ok(datatype.New().Set("public-key", pubKey))
	}

	if proxified.running {
		if err := setup.closeProxifiedHandler(proxified); err != nil {
			return req.Fail(fmt.Sprintf("setup.closeProxifiedHandler(%s): %v", category, err))
		}
	}
	proxified.handler.Secure(proxified.handlerSecret)
	if err := setup.startProxyHandler(proxified, controlTimeout); err != nil {
		return req.Fail(fmt.Sprintf("setup.startProxyHandler(%s): %v", category, err))
	}

	pubKey := proxified.handlerPublicKey
	return req.Ok(datatype.New().Set("public-key", pubKey))
}

func (setup *ProxySetup) onRequireInboundWhitelist(req message.RequestInterface) message.ReplyInterface {
	category, err := req.RouteParameters().StringValue("category")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('category'): %v", err))
	}
	cmd, err := req.RouteParameters().StringValue("command")
	if err != nil || cmd == "" {
		return req.Fail("command is required")
	}

	controlTimeout := controlTimeoutFromParams(req.RouteParameters(), time.Second)
	controlClient, err := setup.proxifiedHandlerControl(Category(category), controlTimeout)
	if err != nil {
		return req.Fail(err.Error())
	}
	defer controlClient.Close()

	secret, err := req.RouteParameters().StringValue("secret")
	if err != nil || secret == "" {
		if err := controlClient.RequireWhitelist(cmd); err != nil {
			return req.Fail(fmt.Sprintf("control.RequireWhitelist(%q): %v", cmd, err))
		}
	} else if err := controlClient.RequireWhitelist(cmd, secret); err != nil {
		return req.Fail(fmt.Sprintf("control.RequireWhitelist(%q): %v", cmd, err))
	}

	return req.Ok(datatype.New())
}

func (setup *ProxySetup) onRegisterHandlerOutbounds(req message.RequestInterface) message.ReplyInterface {
	inboundURLStr, err := req.RouteParameters().StringValue("inbound-url")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('inbound-url'): %v", err))
	}
	secret, err := req.RouteParameters().StringValue("hmac-secret")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('hmac-secret'): %v", err))
	}

	endpointKV, err := req.RouteParameters().NestedValue("outbound-endpoint")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().NestedValue('endpoint'): %v", err))
	}
	var endpoint message.Endpoint
	if err := endpointKV.Interface(&endpoint); err != nil {
		return req.Fail(fmt.Sprintf("endpoint param: %v", err))
	}

	publicKey, err := req.RouteParameters().StringValue("outbound-public-key")
	if err != nil {
		publicKey = ""
	}

	outboundUrlStr, err := req.RouteParameters().StringValue("outbound-url")
	if err != nil || outboundUrlStr == "" {
		return req.Fail("outbound-url is required")
	}

	inboundURL, err := mushroom.Parse(inboundURLStr)
	if err != nil {
		return req.Fail(fmt.Sprintf("mushroom.Parse(%q): %v", inboundURLStr, err))
	}
	outboundURL, err := mushroom.Parse(outboundUrlStr)
	if err != nil {
		return req.Fail(fmt.Sprintf("mushroom.Parse(%q): %v", outboundUrlStr, err))
	}
	topologyClient, err := topology.NewClient()
	if err != nil {
		return req.Fail(fmt.Sprintf("topology.NewClient: %v", err))
	}
	defer topologyClient.Close()

	outboundServiceConfig, err := setup.getServiceConfig(topologyClient, outboundURL)
	if err != nil {
		return req.Fail(err.Error())
	}
	category := Category(inboundURL.HandlerCategory())

	proxified := setup.handlers[category]
	if proxified == nil || proxified.handler == nil {
		return req.Fail(fmt.Sprintf("handler of %s category is not found", category))
	}

	var extensionInProxyDeps bool
	if outboundServiceConfig.Type == topologyConfig.ExtensionType {
		if setup.serviceLink == "" {
			return req.Fail("proxy service link is not set")
		}
		proxyServiceURL, err := mushroom.Parse(setup.serviceLink)
		if err != nil {
			return req.Fail(fmt.Sprintf("mushroom.Parse(%q): %v", setup.serviceLink, err))
		}
		selfServiceConfig, err := setup.getServiceConfig(topologyClient, proxyServiceURL)
		if err != nil {
			return req.Fail(err.Error())
		}
		extensionInProxyDeps, err = setup.proxyDependsOnExtensionService(selfServiceConfig, outboundURL, topologyClient)
		if err != nil {
			return req.Fail(err.Error())
		}
	}

	var routePublicKey string
	if outboundServiceConfig.Type == topologyConfig.ProxyType ||
		outboundServiceConfig.Type == topologyConfig.IndependentType ||
		(outboundServiceConfig.Type == topologyConfig.ExtensionType && !extensionInProxyDeps) {
		if proxified.handlerPublicKey == "" {
			p, s, _ := message.GenerateCurveKey()
			proxified.handlerPublicKey = p
			proxified.handlerSecret = s
		}
		if err := setup.ensureProxifiedOutboundClient(proxified, outboundURL, publicKey, secret); err != nil {
			return req.Fail(fmt.Sprintf("ensureProxifiedOutboundClient(%q): %v", outboundURL, err))
		}
		cmd := ""
		if inboundURL.AdditionalProps != nil {
			cmd = inboundURL.AdditionalProps["command"]
		}
		if cmd == "" {
			cmd = commandFromOutboundURL(outboundURL.String())
		}
		// Match syncOutboundsInConfig / topology facade URLs: handler link without command.
		proxified.proxyConfig.SetOutbound(cmd, outboundURL.HandlerLink().String())
		routePublicKey = proxified.handlerPublicKey
	} else if outboundServiceConfig.Type == topologyConfig.ExtensionType {
		controlTimeout := controlTimeoutFromParams(req.RouteParameters(), time.Second)
		controlClient, err := setup.proxifiedHandlerControl(category, controlTimeout)
		if err != nil {
			return req.Fail(err.Error())
		}
		defer controlClient.Close()

		routePublicKey, err = controlClient.SecureOutbound()
		if err != nil {
			return req.Fail(fmt.Sprintf("control.SecureOutbound(%q): %v", category, err))
		}
		cmd := outboundURL.AdditionalProps["command"]
		if err := controlClient.RegisterOutbounds(endpoint, publicKey, map[string]string{cmd: secret}, "", ""); err != nil {
			return req.Fail(fmt.Sprintf("control.RegisterOutbounds(%q): %v", category, err))
		}
	} else {
		return req.Fail(fmt.Sprintf("unsupported outbound service type %q for %q", outboundServiceConfig.Type, outboundURL))
	}

	return req.Ok(datatype.New().Set("inbound-public-key", routePublicKey))
}

// Requires 'category' (string) parameter, returns 'exists' (boolean)
func (setup *ProxySetup) onIsProxyHandlerExist(req message.RequestInterface) message.ReplyInterface {
	category, err := req.RouteParameters().StringValue("category")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('category'): %v", err))
	}

	proxified := setup.handlers[Category(category)]
	exists := proxified != nil && proxified.handler != nil

	return req.Ok(datatype.New().Set("exists", exists))
}

// Requires 'category' (string) parameter, returns 'running' (boolean)
func (setup *ProxySetup) onIsProxyHandlerRunning(req message.RequestInterface) message.ReplyInterface {
	category, err := req.RouteParameters().StringValue("category")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('category'): %v", err))
	}

	proxified := setup.handlers[Category(category)]
	if proxified == nil || proxified.handler == nil {
		return req.Fail(fmt.Sprintf("No proxified handler was set, please call %s command to set it first", SetProxyHandlerCommand))
	}

	return req.Ok(datatype.New().Set("running", proxified.running))
}

// Requires 'category' (string) parameter, returns empty reply on success
func (setup *ProxySetup) onStartProxyHandler(req message.RequestInterface) message.ReplyInterface {
	category, err := req.RouteParameters().StringValue("category")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('category'): %v", err))
	}

	proxified := setup.handlers[Category(category)]
	if err := setup.startProxyHandler(proxified, time.Second); err != nil {
		return req.Fail(err.Error())
	}

	return req.Ok(datatype.New())
}

func (setup *ProxySetup) onStartProxyHandlers(req message.RequestInterface) message.ReplyInterface {
	for category, proxified := range setup.handlers {
		if proxified == nil || proxified.handler == nil || proxified.running {
			continue
		}
		if err := setup.startProxyHandler(proxified, time.Second); err != nil {
			return req.Fail(fmt.Sprintf("setup.startProxyHandler(%s): %v", category, err))
		}
	}

	return req.Ok(datatype.New())
}

// Requires 'category' (string) parameter, returns empty reply on success
func (setup *ProxySetup) onStopProxyHandler(req message.RequestInterface) message.ReplyInterface {
	category, err := req.RouteParameters().StringValue("category")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('category'): %v", err))
	}

	proxified := setup.handlers[Category(category)]
	if err := setup.stopProxyHandler(proxified); err != nil {
		return req.Fail(err.Error())
	}

	return req.Ok(datatype.New())
}

func (setup *ProxySetup) onStopProxyHandlers(req message.RequestInterface) message.ReplyInterface {
	for category, proxified := range setup.handlers {
		if proxified == nil || !proxified.running {
			continue
		}
		if err := setup.stopProxyHandler(proxified); err != nil {
			return req.Fail(fmt.Sprintf("setup.stopProxyHandler(%s): %v", category, err))
		}
	}

	return req.Ok(datatype.New())
}

func (setup *ProxySetup) onCloseProxyHandlers(req message.RequestInterface) message.ReplyInterface {
	// Close the proxified handlers before the reply so their sockets are free
	// for a later Start. The setup socket itself closes after the reply is sent.
	if err := setup.closeProxifiedHandlers(); err != nil {
		return req.Fail(fmt.Sprintf("close proxy handlers: %v", err))
	}
	go func() {
		if setup.Interface != nil {
			_ = setup.Interface.Close()
		}
		setup.running = false
	}()
	return req.Ok(datatype.New())
}

// closeProxifiedHandlers releases every proxified handler socket.
// A running handler is closed outright so its control socket is unbound.
func (setup *ProxySetup) closeProxifiedHandlers() error {
	for _, proxified := range setup.handlers {
		if proxified == nil {
			continue
		}
		if proxified.handler != nil {
			if err := proxified.handler.Close(); err != nil {
				return fmt.Errorf("proxified handler Close: %v", err)
			}
		}
		proxified.wasStarted = false
		proxified.running = false
		if err := closeOutboundClients(proxified.outboundClients); err != nil {
			return err
		}
		proxified.outboundClients = nil
	}
	return nil
}

func (setup *ProxySetup) startProxyHandler(proxified *ProxifiedHandler, controlTimeout time.Duration) error {
	if proxified == nil || proxified.handler == nil {
		return fmt.Errorf("No proxified handler was set, please call %s command to set it first", SetProxyHandlerCommand)
	}
	if proxified.running {
		return fmt.Errorf("proxified handler is already running")
	}
	if len(proxified.routes) == 0 && len(setup.routes) == 0 {
		return fmt.Errorf("handler(category: '%s'): no routes detected. Please call service.Route() before starting.", proxified.proxyConfig.Category)
	}
	if controlTimeout <= 0 {
		controlTimeout = time.Second
	}
	if len(proxified.outboundClients) == 0 {
		outboundClients, err := setup.newOutboundClients(proxified.proxyConfig)
		if err != nil {
			return fmt.Errorf("new outbound clients: %v", err)
		}
		proxified.outboundClients = outboundClients
		if proxified.handlerSecret == "" {
			p, s, _ := message.GenerateCurveKey()
			proxified.handlerSecret = s
			proxified.handlerPublicKey = p
		}
	}
	if proxified.wasStarted {
		controlClient, err := newHandlerControlClient(proxified.handler, controlTimeout)
		if err != nil {
			return fmt.Errorf("new handler control client: %v", err)
		}
		defer controlClient.Close()
		if _, err = controlClient.StartHandler(); err != nil {
			return fmt.Errorf("handler control.StartHandler: %v", err)
		}
	} else if err := proxified.handler.Start(); err != nil {
		if !strings.Contains(err.Error(), "address already in use") {
			return fmt.Errorf("proxified handler Start: %v", err)
		}
		// The previous control socket can still own the inproc name for a moment after Close.
		_ = proxified.handler.Close()
		time.Sleep(20 * time.Millisecond)
		if err := proxified.handler.Start(); err != nil {
			return fmt.Errorf("proxified handler Start: %v", err)
		}
	}
	proxified.wasStarted = true
	proxified.running = true

	return nil
}

func (setup *ProxySetup) stopProxyHandler(proxified *ProxifiedHandler) error {
	if proxified == nil || proxified.handler == nil {
		return fmt.Errorf("No proxified handler was set, please call %s command to set it first", SetProxyHandlerCommand)
	}
	if !proxified.running {
		return fmt.Errorf("proxified handler is not running")
	}
	controlClient, err := newHandlerControlClient(proxified.handler, time.Second)
	if err != nil {
		return fmt.Errorf("new handler control client: %v", err)
	}
	defer controlClient.Close()
	if err := controlClient.HandlerStop(); err != nil {
		return fmt.Errorf("handler control.HandlerStop: %v", err)
	}
	proxified.running = false
	return nil
}

// closeProxifiedHandler stops only the proxified handler; outbound clients are kept.
func (setup *ProxySetup) closeProxifiedHandler(proxified *ProxifiedHandler) error {
	if !proxified.running {
		return fmt.Errorf("proxified handler is not running")
	}
	if err := proxified.handler.Close(); err != nil {
		return fmt.Errorf("proxified handler Close: %v", err)
	}
	proxified.wasStarted = false
	proxified.running = false

	return nil
}

// Requires 'category' (string) parameter, returns empty reply on success
func (setup *ProxySetup) onRemoveProxyHandler(req message.RequestInterface) message.ReplyInterface {
	category, err := req.RouteParameters().StringValue("category")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().StringValue('category'): %v", err))
	}

	proxified := setup.handlers[Category(category)]
	if proxified == nil || proxified.proxyConfig.Category == "" {
		return req.Fail(fmt.Sprintf("No proxified handler was set, please call %s command to set it first", SetProxyHandlerCommand))
	}
	if proxified.running {
		return req.Fail("proxified handler is running, stop it first")
	}

	proxified.handler = nil
	if err := closeOutboundClients(proxified.outboundClients); err != nil {
		return req.Fail(fmt.Sprintf("outbound clients Close: %v", err))
	}
	proxified.outboundClients = nil
	proxified.proxyConfig = topologyConfig.ProxyHandler{}

	return req.Ok(datatype.New())
}

// Requires 'config' (noPerfection/topology/config.ProxyHandler) parameter, returns empty reply on success
func (setup *ProxySetup) onSetProxyHandler(req message.RequestInterface) message.ReplyInterface {
	rawConfig, err := req.RouteParameters().NestedValue("config")
	if err != nil {
		return req.Fail(fmt.Sprintf("req.RouteParameters().NestedValue('config'): %v", err))
	}

	var proxyConfig topologyConfig.ProxyHandler
	if err := rawConfig.Interface(&proxyConfig); err != nil {
		return req.Fail(fmt.Sprintf("Can not convert 'config' to noPerfection/topology/config.ProxyHandler: %v", err))
	}
	if err := validateProxyHandlerOutbounds(proxyConfig); err != nil {
		return req.Fail(err.Error())
	}

	category := Category(proxyConfig.Category)
	proxified := setup.handlers[category]
	if proxified == nil {
		proxified = &ProxifiedHandler{
			routes: make(map[string]ProxyHandleFunc),
		}
		setup.handlers[category] = proxified
	}
	// The previous handler owns the control socket for this endpoint.
	// Replacing it without Close leaves that inproc name bound.
	if proxified.handler != nil {
		if err := proxified.handler.Close(); err != nil {
			return req.Fail(fmt.Sprintf("close previous proxy handler: %v", err))
		}
		proxified.wasStarted = false
		proxified.running = false
	}
	if len(proxified.routes) == 0 && len(setup.routes) == 0 {
		return req.Fail(fmt.Sprintf("can not set a proxy since no proxy handle for `%s` or `default` for any command proxy handle is set", category))
	}
	if err := closeOutboundClients(proxified.outboundClients); err != nil {
		return req.Fail(fmt.Sprintf("outbound clients Close: %v", err))
	}
	proxified.outboundClients = nil

	handler, err := newProxyHandler(proxyConfig.Type)
	if err != nil {
		return req.Fail(fmt.Sprintf("newProxyHandler('%s'): %v", proxyConfig.Type, err))
	}
	handler.SetEndpoint(proxyConfig.Endpoint)
	handler.SetPacker(setup)
	if setup.logger != nil {
		if err := handler.SetLogger(setup.logger); err != nil {
			return req.Fail(fmt.Sprintf("handler.SetLogger: %v", err))
		}
	}
	if err = handler.Route(message.Any, setup.handleFunc); err != nil {
		return req.Fail(fmt.Sprintf("Failed to route for proxifying (category: '%s').Route('%s'): %+v", category, message.Any, err))
	}
	mushroomURL, err := mushroom.As(setup.serviceLink, proxyConfig.Category)
	if err != nil {
		return req.Fail(fmt.Sprintf("handlers.AsHandlerLink('%s'): %v", proxyConfig.Category, err))
	}
	handler.SetMushroomURL(mushroomURL.String())

	proxified.handler = handler
	proxified.proxyConfig = proxyConfig
	proxified.wasStarted = false
	proxified.outboundClients, err = setup.newOutboundClients(proxyConfig)
	if err != nil {
		return req.Fail(fmt.Sprintf("new outbound clients: %v", err))
	}
	proxified.running = false

	return req.Ok(datatype.New())
}

func validateProxyHandlerOutbounds(proxyConfig topologyConfig.ProxyHandler) error {
	for command, urls := range proxyConfig.Outbounds {
		for i, outboundURL := range urls {
			if outboundURL == "" {
				return fmt.Errorf("outbounds[%q][%d] url is required", command, i)
			}
		}
	}

	return nil
}

func (setup *ProxySetup) getServiceConfig(tp *topology.Client, serviceURL mushroom.TopologyURL) (topologyConfig.Service, error) {
	serviceRef := serviceURL.As(mushroom.SERVICE).AsDereference().String()
	if link, err := tp.GetLink(serviceRef); err == nil && link != "" {
		if resolved, err := mushroom.Parse(link); err == nil {
			serviceRef = resolved.As(mushroom.SERVICE).AsDereference().String()
		}
	}
	service, err := tp.Service(serviceRef)
	if err != nil {
		return topologyConfig.Service{}, fmt.Errorf("topology.Service(%q): %w", serviceRef, err)
	}
	return service, nil
}

// proxyDependsOnExtensionService reports whether this proxy's handler-deps or command-deps list the outbound extension service.
func (setup *ProxySetup) proxyDependsOnExtensionService(self topologyConfig.Service, outboundURL mushroom.TopologyURL, tp *topology.Client) (bool, error) {
	targetDeref := outboundURL.As(mushroom.SERVICE).AsDereference().String()
	matchExtensionLinks := func(links []string) (bool, error) {
		for _, ref := range links {
			if ref == "" {
				continue
			}
			link, err := tp.GetLink(ref)
			if err != nil {
				return false, fmt.Errorf("topology.GetLink(%q): %w", ref, err)
			}
			parsed, err := mushroom.Parse(link)
			if err != nil {
				return false, fmt.Errorf("mushroom.Parse(%q): %w", link, err)
			}
			if parsed.As(mushroom.SERVICE).AsDereference().String() == targetDeref {
				return true, nil
			}
		}
		return false, nil
	}

	for _, dep := range self.HandlerDeps {
		ok, err := matchExtensionLinks(dep.Extensions)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}

	for _, variant := range self.Handlers {
		handler, ok := variant.AsIndependentHandler()
		if !ok {
			continue
		}
		for _, dep := range handler.CommandDeps {
			ok, err := matchExtensionLinks(dep.Extensions)
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
		}
	}

	return false, nil
}

func (setup *ProxySetup) ensureProxifiedOutboundClient(proxified *ProxifiedHandler, outboundURL mushroom.TopologyURL, allowKey string, hmacSecret string) error {
	if proxified == nil {
		return fmt.Errorf("proxified handler is nil")
	}
	if proxified.outboundClients == nil {
		proxified.outboundClients = make(map[string]outboundClient)
	}
	// Key by handler link so it matches topology Outbounds and newOutboundClients.
	clientKey := outboundURL.HandlerLink().String()
	cmd := ""
	if outboundURL.AdditionalProps != nil {
		cmd = outboundURL.AdditionalProps["command"]
	}
	if proxified.outboundCmdSecrets == nil {
		proxified.outboundCmdSecrets = make(map[string]map[string]string)
	}
	if cmd != "" && hmacSecret != "" {
		if proxified.outboundCmdSecrets[clientKey] == nil {
			proxified.outboundCmdSecrets[clientKey] = make(map[string]string)
		}
		proxified.outboundCmdSecrets[clientKey][cmd] = hmacSecret
	}
	if routeKey := outboundURL.String(); routeKey != clientKey {
		if client, ok := proxified.outboundClients[routeKey]; ok && client != nil {
			_ = client.Close()
			delete(proxified.outboundClients, routeKey)
		}
	}
	// Always rebuild so peer endpoint/port changes (crash recovery) are picked up;
	// re-apply every cached command secret on the shared handler-link client.
	if client, ok := proxified.outboundClients[clientKey]; ok && client != nil {
		if err := client.Close(); err != nil {
			return fmt.Errorf("client.Close: %w", err)
		}
	}

	handler, err := setup.resolveOutboundHandler(outboundURL)
	if err != nil {
		return fmt.Errorf(`this.resolveOutboundHandler: %w`, err)
	}
	client, err := setup.newOutboundClient(handler)
	if err != nil {
		return fmt.Errorf(`newOutboundClient: %w`, err)
	}
	if allowKey != "" {
		client.Allow(allowKey)
	}
	client.Secure(proxified.handlerSecret)
	for c, secret := range proxified.outboundCmdSecrets[clientKey] {
		if err := client.Whitelist(c, secret); err != nil {
			return fmt.Errorf("client.Whitelist(%q): %w", c, err)
		}
	}
	setup.configureOutboundRequest(client)

	proxified.outboundClients[clientKey] = client
	return nil
}

func (setup *ProxySetup) resolveOutboundHandler(mushroomURL mushroom.TopologyURL) (topologyConfig.IndependentHandler, error) {
	topologyClient, err := topology.NewClient()
	if err != nil {
		return topologyConfig.IndependentHandler{}, fmt.Errorf("topology.NewClient: %w\n", err)
	}
	defer topologyClient.Close()

	record, err := topologyClient.Handler(mushroomURL.HandlerLink().AsDereference().String())
	if err != nil {
		return topologyConfig.IndependentHandler{}, fmt.Errorf("topology.Handler(%q): %w\n", mushroomURL.HandlerLink().AsDereference().String(), err)
	}
	handler, ok := record.AsIndependentHandler()
	if !ok {
		return topologyConfig.IndependentHandler{}, fmt.Errorf("outbound %q is not an independent handler", mushroomURL)
	}
	return handler, nil
}

func (setup *ProxySetup) newOutboundClients(proxyConfig topologyConfig.ProxyHandler) (map[string]outboundClient, error) {
	clients := make(map[string]outboundClient)
	commands := make([]string, 0, len(proxyConfig.Outbounds))
	for command := range proxyConfig.Outbounds {
		commands = append(commands, command)
	}
	sort.Strings(commands)
	for _, command := range commands {
		for i, outboundURL := range proxyConfig.Outbounds[command] {
			if outboundURL == "" {
				_ = closeOutboundClients(clients)
				return nil, fmt.Errorf("outbounds[%q][%d] url is required", command, i)
			}
			if _, exists := clients[outboundURL]; exists {
				continue
			}
			mushroomURL, err := mushroom.Parse(outboundURL)
			if err != nil {
				_ = closeOutboundClients(clients)
				return nil, fmt.Errorf("mushroom.Parse(%q): %w", outboundURL, err)
			}
			handler, err := setup.resolveOutboundHandler(mushroomURL)
			if err != nil {
				_ = closeOutboundClients(clients)
				return nil, fmt.Errorf("outbounds[%q][%d] %q: %w", command, i, outboundURL, err)
			}
			client, err := setup.newOutboundClient(handler)
			if err != nil {
				_ = closeOutboundClients(clients)
				return nil, fmt.Errorf("outbounds[%q][%d].newOutboundClient('%q'): %w", command, i, outboundURL, err)
			}
			clients[outboundURL] = client
		}
	}
	return clients, nil
}

func (setup *ProxySetup) newOutboundClient(handler topologyConfig.IndependentHandler) (outboundClient, error) {
	var client outboundClient
	switch handler.Type {
	case topologyConfig.SyncReplierType:
		syncClient, err := protocolClient.NewSyncReplier(handler.Endpoint.Id, handler.Endpoint.Port)
		if err != nil {
			return nil, fmt.Errorf(`protocol/client.NewSyncReplier: %s`, err)
		}
		if setup.outboundRequestTimeout > 0 {
			syncClient.Timeout(setup.outboundRequestTimeout)
		}
		if setup.outboundRequestAttempt > 0 {
			syncClient.Attempt(setup.outboundRequestAttempt)
		}
		client = &syncReplierOutbound{syncClient, handler.Type}
	case topologyConfig.ReplierType:
		replierClient, err := protocolClient.NewReplier(handler.Endpoint.Id, handler.Endpoint.Port)
		if err != nil {
			return nil, err
		}
		client = &replierOutbound{replierClient, handler.Type}
	case topologyConfig.PublisherType:
		pubClient, err := protocolClient.NewPublisher(handler.Endpoint.Id, handler.Endpoint.Port)
		if err != nil {
			return nil, fmt.Errorf(`protocol/client.NewPublisher: %w`, err)
		}
		outbound := &publisherOutbound{pubClient, handler.Type}
		configureOutboundReceiver(outbound)
		client = outbound
	case topologyConfig.PairType:
		pairClient, err := protocolClient.NewPair(handler.Endpoint.Id, handler.Endpoint.Port)
		if err != nil {
			return nil, fmt.Errorf(`protocol/client.NewPair: %w`, err)
		}
		client = &pairOutbound{pairClient, handler.Type}
	case topologyConfig.WorkerType:
		workerClient, err := protocolClient.NewWorker(handler.Endpoint.Id, handler.Endpoint.Port)
		if err != nil {
			return nil, fmt.Errorf(`protocol/client.NewWorker: %w`, err)
		}
		client = &workerOutbound{workerClient, handler.Type}
	default:
		return nil, fmt.Errorf("unsupported outbound handler type: %s", handler.Type)
	}
	setup.configureOutboundRequest(client)
	return client, nil
}

func configureOutboundReceiver(client outboundClient) {
	options, ok := client.(outboundReceiveOptions)
	if !ok {
		return
	}
	options.Timeout(proxyBroadcastListenTimeout)
	options.Attempt(proxyReceiveAttempt)
}

func closeOutboundClients(clients map[string]outboundClient) error {
	for outboundURL, client := range clients {
		if client == nil {
			continue
		}
		if err := client.Close(); err != nil {
			return fmt.Errorf("outbound client(%s).Close: %w", outboundURL, err)
		}
	}
	return nil
}

func (setup *ProxySetup) defaultOutbound() (string, string, error) {
	proxified, err := setup.firstProxifiedHandler()
	if err != nil {
		return "", "", err
	}
	if proxified.proxyConfig.Category == "" {
		return "", "", fmt.Errorf("first proxified handler has no proxy config")
	}
	urls := proxified.proxyConfig.OutboundURLs()
	if len(urls) == 0 {
		return "", "", fmt.Errorf("where to forward request? the first proxified handler(url:%s) has no outbounds", proxified.handler.MushroomURL())
	}

	return proxified.proxyConfig.Category, urls[0], nil
}

func (setup *ProxySetup) resolveForwardTarget(category, ref string) (string, string, error) {
	parsed, err := mushroom.Parse(ref)
	if err != nil {
		// A plain command name is not a mushroom link. Match it against outbound command tags.
		if !strings.Contains(ref, "pkg:") {
			return setup.outboundForCommand(category, ref)
		}
		return "", "", fmt.Errorf("mushroom.Parse('%s'): %w", ref, err)
	}
	if !parsed.URL {
		return setup.outboundForCommand(category, parsed.String())
	}
	return setup.resolveOutboundRef(category, ref)
}

func (setup *ProxySetup) outboundForCommand(category, command string) (string, string, error) {
	for _, proxified := range setup.proxifiedHandlers(category) {
		for _, outboundURL := range proxified.proxyConfig.Outbounds[command] {
			if outboundURL != "" {
				return proxified.proxyConfig.Category, outboundURL, nil
			}
		}
	}
	for _, proxified := range setup.proxifiedHandlers(category) {
		for _, outboundURL := range proxified.proxyConfig.OutboundURLs() {
			if commandFromOutboundURL(outboundURL) == command {
				return proxified.proxyConfig.Category, outboundURL, nil
			}
		}
	}
	return "", "", fmt.Errorf("no outbound for command %q", command)
}

func (setup *ProxySetup) proxifiedHandlers(category string) []*ProxifiedHandler {
	if category != "" {
		proxified := setup.handlers[Category(category)]
		if proxified == nil {
			return nil
		}
		return []*ProxifiedHandler{proxified}
	}
	handlers := make([]*ProxifiedHandler, 0, len(setup.handlers))
	for _, name := range setup.sortedProxifiedCategories() {
		if proxified := setup.handlers[Category(name)]; proxified != nil {
			handlers = append(handlers, proxified)
		}
	}
	return handlers
}

func (setup *ProxySetup) resolveOutboundRef(category, ref string) (string, string, error) {
	if ref == "" {
		return "", "", fmt.Errorf("outbound ref is empty")
	}

	serviceName, serviceLevel := outboundServiceName(ref)
	var serviceHandler string
	var serviceOutbound string
	for _, proxified := range setup.proxifiedHandlers(category) {
		for _, outboundURL := range proxified.proxyConfig.OutboundURLs() {
			if outboundURL == ref {
				return proxified.proxyConfig.Category, outboundURL, nil
			}
			if serviceLevel && serviceOutbound == "" && strings.Contains(outboundURL, "services[name:"+serviceName+"]") {
				serviceHandler = proxified.proxyConfig.Category
				serviceOutbound = outboundURL
			}
		}
	}
	if serviceOutbound != "" {
		return serviceHandler, serviceOutbound, nil
	}

	return "", "", fmt.Errorf("outbound %q is not in the proxy outbound list", ref)
}

// outboundServiceName reports the services[name:...] filter when ref is a service link
// with no route command. A route link stays an exact outbound match.
func outboundServiceName(ref string) (string, bool) {
	parsed, err := mushroom.Parse(ref)
	if err != nil || parsed.IsRouteExist() {
		return "", false
	}
	const marker = "services[name:"
	start := strings.Index(ref, marker)
	if start < 0 {
		return "", false
	}
	rest := ref[start+len(marker):]
	end := strings.Index(rest, "]")
	if end <= 0 {
		return "", false
	}
	return rest[:end], true
}

func (setup *ProxySetup) sortedProxifiedCategories() []string {
	categories := make([]string, 0, len(setup.handlers))
	for category := range setup.handlers {
		categories = append(categories, string(category))
	}
	sort.Strings(categories)
	return categories
}

func (setup *ProxySetup) firstProxifiedHandler() (*ProxifiedHandler, error) {
	if len(setup.handlers) == 0 {
		return nil, fmt.Errorf("no proxified handlers")
	}

	for _, category := range setup.sortedProxifiedCategories() {
		proxified := setup.handlers[Category(category)]
		if proxified != nil && proxified.proxyConfig.Category != "" {
			return proxified, nil
		}
	}

	return nil, fmt.Errorf("no proxified handler configs")
}

func newProxyHandler(handlerType topologyConfig.HandlerType) (protocolHandler.Interface, error) {
	switch handlerType {
	case topologyConfig.SyncReplierType:
		return protocolHandler.NewSyncReplier(), nil
	case topologyConfig.ReplierType:
		return protocolHandler.NewReplier(), nil
	case topologyConfig.PublisherType:
		return protocolHandler.NewPublisher(), nil
	case topologyConfig.PairType:
		return protocolHandler.NewPair(), nil
	case topologyConfig.WorkerType:
		return protocolHandler.NewWorker(), nil
	default:
		return nil, fmt.Errorf("unsupported handler type: %s", handlerType)
	}
}

func newHandlerControlClient(handler protocolHandler.Interface, controlTimeout time.Duration) (*protocolClient.Control, error) {
	endpoint := handler.Endpoint()
	if endpoint == (message.Endpoint{}) {
		return nil, fmt.Errorf("handler endpoint is empty")
	}
	if controlTimeout <= 0 {
		controlTimeout = time.Second
	}

	controlEndpoint := protocolHandler.NewInternalControlEndpoint(endpoint)
	controlClient, err := protocolClient.NewControl(controlEndpoint.Id, controlEndpoint.Port)
	if err != nil {
		return nil, fmt.Errorf("client.NewControl('%s'): %w", controlEndpoint.Id, err)
	}
	controlClient.Timeout(controlTimeout)
	controlClient.Attempt(1)

	return controlClient, nil
}

/****************************************************************************
 * ProxyHandlers also implements the message.Packer interface.
 * Although all messages within noPerfection must follow noPerfection/protocol/message.RequestInterface and noPerfection/protocol/message.ReplyInterface interfaces,
 * With the packers we can add a tail to them and within the structs like this ProxyHandler,
****************************************************************************/

func (setup *ProxySetup) DeserializeRequest(zmqEnvelope []string) (message.RequestInterface, string, error) {
	return setup.deserializeProxyRequest(zmqEnvelope)
}

func (setup *ProxySetup) deserializeProxyRequest(zmqEnvelope []string) (message.RequestInterface, string, error) {
	if err := message.ValidEnvelope(zmqEnvelope); err != nil {
		return nil, "", err
	}

	conId, msg, tail := message.EnvelopeToMessage(zmqEnvelope)
	hmacHash, outboundRef, err := setup.parseProxyRequestTail(tail)
	if err != nil {
		return nil, "", err
	}

	data, err := datatype.NewFromString(msg)
	if err != nil {
		return nil, "", fmt.Errorf("failed to convert message string %s to key-value: %v", msg, err)
	}

	var request message.Request
	err = data.Interface(&request)
	if err != nil {
		return nil, "", fmt.Errorf("failed to convert key-value %v to intermediate interface: %v", data, err)
	}

	if request.String() == "" {
		return nil, "", fmt.Errorf("failed to validate")
	}
	request.SetConId(conId)

	var proxifiedHandler string
	var outboundURL string
	if outboundRef != "" {
		proxifiedHandler, outboundURL, err = setup.resolveOutboundRef("", outboundRef)
		if err != nil {
			return nil, "", err
		}
	} else {
		proxifiedHandler, outboundURL, err = setup.defaultOutbound()
		if err != nil {
			// Local proxy routes can run without outbounds; Forward() resolves them later.
			proxified, ferr := setup.firstProxifiedHandler()
			if ferr != nil {
				return nil, "", err
			}
			if proxified.proxyConfig.Category == "" {
				return nil, "", err
			}
			proxifiedHandler = proxified.proxyConfig.Category
			outboundURL = ""
		}
	}

	return &ProxyRequest{
		Request:          request,
		proxifiedHandler: proxifiedHandler,
		outboundURL:      outboundURL,
		handlersSetup:    setup,
	}, hmacHash, nil
}

func (setup *ProxySetup) parseProxyRequestTail(tail []string) (hmacHash string, outboundRef string, err error) {
	switch len(tail) {
	case 0:
		return "", "", nil
	case 1:
		if _, _, resolveErr := setup.resolveOutboundRef("", tail[0]); resolveErr == nil {
			return "", tail[0], nil
		}
		return tail[0], "", nil
	default:
		return tail[0], tail[1], nil
	}
}

func proxyEnvelopeHMACTail(hmac ...string) []string {
	if len(hmac) > 0 && hmac[0] != "" {
		return []string{hmac[0]}
	}
	return nil
}

func (setup *ProxySetup) DeserializeReply(zmqEnvelope []string) (message.ReplyInterface, string, error) {
	if err := message.ValidEnvelope(zmqEnvelope); err != nil {
		return nil, "", err
	}

	conId, msg, tail := message.EnvelopeToMessage(zmqEnvelope)
	hmacHash, _ := proxyHMACFromTail(tail)
	data, err := datatype.NewFromString(msg)
	if err != nil {
		return nil, "", fmt.Errorf("datatype.NewFromString: %w", err)
	}

	var reply message.Reply
	err = data.Interface(&reply)
	if err != nil {
		return nil, "", fmt.Errorf("failed to serialize key-value to msg.Reply: %v", err)
	}
	reply.SetConId(conId)

	if reply.String() == "" {
		return nil, "", fmt.Errorf("validation failed")
	}

	return &ProxyReply{Reply: reply}, hmacHash, nil
}

func proxyHMACFromTail(tail []string) (hmacHash string, rest []string) {
	if len(tail) == 0 {
		return "", tail
	}
	return tail[0], tail[1:]
}

func (setup *ProxySetup) SerializeRequest(request message.RequestInterface, hmac ...string) ([]string, error) {
	str := request.String()
	if str == "" {
		return nil, fmt.Errorf("request.String returned an empty string")
	}

	tail := proxyEnvelopeHMACTail(hmac...)
	if proxyRequest, ok := request.(*ProxyRequest); ok {
		if proxyRequest.outboundURL != "" {
			tail = append(tail, proxyRequest.outboundURL)
		}
	}

	return message.MessageToEnvelope(request.ConId(), str, tail...), nil
}

func (setup *ProxySetup) SerializeReply(reply message.ReplyInterface, hmac ...string) ([]string, error) {
	str := reply.String()
	if str == "" {
		return nil, fmt.Errorf("request.String returned an empty string")
	}

	return message.MessageToEnvelope(reply.ConId(), str, proxyEnvelopeHMACTail(hmac...)...), nil
}

func (setup *ProxySetup) EmptyRequest() message.RequestInterface {
	return &ProxyRequest{}
}

func (setup *ProxySetup) EmptyReply() message.ReplyInterface {
	return &ProxyReply{}
}
