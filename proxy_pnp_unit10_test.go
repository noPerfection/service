package service

/*
PnP unit 10 — same chain as unit 8 with a real Proxy host (replaces unit 3 host imitator).

Run:
  go test -count=1 -run TestPnPProxyUnit10 -v ./...
*/

import (
	"testing"
)

func TestPnPProxyUnit10FrontProxyChainRealProxyHost(t *testing.T) {
	runPnPChainRealHostTest(t, "=== PnP unit 10: front proxy chain, real Proxy host ===", pnpChainBuildProxyHost)
}
