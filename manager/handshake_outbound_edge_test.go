package manager

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/topology/config"
)

func evalOutboundEdges(t *testing.T, m *NodeHandshake, contextURL, callerURL mushroom.TopologyURL, edges map[string]EdgeConnectionMsg) ServiceStatusMsg {
	t.Helper()
	depStatus, err := datatype.NewFromInterface(ServiceStatusMsg{OutboundEdges: edges})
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

func TestEvaluateOutboundEdges(t *testing.T) {
	root := testManagerURL(t, "root")
	source := testOutboundRouteURL(t, "dep", "send")
	target := testOutboundRouteURL(t, "upstream", "ping")
	targetManager := target.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
	route := source.String()

	t.Run("unknown edge is not found", func(t *testing.T) {
		m := &NodeHandshake{}
		status := evalOutboundEdges(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_ROUTE_UNSET, DepURL: target.String()},
		})
		if got := status.OutboundEdges[route].Status; got != STATUS_ROUTE_NOT_FOUND {
			t.Fatalf("status = %s, want %s", got, STATUS_ROUTE_NOT_FOUND)
		}
	})

	t.Run("known target without an inbound is unset", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					targetManager.String(): &ServiceStatus{
						managerCon: &ManagerConnection{status: NewConnectionStatus(STATUS_MANAGER_WAITING)},
					},
				},
			},
		}
		status := evalOutboundEdges(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_ROUTE_UNSET, DepURL: target.String()},
		})
		if got := status.OutboundEdges[route].Status; got != STATUS_ROUTE_UNSET {
			t.Fatalf("status = %s, want %s", got, STATUS_ROUTE_UNSET)
		}
	})

	t.Run("recorded unset inbound is returned", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					targetManager.String(): &ServiceStatus{
						inbounds: map[string]*InboundConnection{
							target.String(): {status: NewConnectionStatus(STATUS_ROUTE_UNSET), depURL: source},
						},
					},
				},
			},
		}
		status := evalOutboundEdges(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_ROUTE_UNSET, DepURL: target.String()},
		})
		if got := status.OutboundEdges[route].Status; got != STATUS_ROUTE_UNSET {
			t.Fatalf("status = %s, want %s", got, STATUS_ROUTE_UNSET)
		}
	})

	t.Run("secured inbound restores a crashed root", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					targetManager.String(): &ServiceStatus{
						inbounds: map[string]*InboundConnection{
							target.String(): {
								status:    NewConnectionStatus(STATUS_ROUTE_SECURED),
								cacheHash: "computed",
								depURL:    source,
							},
						},
					},
				},
			},
		}
		status := evalOutboundEdges(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_ROUTE_UNSET, DepURL: target.String()},
		})
		got := status.OutboundEdges[route]
		if got.Status != STATUS_ROUTE_SECURED || got.CacheHash != "computed" {
			t.Fatalf("status = %s hash = %s, want secured and computed", got.Status, got.CacheHash)
		}
	})

	t.Run("secured hashes match and tick", func(t *testing.T) {
		inbound := &InboundConnection{
			status:    NewConnectionStatus(STATUS_ROUTE_SECURED),
			cacheHash: "computed",
			depURL:    source,
		}
		inbound.status.tick = time.Now().Add(-time.Hour)
		before := inbound.status.tick
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					targetManager.String(): &ServiceStatus{
						inbounds: map[string]*InboundConnection{target.String(): inbound},
					},
				},
			},
		}
		status := evalOutboundEdges(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_ROUTE_SECURED, DepURL: target.String(), CacheHash: "computed"},
		})
		got := status.OutboundEdges[route]
		if got.Status != STATUS_ROUTE_SECURED || got.CacheHash != "computed" {
			t.Fatalf("status = %s hash = %s, want secured and computed", got.Status, got.CacheHash)
		}
		if !inbound.status.tick.After(before) {
			t.Fatal("secured inbound was not ticked")
		}
	})

	t.Run("secured hashes mismatch", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					targetManager.String(): &ServiceStatus{
						inbounds: map[string]*InboundConnection{
							target.String(): {
								status:    NewConnectionStatus(STATUS_ROUTE_SECURED),
								cacheHash: "computed",
								depURL:    source,
							},
						},
					},
				},
			},
		}
		status := evalOutboundEdges(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_ROUTE_SECURED, DepURL: target.String(), CacheHash: "other"},
		})
		if got := status.OutboundEdges[route].Status; got != STATUS_ROUTE_MISMATCH {
			t.Fatalf("status = %s, want %s", got, STATUS_ROUTE_MISMATCH)
		}
	})
}

