// Shared plug-and-play (pp) helpers for proxy_pnp_unit*_test.go.
package service

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	protocolClient "github.com/noPerfection/protocol/client"
	"github.com/noPerfection/protocol/message"
	"github.com/stretchr/testify/require"
)

const (
	pnpCmdHello   = "hello"
	pnpCmdForward = "forward"

	// Client → proxy main handler (REQ wait for reply).
	pnpClientTimeout = time.Second
	// Unit 1: proxy not started yet.
	pnpPreStartTimeout = 150 * time.Millisecond
	// Proxy Forward() → downstream handler (SetOutboundRequestOptions); keep short in PnP tests.
	pnpForwardOutboundTimeout = 150 * time.Millisecond
	pnpClientAttempt          = uint8(1)
)

func pnpHelloWorldHandler(req ProxyRequest) ProxyReply {
	return ProxyReply{Reply: *req.Ok(datatype.New().Set("message", "hello world")).(*Reply)}
}

func pnpHelloProxyHandler(req ProxyRequest) ProxyReply {
	reply, err := req.Forward()
	if err != nil {
		return ProxyReply{Reply: *req.Fail(err.Error()).(*Reply)}
	}
	return reply
}

func pnpProxyClient(t *testing.T, endpoint message.Endpoint, timeout time.Duration) *protocolClient.SyncReplierClient {
	t.Helper()
	client, err := protocolClient.NewSyncReplier(endpoint.Id, endpoint.Port)
	require.NoError(t, err)
	client.Timeout(timeout)
	client.Attempt(pnpClientAttempt)
	return client
}

func pnpRequest(t *testing.T, client *protocolClient.SyncReplierClient, command string) (message.ReplyInterface, error) {
	t.Helper()
	return client.Request(&message.Request{
		Command:    command,
		Parameters: datatype.New(),
	})
}

func requirePnPRequestTimeout(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	if errors.Is(err, message.ErrReqTimeout) {
		return
	}
	lower := strings.ToLower(err.Error())
	require.True(t, strings.Contains(lower, "timeout"), "expected timeout error, got: %v", err)
}
