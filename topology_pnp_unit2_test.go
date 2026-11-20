package service

/*
PnP topology unit 2 — independent and proxy in separate processes, one ara command dependency.

Purpose: each process has its own topology handler. The command dep is a pkg:ara/noPerf#manager link that names the proxy's manager endpoint.

step_1_separate_process: the proxy's ara substrate reads the proxy from its own topology. The independent handshake secures the route, and forward through the proxy returns hello world.

Run:
go test -count=1 -run TestPnPTopologyUnit1ManagerSubstrateSeparateProcess -v ./...
*/

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	ahmetsonMushroom "github.com/ahmetson/mushroom"
	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/client"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/mushroom"
	"github.com/stretchr/testify/require"
)

const (
	pnpAraProcRoleEnv     = "PNP_ARA_PROC_ROLE"
	pnpAraProcDirEnv      = "PNP_ARA_PROC_DIR"
	pnpAraProcIndependent = "independent"
	pnpAraProcProxy       = "proxy"
)

// pnpAraProcSpec is the shared fixture for the two-process ara test.
// The parent writes it. Each child reads it and starts only its own service.
type pnpAraProcSpec struct {
	ServiceName          string           `json:"service-name"`
	ProxyName            string           `json:"proxy-name"`
	MainEndpoint         message.Endpoint `json:"main-endpoint"`
	ManagerEndpoint      message.Endpoint `json:"manager-endpoint"`
	ProxyEndpoint        message.Endpoint `json:"proxy-endpoint"`
	ProxyManagerEndpoint message.Endpoint `json:"proxy-manager-endpoint"`
	ProxyPub             string           `json:"proxy-pub"`
	ProxySec             string           `json:"proxy-sec"`
	IndMgrPub            string           `json:"ind-mgr-pub"`
	IndMgrSec            string           `json:"ind-mgr-sec"`
	AraLink              string           `json:"ara-link"`
	ModuleURL            string           `json:"module-url"`
	IndPath              string           `json:"ind-path"`
	ProxyPath            string           `json:"proxy-path"`
}

// Independent and proxy run in separate processes, so each owns a topology handler.
// The independent handshake sends SecureOutbounds to the proxy with an ara link
// that names the proxy. The proxy's ownService reads that service from the proxy's
// topology, and the handshake secures the route.
func TestPnPTopologyUnit2ManagerSubstrateSeparateProcess(t *testing.T) {
	switch os.Getenv(pnpAraProcRoleEnv) {
	case pnpAraProcIndependent:
		runPnPAraIndependentProcess(t)
		return
	case pnpAraProcProxy:
		runPnPAraProxyProcess(t)
		return
	}

	t.Log("=== PnP topology unit 1: proxy reads its own service through the ara link ===")

	closeTopologyHandler(t)
	requireIsolatedTopologyHandler(t)

	serviceName := testEndpointID(t, "pnp-topo-ara-proc-ind")
	proxyName := testEndpointID(t, "pnp-topo-ara-proc-proxy")
	mainEndpoint := protocolEndpoint(t, "pnp-topo-ara-proc-main", "tcp")
	managerEndpoint := protocolEndpoint(t, "pnp-topo-ara-proc-manager", "tcp")
	proxyEndpoint := protocolEndpoint(t, "pnp-topo-ara-proc-proxy-main", "tcp")
	proxyManagerEndpoint := protocolEndpoint(t, "pnp-topo-ara-proc-proxy-manager", "tcp")

	proxyPub, proxySec, err := message.GenerateCurveKey()
	require.NoError(t, err)
	indMgrPub, indMgrSec, err := message.GenerateCurveKey()
	require.NoError(t, err)

	dir := t.TempDir()
	spec := pnpAraProcSpec{
		ServiceName:          serviceName,
		ProxyName:            proxyName,
		MainEndpoint:         mainEndpoint,
		ManagerEndpoint:      managerEndpoint,
		ProxyEndpoint:        proxyEndpoint,
		ProxyManagerEndpoint: proxyManagerEndpoint,
		ProxyPub:             proxyPub,
		ProxySec:             proxySec,
		IndMgrPub:            indMgrPub,
		IndMgrSec:            indMgrSec,
		AraLink: fmt.Sprintf(
			"pkg:ara/noPerf#manager?var=services[name:%s]&endpoint.id=%s&endpoint.port=%d&public-key=%s",
			proxyName, url.QueryEscape(proxyManagerEndpoint.Id), proxyManagerEndpoint.Port, url.QueryEscape(proxyPub),
		),
		ModuleURL: lifecycleHostModuleURL(t),
		IndPath:   filepath.Join(dir, "ind", "noPerfection.json"),
		ProxyPath: filepath.Join(dir, "proxy", "noPerfection.json"),
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(spec.IndPath), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(spec.ProxyPath), 0o755))
	writePnPAraProcSpec(t, dir, spec)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	independentCmd := startPnPAraProc(ctx, t, dir, pnpAraProcIndependent)
	proxyCmd := startPnPAraProc(ctx, t, dir, pnpAraProcProxy)
	t.Cleanup(func() {
		stopPnPAraProc(proxyCmd)
		stopPnPAraProc(independentCmd)
	})

	// The independent reads the proxy through the ara link, then calls hello-world.
	done := make(chan error, 1)
	go func() { done <- independentCmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("independent: %v\n%s\n\nproxy output:\n%s", err, independentCmd.out.String(), proxyCmd.out.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("independent did not finish hello-world\n%s\n\nproxy output:\n%s", independentCmd.out.String(), proxyCmd.out.String())
	}
}

