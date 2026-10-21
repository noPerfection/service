package manager

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/topology"
	"github.com/noPerfection/topology/config"
)

func testManagerURL(t *testing.T, name string) mushroom.TopologyURL {
	t.Helper()
	url, err := mushroom.As("*pkg:$?var=services[name:"+name+"]", config.ServiceManagerCategory)
	if err != nil {
		t.Fatalf("mushroom.As(%s): %v", name, err)
	}
	return url
}

func testOutboundRouteURL(t *testing.T, name, command string) mushroom.TopologyURL {
	t.Helper()
	url, err := mushroom.As("*pkg:$?var=services[name:"+name+"]", "main", command)
	if err != nil {
		t.Fatalf("mushroom.As(%s): %v", name, err)
	}
	return url
}

func evalOutboundCons(t *testing.T, m *NodeHandshake, contextURL, callerURL mushroom.TopologyURL, cons map[string]EdgeConnectionMsg) ServiceStatusMsg {
	t.Helper()
	depStatus, err := datatype.NewFromInterface(ServiceStatusMsg{OutboundCons: cons})
	if err != nil {
		t.Fatalf("dep-status: %v", err)
	}
	req := &message.Request{
		Command: EvaluateStatus,
		Parameters: datatype.New().
			Set("context-url", contextURL.String()).
			Set("service-url", callerURL.String()).
			Set("dep-status", depStatus),
	}
	reply := m.onEvaluateStatus(req)
	if !reply.IsOK() {
		t.Fatalf("onEvaluateStatus: %s", reply.ErrorMessage())
	}
	encoded, err := json.Marshal(reply.ReplyParameters()["dep-status"])
	if err != nil {
		t.Fatalf("marshal dep-status: %v", err)
	}
	var status ServiceStatusMsg
	if err := json.Unmarshal(encoded, &status); err != nil {
		t.Fatalf("unmarshal dep-status: %v", err)
	}
	return status
}

func TestEvaluateOutboundConsRoot(t *testing.T) {
	root := testManagerURL(t, "root")
	targetRoute := testOutboundRouteURL(t, "target", "ping")
	targetManager := targetRoute.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
	route := "pkg:$?var=services[name:dep]&category=main&command=send"

	t.Run("missing manager connection", func(t *testing.T) {
		m := &NodeHandshake{}
		status := evalOutboundCons(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_MANAGER_UNSET, DepURL: targetRoute.String()},
		})
		if got := status.OutboundCons[route].Status; got != STATUS_MANAGER_NOT_FOUND {
			t.Fatalf("status = %s, want %s", got, STATUS_MANAGER_NOT_FOUND)
		}
	})

	t.Run("waiting is returned", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					targetManager.String(): &ServiceStatus{
						managerCon: &ManagerConnection{status: NewConnectionStatus(STATUS_MANAGER_WAITING)},
					},
				},
			},
		}
		status := evalOutboundCons(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_MANAGER_UNSET, DepURL: targetRoute.String()},
		})
		if got := status.OutboundCons[route].Status; got != STATUS_MANAGER_WAITING {
			t.Fatalf("status = %s, want %s", got, STATUS_MANAGER_WAITING)
		}
	})

	t.Run("secured restores a crashed root", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					targetManager.String(): &ServiceStatus{
						managerCon: &ManagerConnection{
							status: NewConnectionStatus(STATUS_MANAGER_SECURED),
							hash:   "computed",
						},
					},
				},
			},
		}
		status := evalOutboundCons(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_MANAGER_UNSET, DepURL: targetRoute.String()},
		})
		got := status.OutboundCons[route]
		if got.Status != STATUS_MANAGER_SECURED || got.CacheHash != "computed" {
			t.Fatalf("status = %s hash = %s, want secured and computed", got.Status, got.CacheHash)
		}
	})

	t.Run("secured hashes match", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					targetManager.String(): &ServiceStatus{
						managerCon: &ManagerConnection{
							status: NewConnectionStatus(STATUS_MANAGER_SECURED),
							hash:   "computed",
						},
					},
				},
			},
		}
		status := evalOutboundCons(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_MANAGER_SECURED, DepURL: targetRoute.String(), CacheHash: "computed"},
		})
		got := status.OutboundCons[route]
		if got.Status != STATUS_MANAGER_SECURED || got.CacheHash != "computed" {
			t.Fatalf("status = %s hash = %s, want secured and computed", got.Status, got.CacheHash)
		}
	})

	t.Run("secured hashes mismatch", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					targetManager.String(): &ServiceStatus{
						managerCon: &ManagerConnection{
							status: NewConnectionStatus(STATUS_MANAGER_SECURED),
							hash:   "computed",
						},
					},
				},
			},
		}
		status := evalOutboundCons(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_MANAGER_SECURED, DepURL: targetRoute.String(), CacheHash: "other"},
		})
		if got := status.OutboundCons[route].Status; got != STATUS_MANAGER_MISMATCH {
			t.Fatalf("status = %s, want %s", got, STATUS_MANAGER_MISMATCH)
		}
	})
}

