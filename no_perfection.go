package service

import (
	"fmt"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/client"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/handlers"
	topologyConfig "github.com/noPerfection/topology/config"
)

type (
	// RequestInterface is the request passed to route handlers.
	RequestInterface = message.RequestInterface
	// ReplyInterface is the reply returned from route handlers.
	ReplyInterface = message.ReplyInterface
	// HandlerType is the client handler protocol to connect to.
	HandlerType        = topologyConfig.HandlerType
	Handler            = topologyConfig.Handler
	IndependentHandler = topologyConfig.IndependentHandler
	ProxyHandler       = topologyConfig.ProxyHandler
	ExtensionHandler   = topologyConfig.ExtensionHandler
	Config             = topologyConfig.Service
	Dependency         = topologyConfig.DepService
	ProxyRequest       = handlers.ProxyRequest
	ProxyReply         = handlers.ProxyReply
	Request            = message.Request
	Reply              = message.Reply
	// KeyValue is the protocol parameter map type.
	KeyValue = datatype.KeyValue
)

const (
	// Service types
	IndependentType = topologyConfig.IndependentType
	ProxyType       = topologyConfig.ProxyType
	ExtensionType   = topologyConfig.ExtensionType
	// Handler types
	SyncReplierType = topologyConfig.SyncReplierType
	PublisherType   = topologyConfig.PublisherType
	ReplierType     = topologyConfig.ReplierType
	PairType        = topologyConfig.PairType
	WorkerType      = topologyConfig.WorkerType
	//--
	AnyCmd                 = message.Any
	DefaultHandlerCategory = handlers.DefaultHandlerCategory
	ServiceManagerCategory = topologyConfig.ServiceManagerCategory
	// MainAnchorVarParameter is the topology service Parameters key for host main() anchor var.
	MainAnchorVarParameter = topologyConfig.MainAnchorVarParameter
	// MainTopologyVarParameter names the host main() variable passed to startInprocTopology.
	MainTopologyVarParameter = topologyConfig.MainTopologyVarParameter
)

// Alias for noPerfection/protocol/message.NewEndpoint
var NewEndpoint = message.NewEndpoint

// Alias for noPerfection/protocol/message.GenerateCurveKey.
var GenerateCurveKey = message.GenerateCurveKey
var GenerateSecret = message.GenerateSecret

// NewKeyValue creates an empty parameter map (alias for datatype.New).
var NewKeyValue = datatype.New

// NewKeyValueFromString parses JSON into a KeyValue (alias for datatype.NewFromString).
var NewKeyValueFromString = datatype.NewFromString

// NewClient connects to a service handler. All parameters are optional.
// Pass id (string), port (uint, uint64, or int), and handler type (HandlerType) in any order.
// Defaults: localhost, 8000, ReplierType.
func NewClient(params ...any) (*client.Socket, error) {
	id := handlers.DefaultHandlerEndpoint.Id
	port := handlers.DefaultHandlerEndpoint.Port
	handlerType := ReplierType

	for _, param := range params {
		switch value := param.(type) {
		case string:
			id = value
		case HandlerType:
			handlerType = value
		case uint64:
			port = value
		case uint:
			port = uint64(value)
		case int:
			if value < 0 {
				return nil, fmt.Errorf("port must be non-negative")
			}
			port = uint64(value)
		default:
			return nil, fmt.Errorf("unsupported client parameter type %T", param)
		}
	}

	return client.New(id, port, client.HandlerType(handlerType))
}

// RequestMsg builds a client request. parameters are optional.
// Pass map[string]any{...} or datatype.KeyValue. Returns nil when parameters are invalid.
func RequestMsg(cmd string, parameters ...any) RequestInterface {
	var err error
	var kv datatype.KeyValue
	if len(parameters) == 0 || parameters[0] == nil {
		kv = datatype.New()
	} else {
		switch params := parameters[0].(type) {
		case datatype.KeyValue:
			kv = params
		default:
			kv, err = datatype.NewFromInterface(params)
			if err != nil {
				return nil
			}
		}
	}
	return &message.Request{
		Command:    cmd,
		Parameters: kv,
	}
}