func startPnPAraProc(ctx context.Context, t *testing.T, dir, role string) *pnpAraProcCmd {
	t.Helper()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run", "^TestPnPTopologyUnit1ManagerSubstrateSeparateProcess$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(),
		pnpAraProcRoleEnv+"="+role,
		pnpAraProcDirEnv+"="+dir,
	)
	wrapped := &pnpAraProcCmd{Cmd: cmd}
	cmd.Stdout = &wrapped.out
	cmd.Stderr = &wrapped.out
	require.NoError(t, cmd.Start())
	return wrapped
}

type pnpAraProcCmd struct {
	*exec.Cmd
	out lockedBuffer
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func stopPnPAraProc(cmd *pnpAraProcCmd) {
	if cmd == nil || cmd.Process == nil || cmd.ProcessState != nil {
		return
	}
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
}

func writePnPAraProcSpec(t *testing.T, dir string, spec pnpAraProcSpec) {
	t.Helper()
	data, err := json.MarshalIndent(spec, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "spec.json"), append(data, '\n'), 0o600))
}

func readPnPAraProcSpec(t *testing.T) (string, pnpAraProcSpec) {
	t.Helper()
	dir := os.Getenv(pnpAraProcDirEnv)
	require.NotEmpty(t, dir)
	data, err := os.ReadFile(filepath.Join(dir, "spec.json"))
	require.NoError(t, err)
	var spec pnpAraProcSpec
	require.NoError(t, json.Unmarshal(data, &spec))
	return dir, spec
}