func TestEvaluateOutboundConsCallerIsNotContext(t *testing.T) {
	contextURL := testManagerURL(t, "root")
	callerURL := testManagerURL(t, "caller")
	route := "pkg:$?var=services[name:caller]&category=main&command=send"
	sent := map[string]EdgeConnectionMsg{
		route: {Status: STATUS_MANAGER_WAITING, DepURL: "pkg:$?var=services[name:target]&category=main&command=ping"},
	}

	t.Run("missing clientless manager connection is skipped", func(t *testing.T) {
		m := &NodeHandshake{}
		status := evalOutboundCons(t, m, contextURL, callerURL, sent)
		if got := status.OutboundCons[route].Status; got != STATUS_MANAGER_WAITING {
			t.Fatalf("status = %s, want %s", got, STATUS_MANAGER_WAITING)
		}
	})

	t.Run("manager connection with a client is skipped", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				contextURL.String(): {
					callerURL.As(mushroom.HANDLER).String(): &ServiceStatus{
						managerCon: &ManagerConnection{
							status: NewConnectionStatus(STATUS_MANAGER_UNSET),
							client: &topology.Client{},
						},
					},
				},
			},
		}
		status := evalOutboundCons(t, m, contextURL, callerURL, sent)
		if got := status.OutboundCons[route].Status; got != STATUS_MANAGER_WAITING {
			t.Fatalf("status = %s, want %s", got, STATUS_MANAGER_WAITING)
		}
	})

	t.Run("secured clientless manager connection is ticked", func(t *testing.T) {
		managerCon := &ManagerConnection{status: NewConnectionStatus(STATUS_MANAGER_SECURED)}
		managerCon.status.tick = time.Now().Add(-time.Hour)
		before := managerCon.status.tick
		m := &NodeHandshake{
			topologyContexts: Context{
				contextURL.String(): {
					callerURL.As(mushroom.HANDLER).String(): &ServiceStatus{managerCon: managerCon},
				},
			},
		}
		status := evalOutboundCons(t, m, contextURL, callerURL, sent)
		if got := status.OutboundCons[route].Status; got != STATUS_MANAGER_WAITING {
			t.Fatalf("status = %s, want %s", got, STATUS_MANAGER_WAITING)
		}
		if !managerCon.status.tick.After(before) {
			t.Fatal("secured manager connection was not ticked")
		}
	})

	t.Run("unsecured clientless manager connection is not found", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				contextURL.String(): {
					callerURL.As(mushroom.HANDLER).String(): &ServiceStatus{
						managerCon: &ManagerConnection{status: NewConnectionStatus(STATUS_MANAGER_WAITING)},
					},
				},
			},
		}
		checking := "pkg:$?var=services[name:caller]&category=main&command=other"
		status := evalOutboundCons(t, m, contextURL, callerURL, map[string]EdgeConnectionMsg{
			route:    sent[route],
			checking: {Status: STATUS_MANAGER_CHECKING, DepURL: sent[route].DepURL},
		})
		if got := status.OutboundCons[route].Status; got != STATUS_MANAGER_NOT_FOUND {
			t.Fatalf("status = %s, want %s", got, STATUS_MANAGER_NOT_FOUND)
		}
		if got := status.OutboundCons[checking].Status; got != STATUS_MANAGER_CHECKING {
			t.Fatalf("checking status = %s, want %s", got, STATUS_MANAGER_CHECKING)
		}
	})
}

func TestSecureOutboundsTicksOrSetsOutbound(t *testing.T) {
	t.Run("secured outbound is ticked", func(t *testing.T) {
		outbound := &OutboundConnection{status: NewConnectionStatus(STATUS_ROUTE_SECURED)}
		outbound.status.tick = time.Now().Add(-time.Hour)
		before := outbound.status.tick
		m := &NodeHandshake{}
		m.secureOutbounds("ctx", &ServiceStatus{
			outbounds: map[string]*OutboundConnection{"route": outbound},
		}, map[string]EdgeConnectionMsg{
			"route": {Status: STATUS_ROUTE_SECURED},
		})
		if !outbound.status.tick.After(before) {
			t.Fatal("secured outbound was not ticked")
		}
		if outbound.status.Get() != STATUS_ROUTE_SECURED {
			t.Fatalf("status = %s, want %s", outbound.status.Get(), STATUS_ROUTE_SECURED)
		}
	})

	t.Run("unsecured outbound is set to secured", func(t *testing.T) {
		outbound := &OutboundConnection{status: NewConnectionStatus(STATUS_ROUTE_UNSET)}
		m := &NodeHandshake{}
		m.secureOutbounds("ctx", &ServiceStatus{
			outbounds: map[string]*OutboundConnection{"route": outbound},
		}, map[string]EdgeConnectionMsg{
			"route": {Status: STATUS_ROUTE_SECURED},
		})
		if outbound.status.Get() != STATUS_ROUTE_SECURED {
			t.Fatalf("status = %s, want %s", outbound.status.Get(), STATUS_ROUTE_SECURED)
		}
	})
}

func TestSecureOutboundConsRestoresUnset(t *testing.T) {
	managerCon := &ManagerConnection{status: NewConnectionStatus(STATUS_MANAGER_SECURED)}
	managerCon.status.tick = time.Now().Add(-time.Hour)
	before := managerCon.status.tick
	outboundCon := &OutboundConnection{status: NewConnectionStatus(STATUS_MANAGER_UNSET)}
	m := &NodeHandshake{}
	m.secureOutboundCons("ctx", &ServiceStatus{
		managerCon:   managerCon,
		outboundCons: map[string]*OutboundConnection{"route": outboundCon},
	}, map[string]EdgeConnectionMsg{
		"route": {Status: STATUS_MANAGER_SECURED, CacheHash: "computed"},
	})
	if managerCon.status.tick != before {
		t.Fatal("manager connection was ticked")
	}
	if outboundCon.status.Get() != STATUS_MANAGER_SECURED {
		t.Fatalf("status = %s, want %s", outboundCon.status.Get(), STATUS_MANAGER_SECURED)
	}
	if outboundCon.cacheHash != "computed" {
		t.Fatalf("hash = %s, want computed", outboundCon.cacheHash)
	}
}
