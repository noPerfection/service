// Shared plug-and-play (PnP) helpers for ext_pnp_unit{1..5}_test.go.
package service

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	protocolClient "github.com/noPerfection/protocol/client"
	protocolHandler "github.com/noPerfection/protocol/handler"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/mushroom"
	"github.com/stretchr/testify/require"
)

const extPnPHandshakeSettle = 1200 * time.Millisecond

const extPnPCmdGreeting = "greeting"

func extPnPServiceLink(name string) string {
	return fmt.Sprintf("pkg:$?var=services[name:%s]", name)
}

func extPnPSetExtensionMushroomURL(t *testing.T, ext *Extension, configPath string) {
	t.Helper()
	abs, err := filepath.Abs(configPath)
	require.NoError(t, err)
	hostLink := fmt.Sprintf(
		"pkg:json/%s#%s?var=services[name:%s]",
		filepath.Dir(abs),
		filepath.Base(abs),
		ext.rawMushroomURL,
	)
	ext.mushroomURL, err = mushroom.Parse(hostLink)
	require.NoError(t, err)
}

func extPnPExtensionConfig(
	name string,
	mainEP, mgrEP message.Endpoint,
	mgrPub, mgrSec, moduleURL string,
) Config {
	return Config{
		Type:      ExtensionType,
		Name:      name,
		ModuleUrl: moduleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, mgrPub).
			Set(ManagerSecretKeyParameter, mgrSec),
		Handlers: []Handler{
			ExtensionHandler{
				IndependentHandler: IndependentHandler{
					Type:     SyncReplierType,
					Category: DefaultHandlerCategory,
					Endpoint: mainEP,
				},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: mgrEP,
			},
		},
	}
}

func extPnPIndependentConfig(
	name string,
	mainEP, mgrEP message.Endpoint,
	mgrPub, mgrSec, moduleURL string,
	handlerExtNames []string,
	commandExtNames map[string][]string,
) Config {
	main := IndependentHandler{
		Type:     SyncReplierType,
		Category: DefaultHandlerCategory,
		Endpoint: mainEP,
	}
	for cmd, exts := range commandExtNames {
		links := make([]string, 0, len(exts))
		for _, ext := range exts {
			links = append(links, extPnPServiceLink(ext))
		}
		main.CommandDeps = append(main.CommandDeps, Dependency{
			Name:       cmd,
			Extensions: links,
		})
	}
	cfg := Config{
		Type:      IndependentType,
		Name:      name,
		ModuleUrl: moduleURL,
		Parameters: datatype.New().
			Set(manager.ManagerPublicKeyParam, mgrPub).
			Set(ManagerSecretKeyParameter, mgrSec),
		Handlers: []Handler{
			main,
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: mgrEP,
			},
		},
	}
	if len(handlerExtNames) > 0 {
		links := make([]string, 0, len(handlerExtNames))
		for _, ext := range handlerExtNames {
			links = append(links, extPnPServiceLink(ext))
		}
		cfg.HandlerDeps = []Dependency{{
			Name:       DefaultHandlerCategory,
			Extensions: links,
		}}
	}
	return cfg
}

func extPnPNewExtension(
	t *testing.T,
	name, configPath, moduleURL string,
	routes map[string]string,
) (*Extension, message.Endpoint, string, string) {
	t.Helper()
	mainEP := protocolEndpoint(t, name+"-main", "tcp")
	mgrEP := protocolEndpoint(t, name+"-manager", "tcp")
	mgrPub, mgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	ext, err := NewExt(name)
	require.NoError(t, err)
	requireTopologyFilepath(t, ext, configPath)
	extPnPSetExtensionMushroomURL(t, ext, configPath)
	require.NoError(t, ext.SetServiceConfig(extPnPExtensionConfig(name, mainEP, mgrEP, mgrPub, mgrSec, moduleURL)))
	ext.SetHandshakeInterval(100 * time.Millisecond)
	ext.SetHandshakeRequestTimeout(time.Second)
	for cmd, msg := range routes {
		replyMsg := msg
		require.NoError(t, ext.Route(cmd, func(req message.RequestInterface) message.ReplyInterface {
			return req.Ok(datatype.New().Set("message", replyMsg))
		}, DefaultHandlerCategory))
	}
	return ext, mainEP, mgrPub, mgrSec
}