func TestTickOutboundWhenCallerIsNotContext(t *testing.T) {
	contextURL := testManagerURL(t, "root")
	caller := testManagerURL(t, "dep")
	target := testOutboundRouteURL(t, "upstream", "ping")
	route := testOutboundRouteURL(t, "dep", "send").String()
	callerKey := caller.As(mushroom.HANDLER).String()

	t.Run("missing inbound is not found", func(t *testing.T) {
		m := &NodeHandshake{}
		status := evalOutbounds(t, m, contextURL, caller, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_ROUTE_WAITING, DepURL: target.String()},
		})
		if got := status.Outbounds[route].Status; got != STATUS_ROUTE_NOT_FOUND {
			t.Fatalf("status = %s, want %s", got, STATUS_ROUTE_NOT_FOUND)
		}
	})

	t.Run("unsecured inbound is a mismatch", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				contextURL.String(): {
					callerKey: &ServiceStatus{
						inbounds: map[string]*InboundConnection{
							target.String(): {status: NewConnectionStatus(STATUS_ROUTE_UNSET)},
						},
					},
				},
			},
		}
		status := evalOutbounds(t, m, contextURL, caller, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_ROUTE_UNSET, DepURL: target.String()},
		})
		if got := status.Outbounds[route].Status; got != STATUS_ROUTE_MISMATCH {
			t.Fatalf("status = %s, want %s", got, STATUS_ROUTE_MISMATCH)
		}
	})

	t.Run("secured inbound is ticked", func(t *testing.T) {
		inbound := &InboundConnection{
			status:    NewConnectionStatus(STATUS_ROUTE_SECURED),
			cacheHash: "computed",
		}
		inbound.status.tick = time.Now().Add(-time.Hour)
		before := inbound.status.tick
		m := &NodeHandshake{
			topologyContexts: Context{
				contextURL.String(): {
					callerKey: &ServiceStatus{
						inbounds: map[string]*InboundConnection{target.String(): inbound},
					},
				},
			},
		}
		status := evalOutbounds(t, m, contextURL, caller, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_ROUTE_WAITING, DepURL: target.String()},
		})
		got := status.Outbounds[route]
		if got.Status != STATUS_ROUTE_SECURED || got.CacheHash != "computed" {
			t.Fatalf("status = %s hash = %s, want secured and computed", got.Status, got.CacheHash)
		}
		if !inbound.status.tick.After(before) {
			t.Fatal("secured inbound was not ticked")
		}
	})
}