func runPnPAraIndependentProcess(t *testing.T) {
	closeTopologyHandler(t)
	requireIsolatedTopologyHandler(t)

	_, spec := readPnPAraProcSpec(t)
	independent, err := New(spec.ServiceName)
	require.NoError(t, err)
	requireTopologyFilepath(t, independent, spec.IndPath)
	require.NoError(t, independent.SetServiceConfig(Config{
		Type:      IndependentType,
		Name:      spec.ServiceName,
		ModuleUrl: spec.ModuleURL,
		Parameters: NewKeyValue().
			Set(manager.ManagerPublicKeyParam, spec.IndMgrPub).
			Set(ManagerSecretKeyParameter, spec.IndMgrSec),
		Handlers: []Handler{
			IndependentHandler{
				Type:     SyncReplierType,
				Category: DefaultHandlerCategory,
				Endpoint: spec.MainEndpoint,
				CommandDeps: []Dependency{{
					Name:    "hello-world",
					Proxies: []string{spec.AraLink},
				}},
			},
			IndependentHandler{
				Type:     SyncReplierType,
				Category: ServiceManagerCategory,
				Endpoint: spec.ManagerEndpoint,
			},
		},
	}))
	require.NoError(t, independent.Route("hello-world", lifecycleHelloHandler, DefaultHandlerCategory))
	independent.SetHandshakeInterval(100 * time.Millisecond)
	independent.SetHandshakeRequestTimeout(time.Second)
	t.Cleanup(func() { _ = independent.Stop() })

	// Start returns once the independent is up. Its background handshake finds the
	// proxy on its own, whenever the proxy process comes up.
	require.NoError(t, independent.Start())

	deadline := time.Now().Add(12 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		last = pnpAraReadProxyAndHello(independent, spec)
		if last == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	require.NoError(t, last)
}

// pnpAraReadProxyAndHello reads the proxy through the ara substrate, then calls
// the proxy's forward route. That handler sends the request to the independent
// over the route the handshake secured.
func pnpAraReadProxyAndHello(independent *Independent, spec pnpAraProcSpec) error {
	substrate, err := independent.manager.GetSubstrate()
	if err != nil {
		return fmt.Errorf("manager.GetSubstrate: %w", err)
	}
	var soil ahmetsonMushroom.Soil
	if err := soil.AddSubstrate(substrate); err != nil {
		return fmt.Errorf("soil.AddSubstrate: %w", err)
	}
	link, err := soil.Hypha(spec.AraLink)
	if err != nil {
		return fmt.Errorf("soil.Hypha: %w", err)
	}
	colony, err := soil.Germinate(link, substrate)
	if err != nil {
		return fmt.Errorf("soil.Germinate: %w", err)
	}
	value, err := colony.Fruit("*" + spec.AraLink)
	if err != nil {
		return fmt.Errorf("colony.Fruit: %w", err)
	}
	fetched, ok := value.(Config)
	if !ok {
		return fmt.Errorf("fruit returned %T", value)
	}
	if fetched.Name != spec.ProxyName || fetched.Type != ProxyType {
		return fmt.Errorf("fruit service %q type %q", fetched.Name, fetched.Type)
	}

	hello, err := client.NewSyncReplier(spec.ProxyEndpoint.Id, spec.ProxyEndpoint.Port)
	if err != nil {
		return fmt.Errorf("client.NewSyncReplier: %w", err)
	}
	defer func() { _ = hello.Close() }()
	hello.Timeout(time.Second)
	hello.Attempt(1)
	reply, err := hello.Request(&message.Request{
		Command:    pnpCmdForward,
		Parameters: datatype.New(),
	})
	if err != nil {
		return fmt.Errorf("forward: %w", err)
	}
	if !reply.IsOK() {
		return fmt.Errorf("forward: %s", reply.ErrorMessage())
	}
	messageText, err := reply.ReplyParameters().StringValue("message")
	if err != nil {
		return fmt.Errorf("forward message: %w", err)
	}
	if messageText != "hello world" {
		return fmt.Errorf("forward message %q", messageText)
	}
	return nil
}

func runPnPAraProxyProcess(t *testing.T) {
	closeTopologyHandler(t)
	requireIsolatedTopologyHandler(t)

	_, spec := readPnPAraProcSpec(t)
	proxy, err := NewProxy(spec.ProxyName)
	require.NoError(t, err)
	requireTopologyFilepath(t, proxy, spec.ProxyPath)
	proxyCfg := newProxyConfig(spec.ProxyName, spec.ProxyEndpoint, spec.ProxyManagerEndpoint, spec.ProxyPub, spec.ProxySec, spec.ModuleURL)
	callerService, err := mushroom.Parse("*pkg:$?var=services[name:" + spec.ServiceName + "]")
	require.NoError(t, err)
	callerLink := callerService.New(ServiceManagerCategory)
	mushroom.AddAllowedPublicKey(&proxyCfg, callerLink, callerService.ResourcePublicKey())
	if allowed, ok := proxyCfg.Parameters["allowed"].(map[string]any); ok {
		if managerAllowed, ok := allowed[ServiceManagerCategory].(map[string]any); ok {
			managerAllowed[callerLink.String()] = spec.IndMgrPub
		}
	}
	for i, handler := range proxyCfg.Handlers {
		proxyHandler, ok := handler.AsProxyHandler()
		if !ok {
			continue
		}
		if proxyHandler.Outbounds == nil {
			proxyHandler.Outbounds = map[string][]string{}
		}
		proxyCfg.Handlers[i] = proxyHandler
	}
	require.NoError(t, proxy.SetServiceConfig(proxyCfg))
	require.NoError(t, proxy.Route(pnpCmdForward, pnpHelloProxyHandler, DefaultHandlerCategory))
	proxy.SetHandshakeInterval(5 * time.Minute)
	proxy.SetHandshakeRequestTimeout(time.Second)
	t.Cleanup(func() { _ = proxy.Stop() })

	require.NoError(t, proxy.Start())
	select {}
}
