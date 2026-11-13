package service

/*
PnP unit 9 — same chain as unit 8 with a real Extension host (replaces unit 3 host imitator).

Run:
  go test -count=1 -run TestPnPProxyUnit9 -v ./...
*/

import (
	"testing"
)

func TestPnPProxyUnit9FrontProxyChainRealExtension(t *testing.T) {
	runPnPChainRealHostTest(t, "=== PnP unit 9: front proxy chain, real Extension host ===", pnpChainBuildExtensionHost)
}
