package manager

import (
	"fmt"
	"strings"
	"time"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/topology"
	"github.com/noPerfection/topology/config"
)

const ipcManagerProbeTimeout = 100 * time.Millisecond

func probeTimeout(protocol string) time.Duration {
	// For IPC or Inproc manager handlers, use a shorter timeout.
	if protocol == "inproc" || protocol == "ipc" {
		return ipcManagerProbeTimeout
	}
	// For TCP use seconds.
	return topology.DefaultTimeout
}

// managerBindGone reports that no manager is accepting connections for service.
// Inproc connect fails immediately when nothing is bound. IPC keeps the socket
// file after the process dies, so a timeout is the dead signal there.
func managerBindGone(service config.Service) (bool, error) {
	endpoint, err := ManagerEndpointForService(service)
	if err != nil {
		return false, err
	}
	// A live manager answers well inside a second. The short IPC probe timeout
	// treats a busy manager as dead and handshake then restarts it.
	_, probeErr := probeRemoteManagerTimeout(endpoint, service, service.Name, time.Second)
	if probeErr == nil || managerProbeMeansUp(probeErr) {
		return false, nil
	}
	// A missing inproc bind is reported as request-timeout by the replier client.
	return managerUnreachable(probeErr), nil
}

func managerProbeTimeout(service config.Service) time.Duration {
	// For IPC or Inproc manager handlers, use a shorter timeout.
	if managerHandler, err := service.HandlerByCategory(config.ServiceManagerCategory); err == nil {
		if handler, ok := managerHandler.AsIndependentHandler(); ok {
			if handler.Endpoint.IsIpc() || handler.Endpoint.IsInproc() {
				return ipcManagerProbeTimeout
			}
		}
	}
	// For TCP use seconds.
	return topology.DefaultTimeout
}

// handlerControlTimeout is for local handler control calls (RequireSecure may restart the handler).
func handlerControlTimeout(service config.Service) time.Duration {
	return managerProbeTimeout(service) * 2
}

// DefaultHandshakeRequestTimeout is the default per-request timeout for handshake RPCs.
func DefaultHandshakeRequestTimeout() time.Duration {
	return handshakeRequestTimeoutByProtocol("")
}

// handshakeRequestTimeoutByProtocol covers callee onWhitelistCaller work across multiple handler control/setup round-trips.
func handshakeRequestTimeoutByProtocol(protocol string) time.Duration {
	timeout := probeTimeout(protocol)
	min := topology.DefaultTimeout
	if timeout < min {
		timeout = min
	}
	return timeout
}

// handshakeRequestTimeout covers callee onWhitelistCaller work across multiple handler control/setup round-trips.
func handshakeRequestTimeout(service config.Service) time.Duration {
	timeout := handlerControlTimeout(service)
	min := topology.DefaultTimeout
	if timeout < min {
		timeout = min
	}
	return timeout
}

func resolveProbeServiceTimeout(probeLimit ...time.Duration) time.Duration {
	if len(probeLimit) == 0 || probeLimit[0] <= 0 {
		return topology.DefaultTimeout
	}
	if probeLimit[0] > topology.DefaultTimeout {
		return topology.DefaultTimeout
	}
	return probeLimit[0]
}

func probeServiceRunning(node *topology.Client, serviceURL mushroom.TopologyURL, probeLimit ...time.Duration) (bool, error) {
	node.Attempt(1)
	node.Timeout(resolveProbeServiceTimeout(probeLimit...))
	running, err := node.Request(&message.Request{
		Command:    topology.IsServiceRunning,
		Parameters: datatype.New().Set("service", serviceURL.As(mushroom.SERVICE).AsDereference().String()),
	})
	if err != nil {
		return false, err
	}
	if !running.IsOK() {
		msg := running.ErrorMessage()
		if strings.Contains(msg, message.ErrAccessDenied.Error()) {
			return false, fmt.Errorf("reply.Message: %w (%s)", message.ErrAccessDenied, msg)
		}
		return false, fmt.Errorf("reply.Message: %s", msg)
	}
	return true, nil
}
