package service

/*
PnP ext unit 3 — Independent command dep hello with Extensions: [ext1, ext2].

Both extensions are a list of available services (not a proxy chain). Independent
hello handleFunc can dial either; both succeed.

Run:
  go test -count=1 -run TestPnPExtUnit3 -v .
*/

import (
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/message"
	"github.com/stretchr/testify/require"
)

func TestPnPExtUnit3TwoCommandDepExtensions(t *testing.T) {
	t.Log("=== PnP ext unit 3: command dep hello → [ext1, ext2] ===")
	closeTopologyHandler(t)
	t.Cleanup(func() { closeTopologyHandler(t) })

	configPath := testConfigPath(t)
	moduleURL := lifecycleHostModuleURL(t)
	ext1Name := testEndpointID(t, "ext3-e1")
	ext2Name := testEndpointID(t, "ext3-e2")
	hostName := testEndpointID(t, "ext3-host")

	ext1, ext1EP, _, _ := extPnPNewExtension(t, ext1Name, configPath, moduleURL, map[string]string{
		pnpCmdHello: "from-ext1",
	})
	ext2, ext2EP, _, _ := extPnPNewExtension(t, ext2Name, configPath, moduleURL, map[string]string{
		pnpCmdHello: "from-ext2",
	})
	host, hostEP := extPnPNewIndependent(t, hostName, configPath, moduleURL, nil, map[string][]string{
		pnpCmdHello: {ext1Name, ext2Name},
	})

	require.NoError(t, host.Route(pnpCmdHello, func(req message.RequestInterface) message.ReplyInterface {
		msg1, err1 := dialExt(ext1EP, pnpCmdHello)
		if err1 != nil {
			return req.Fail("ext1: " + err1.Error())
		}
		msg2, err2 := dialExt(ext2EP, pnpCmdHello)
		if err2 != nil {
			return req.Fail("ext2: " + err2.Error())
		}
		return req.Ok(datatype.New().Set("message", msg1+"+"+msg2))
	}, DefaultHandlerCategory))

	t.Cleanup(func() {
		_ = host.Stop()
		_ = ext1.Stop()
		_ = ext2.Stop()
	})

	require.NoError(t, ext1.Start())
	require.NoError(t, ext2.Start())
	require.NoError(t, host.Start())
	time.Sleep(extPnPHandshakeSettle)

	// List semantics: both extensions available from the independent.
	pnpUnit11RequireMessage(t, hostEP, pnpCmdHello, "from-ext1+from-ext2")
}