func extPnPNewIndependent(
	t *testing.T,
	name, configPath, moduleURL string,
	handlerExtNames []string,
	commandExtNames map[string][]string,
) (*Independent, message.Endpoint) {
	t.Helper()
	mainEP := protocolEndpoint(t, name+"-main", "tcp")
	mgrEP := protocolEndpoint(t, name+"-manager", "tcp")
	mgrPub, mgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	host, err := New(name)
	require.NoError(t, err)
	requireTopologyFilepath(t, host, configPath)
	setIndependentMushroomURL(t, host, configPath)
	require.NoError(t, host.SetServiceConfig(extPnPIndependentConfig(
		name, mainEP, mgrEP, mgrPub, mgrSec, moduleURL, handlerExtNames, commandExtNames,
	)))
	host.SetHandshakeInterval(100 * time.Millisecond)
	host.SetHandshakeRequestTimeout(time.Second)
	return host, mainEP
}

// extPnPDialExtension dials an extension endpoint from a handleFunc-style caller.
// When NPAC has registered the facade, CURVE is resolved automatically.
func extPnPDialExtension(t *testing.T, endpoint message.Endpoint, command string) (string, error) {
	t.Helper()
	client, err := protocolClient.NewSyncReplier(endpoint.Id, endpoint.Port)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()
	client.Timeout(pnpClientTimeout)
	client.Attempt(pnpClientAttempt)
	reply, err := client.Request(&message.Request{
		Command:    command,
		Parameters: datatype.New(),
	})
	if err != nil {
		return "", err
	}
	if !reply.IsOK() {
		return "", fmt.Errorf("%s", reply.ErrorMessage())
	}
	return reply.ReplyParameters().StringValue("message")
}

func extPnPRequireMessage(t *testing.T, endpoint message.Endpoint, command, expect string) {
	t.Helper()
	msg, err := extPnPDialExtension(t, endpoint, command)
	require.NoError(t, err)
	require.Equal(t, expect, msg)
}

func extPnPRequireOutsideDenied(t *testing.T, ext *Extension, endpoint message.Endpoint, publicKey, command string) {
	t.Helper()
	_ = ext

	// Client knows the extension CURVE public key but is not the host caller
	// (fresh keypair, no HMAC whitelist). Must not succeed.
	_, callerSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	client := pnpProxyClient(t, endpoint, pnpClientTimeout)
	t.Cleanup(func() { _ = client.Close() })
	client.Allow(publicKey)
	client.Secure(callerSec)

	reply, err := pnpRequest(t, client, command)
	if err != nil {
		lower := strings.ToLower(err.Error())
		require.True(t,
			strings.Contains(lower, "access-denied") || strings.Contains(lower, "no-curve-key"),
			"expected access-denied or no-curve-key, got: %v", err)
		t.Logf("OK: outside %s denied: %v", command, err)
		return
	}
	require.False(t, reply.IsOK())
	lower := strings.ToLower(reply.ErrorMessage())
	require.True(t,
		strings.Contains(lower, "access-denied") || strings.Contains(lower, "whitelist") || strings.Contains(lower, "no-curve-key"),
		"expected access-denied/whitelist/no-curve-key, got: %s", reply.ErrorMessage())
	t.Logf("OK: outside %s denied: %s", command, reply.ErrorMessage())
}

func extPnPMainPublicKey(t *testing.T, endpoint message.Endpoint) string {
	t.Helper()
	controlEndpoint := protocolHandler.NewInternalControlEndpoint(endpoint)
	control, err := protocolClient.NewControl(controlEndpoint.Id, controlEndpoint.Port)
	require.NoError(t, err)
	t.Cleanup(func() { _ = control.Close() })
	control.Timeout(2 * time.Second)
	control.Attempt(1)
	pub, err := control.RequireSecure()
	require.NoError(t, err)
	require.NotEmpty(t, pub)
	return pub
}

// extPnPCallExtFromHandleFunc returns a host route that dials the extension and
// returns the extension's message (proves extension availability via NPAC).
func extPnPCallExtFromHandleFunc(extEndpoint message.Endpoint, extCommand, prefix string) func(message.RequestInterface) message.ReplyInterface {
	return func(req message.RequestInterface) message.ReplyInterface {
		client, err := protocolClient.NewSyncReplier(extEndpoint.Id, extEndpoint.Port)
		if err != nil {
			return req.Fail(fmt.Sprintf("dial extension: %v", err))
		}
		defer func() { _ = client.Close() }()
		client.Timeout(pnpClientTimeout)
		client.Attempt(pnpClientAttempt)
		reply, err := client.Request(&message.Request{
			Command:    extCommand,
			Parameters: datatype.New(),
		})
		if err != nil {
			return req.Fail(fmt.Sprintf("extension request: %v", err))
		}
		if !reply.IsOK() {
			return req.Fail(reply.ErrorMessage())
		}
		msg, err := reply.ReplyParameters().StringValue("message")
		if err != nil {
			return req.Fail(err.Error())
		}
		if prefix == "" {
			return req.Ok(datatype.New().Set("message", msg))
		}
		return req.Ok(datatype.New().Set("message", prefix+msg))
	}
}