func evalOutbounds(t *testing.T, m *NodeHandshake, contextURL, callerURL mushroom.TopologyURL, outbounds map[string]EdgeConnectionMsg) ServiceStatusMsg {
	t.Helper()
	depStatus, err := datatype.NewFromInterface(ServiceStatusMsg{Outbounds: outbounds})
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

func TestSecureOutboundEdgesFollowEvaluation(t *testing.T) {
	source := testOutboundRouteURL(t, "dep", "send")
	sibling := testOutboundRouteURL(t, "dep", "other")
	foreign := testOutboundRouteURL(t, "foreign", "send")
	target := testOutboundRouteURL(t, "upstream", "ping")

	t.Run("unset becomes waiting and a secured edge is skipped", func(t *testing.T) {
		waiting := &OutboundConnection{depURL: target, status: NewConnectionStatus(STATUS_ROUTE_UNSET)}
		secured := &OutboundConnection{depURL: target, status: NewConnectionStatus(STATUS_ROUTE_SECURED), cacheHash: "computed"}
		secured.status.tick = time.Now().Add(-time.Hour)
		before := secured.status.tick
		foreignEdge := &OutboundConnection{depURL: target, status: NewConnectionStatus(STATUS_ROUTE_UNSET)}
		m := &NodeHandshake{}
		m.secureOutboundCons("ctx", &ServiceStatus{
			managerCon: &ManagerConnection{status: NewConnectionStatus(STATUS_MANAGER_SECURED)},
			outboundCons: map[string]*OutboundConnection{
				source.String(): {depURL: target, status: NewConnectionStatus(STATUS_MANAGER_SECURED)},
			},
			outboundEdges: map[string]*OutboundConnection{
				sibling.String(): waiting,
				source.String():  secured,
				foreign.String(): foreignEdge,
			},
		}, map[string]EdgeConnectionMsg{
			source.String(): {Status: STATUS_MANAGER_SECURED},
		}, map[string]EdgeConnectionMsg{
			sibling.String(): {Status: STATUS_ROUTE_UNSET, DepURL: target.String()},
			source.String():  {Status: STATUS_ROUTE_SECURED, DepURL: target.String(), CacheHash: "computed"},
			foreign.String(): {Status: STATUS_ROUTE_UNSET, DepURL: target.String()},
		})
		if waiting.status.Get() != STATUS_ROUTE_WAITING {
			t.Fatalf("unset edge status = %s, want %s", waiting.status.Get(), STATUS_ROUTE_WAITING)
		}
		if secured.status.Get() != STATUS_ROUTE_SECURED || !secured.status.tick.After(before) {
			t.Fatalf("secured edge status = %s tick moved = %v", secured.status.Get(), secured.status.tick.After(before))
		}
		if foreignEdge.status.Get() != STATUS_ROUTE_UNSET {
			t.Fatalf("foreign edge status = %s, want %s", foreignEdge.status.Get(), STATUS_ROUTE_UNSET)
		}
	})

	t.Run("not found is kept for a later secure call", func(t *testing.T) {
		edge := &OutboundConnection{depURL: target, status: NewConnectionStatus(STATUS_ROUTE_UNSET)}
		m := &NodeHandshake{}
		m.secureOutboundCons("ctx", &ServiceStatus{
			managerCon: &ManagerConnection{status: NewConnectionStatus(STATUS_MANAGER_SECURED)},
			outboundCons: map[string]*OutboundConnection{
				source.String(): {depURL: target, status: NewConnectionStatus(STATUS_MANAGER_SECURED)},
			},
			outboundEdges: map[string]*OutboundConnection{source.String(): edge},
		}, map[string]EdgeConnectionMsg{
			source.String(): {Status: STATUS_MANAGER_SECURED},
		}, map[string]EdgeConnectionMsg{
			source.String(): {Status: STATUS_ROUTE_NOT_FOUND, DepURL: target.String()},
		})
		if edge.status.Get() != STATUS_ROUTE_NOT_FOUND {
			t.Fatalf("status = %s, want %s", edge.status.Get(), STATUS_ROUTE_NOT_FOUND)
		}
	})

	t.Run("edge waits until its connection is known", func(t *testing.T) {
		edge := &OutboundConnection{depURL: target, status: NewConnectionStatus(STATUS_ROUTE_UNSET)}
		m := &NodeHandshake{}
		m.secureOutboundCons("ctx", &ServiceStatus{
			managerCon: &ManagerConnection{status: NewConnectionStatus(STATUS_MANAGER_SECURED)},
			outboundCons: map[string]*OutboundConnection{
				source.String(): {depURL: target, status: NewConnectionStatus(STATUS_MANAGER_UNSET)},
			},
			outboundEdges: map[string]*OutboundConnection{source.String(): edge},
		}, map[string]EdgeConnectionMsg{
			source.String(): {Status: STATUS_MANAGER_NOT_FOUND},
		}, map[string]EdgeConnectionMsg{
			source.String(): {Status: STATUS_ROUTE_NOT_FOUND, DepURL: target.String()},
		})
		if edge.status.Get() != STATUS_ROUTE_UNSET {
			t.Fatalf("status = %s, want %s", edge.status.Get(), STATUS_ROUTE_UNSET)
		}
	})

	t.Run("secured evaluation restores the root edge", func(t *testing.T) {
		edge := &OutboundConnection{depURL: target, status: NewConnectionStatus(STATUS_ROUTE_UNSET)}
		m := &NodeHandshake{}
		m.secureOutboundCons("ctx", &ServiceStatus{
			managerCon: &ManagerConnection{status: NewConnectionStatus(STATUS_MANAGER_SECURED)},
			outboundCons: map[string]*OutboundConnection{
				source.String(): {depURL: target, status: NewConnectionStatus(STATUS_MANAGER_SECURED)},
			},
			outboundEdges: map[string]*OutboundConnection{source.String(): edge},
		}, map[string]EdgeConnectionMsg{
			source.String(): {Status: STATUS_MANAGER_SECURED},
		}, map[string]EdgeConnectionMsg{
			source.String(): {Status: STATUS_ROUTE_SECURED, DepURL: target.String(), CacheHash: "computed"},
		})
		if edge.status.Get() != STATUS_ROUTE_SECURED || edge.cacheHash != "computed" {
			t.Fatalf("status = %s hash = %s, want secured and computed", edge.status.Get(), edge.cacheHash)
		}
	})
}

func TestOnSecureOutboundEdgeInvertsToInbound(t *testing.T) {
	root := testManagerURL(t, "root")
	source := testOutboundRouteURL(t, "dep", "send")
	target := testOutboundRouteURL(t, "upstream", "ping")
	targetManager := target.As(mushroom.SERVICE).New(config.ServiceManagerCategory)

	m := &NodeHandshake{}
	req := &message.Request{
		Command: SecureOutboundCon,
		Parameters: datatype.New().
			Set("context-url", root.String()).
			Set("service-url", root.String()).
			Set("outbounds", datatype.New().Set(source.String(), datatype.New().
				Set("source-url", source.String()).
				Set("target-url", target.String()))),
	}
	reply := m.onSecureOutboundCon(req)
	if !reply.IsOK() {
		t.Fatalf("onSecureOutboundCon: %s", reply.ErrorMessage())
	}

	dep := m.topologyContexts[root.String()][targetManager.String()]
	if dep == nil || dep.inbounds == nil {
		t.Fatal("outbound target inbound was not stored")
	}
	inbound := dep.inbounds[target.String()]
	if inbound == nil {
		t.Fatal("inbound missing for target route")
	}
	if inbound.status.Get() != STATUS_ROUTE_UNSET {
		t.Fatalf("inbound status = %s, want %s", inbound.status.Get(), STATUS_ROUTE_UNSET)
	}
	if inbound.depURL.String() != source.String() {
		t.Fatalf("inbound dep = %s, want %s", inbound.depURL.String(), source.String())
	}

	status := evalOutboundEdges(t, m, root, root, map[string]EdgeConnectionMsg{
		source.String(): {Status: STATUS_ROUTE_UNSET, DepURL: target.String()},
	})
	if got := status.OutboundEdges[source.String()].Status; got != STATUS_ROUTE_UNSET {
		t.Fatalf("evaluated status = %s, want %s", got, STATUS_ROUTE_UNSET)
	}
}

func TestAcceptOutboundEdgesSetsUnset(t *testing.T) {
	target := testOutboundRouteURL(t, "upstream", "ping")
	acceptedEdge := &OutboundConnection{depURL: target, status: NewConnectionStatus(STATUS_ROUTE_NOT_FOUND)}
	missedEdge := &OutboundConnection{depURL: target, status: NewConnectionStatus(STATUS_ROUTE_NOT_FOUND)}
	acceptOutboundEdges(map[string]*OutboundConnection{
		"accepted": acceptedEdge,
		"missed":   missedEdge,
	}, map[string]string{"accepted": STATUS_ROUTE_UNSET})
	if acceptedEdge.status.Get() != STATUS_ROUTE_UNSET {
		t.Fatalf("accepted status = %s, want %s", acceptedEdge.status.Get(), STATUS_ROUTE_UNSET)
	}
	if missedEdge.status.Get() != STATUS_ROUTE_NOT_FOUND {
		t.Fatalf("missed status = %s, want %s", missedEdge.status.Get(), STATUS_ROUTE_NOT_FOUND)
	}
}

func TestOutboundEdgeMessageIncludesHashWhenSecured(t *testing.T) {
	target := testOutboundRouteURL(t, "upstream", "ping")
	msg := (&ServiceStatus{
		outboundEdges: map[string]*OutboundConnection{
			"route": {
				status:    NewConnectionStatus(STATUS_ROUTE_SECURED),
				cacheHash: "computed",
				depURL:    target,
			},
		},
	}).toMsg()
	got := msg.OutboundEdges["route"]
	if got.Status != STATUS_ROUTE_SECURED || got.CacheHash != "computed" || got.DepURL != target.String() {
		t.Fatalf("edge = %+v", got)
	}
}
