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

func evalInboundEdges(t *testing.T, m *NodeHandshake, contextURL, callerURL mushroom.TopologyURL, edges map[string]EdgeConnectionMsg) ServiceStatusMsg {
	t.Helper()
	depStatus, err := datatype.NewFromInterface(ServiceStatusMsg{InboundEdges: edges})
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

func TestEvaluateInboundEdges(t *testing.T) {
	root := testManagerURL(t, "root")
	source := testOutboundRouteURL(t, "upstream", "recv")
	target := testOutboundRouteURL(t, "downstream", "send")
	targetManager := target.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
	route := source.String()

	t.Run("unknown edge is not found", func(t *testing.T) {
		m := &NodeHandshake{}
		status := evalInboundEdges(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_ROUTE_UNSET, DepURL: target.String()},
		})
		if got := status.InboundEdges[route].Status; got != STATUS_ROUTE_NOT_FOUND {
			t.Fatalf("status = %s, want %s", got, STATUS_ROUTE_NOT_FOUND)
		}
	})

	t.Run("known target without an outbound is unset", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					targetManager.String(): &ServiceStatus{
						managerCon: &ManagerConnection{status: NewConnectionStatus(STATUS_MANAGER_WAITING)},
					},
				},
			},
		}
		status := evalInboundEdges(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_ROUTE_UNSET, DepURL: target.String()},
		})
		if got := status.InboundEdges[route].Status; got != STATUS_ROUTE_UNSET {
			t.Fatalf("status = %s, want %s", got, STATUS_ROUTE_UNSET)
		}
	})

	t.Run("secured outbound restores a crashed root", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					targetManager.String(): &ServiceStatus{
						outbounds: map[string]*OutboundConnection{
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
		status := evalInboundEdges(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_ROUTE_UNSET, DepURL: target.String()},
		})
		got := status.InboundEdges[route]
		if got.Status != STATUS_ROUTE_SECURED || got.CacheHash != "computed" {
			t.Fatalf("status = %s hash = %s, want secured and computed", got.Status, got.CacheHash)
		}
	})

	t.Run("secured hashes match and tick", func(t *testing.T) {
		outbound := &OutboundConnection{
			status:    NewConnectionStatus(STATUS_ROUTE_SECURED),
			cacheHash: "computed",
			depURL:    source,
		}
		outbound.status.tick = time.Now().Add(-time.Hour)
		before := outbound.status.tick
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					targetManager.String(): &ServiceStatus{
						outbounds: map[string]*OutboundConnection{target.String(): outbound},
					},
				},
			},
		}
		status := evalInboundEdges(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_ROUTE_SECURED, DepURL: target.String(), CacheHash: "computed"},
		})
		got := status.InboundEdges[route]
		if got.Status != STATUS_ROUTE_SECURED || got.CacheHash != "computed" {
			t.Fatalf("status = %s hash = %s, want secured and computed", got.Status, got.CacheHash)
		}
		if !outbound.status.tick.After(before) {
			t.Fatal("secured outbound was not ticked")
		}
	})

	t.Run("secured hashes mismatch", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					targetManager.String(): &ServiceStatus{
						outbounds: map[string]*OutboundConnection{
							target.String(): {
								status:    NewConnectionStatus(STATUS_ROUTE_SECURED),
								cacheHash: "computed",
							},
						},
					},
				},
			},
		}
		status := evalInboundEdges(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_ROUTE_SECURED, DepURL: target.String(), CacheHash: "other"},
		})
		if got := status.InboundEdges[route].Status; got != STATUS_ROUTE_MISMATCH {
			t.Fatalf("status = %s, want %s", got, STATUS_ROUTE_MISMATCH)
		}
	})
}

func TestSecureInboundEdgesFollowEvaluation(t *testing.T) {
	contextURL := testManagerURL(t, "root")
	source := testOutboundRouteURL(t, "upstream", "recv")
	sibling := testOutboundRouteURL(t, "upstream", "other")
	target := testOutboundRouteURL(t, "downstream", "send")
	targetManager := target.As(mushroom.SERVICE).New(config.ServiceManagerCategory)

	t.Run("unset becomes waiting and secured copies the hash", func(t *testing.T) {
		waiting := &InboundConnection{depURL: target, status: NewConnectionStatus(STATUS_ROUTE_UNSET)}
		secured := &InboundConnection{depURL: target, status: NewConnectionStatus(STATUS_ROUTE_SECURED), cacheHash: "computed"}
		secured.status.tick = time.Now().Add(-time.Hour)
		before := secured.status.tick
		targetEdge := &OutboundConnection{depURL: source, status: NewConnectionStatus(STATUS_ROUTE_UNSET)}
		m := &NodeHandshake{
			topologyContexts: Context{
				contextURL.String(): {
					targetManager.String(): &ServiceStatus{
						serviceURL: targetManager,
						outboundEdges: map[string]*OutboundConnection{
							target.String(): targetEdge,
						},
					},
				},
			},
		}
		m.secureInboundCons(contextURL.String(), &ServiceStatus{
			managerCon: &ManagerConnection{status: NewConnectionStatus(STATUS_MANAGER_SECURED)},
			inboundCons: map[string]*InboundConnection{
				source.String(): {depURL: target, status: NewConnectionStatus(STATUS_MANAGER_SECURED)},
			},
			inboundEdges: map[string]*InboundConnection{
				source.String():  secured,
				sibling.String(): waiting,
			},
		}, map[string]EdgeConnectionMsg{
			source.String(): {Status: STATUS_MANAGER_SECURED},
		}, map[string]EdgeConnectionMsg{
			source.String():  {Status: STATUS_ROUTE_SECURED, DepURL: target.String(), CacheHash: "computed"},
			sibling.String(): {Status: STATUS_ROUTE_UNSET, DepURL: target.String()},
		})
		if waiting.status.Get() != STATUS_ROUTE_WAITING {
			t.Fatalf("unset edge status = %s, want %s", waiting.status.Get(), STATUS_ROUTE_WAITING)
		}
		if secured.status.Get() != STATUS_ROUTE_SECURED || !secured.status.tick.After(before) {
			t.Fatalf("secured edge status = %s tick moved = %v", secured.status.Get(), secured.status.tick.After(before))
		}
	})

	t.Run("evaluated status stores the hash on the target outbound edge", func(t *testing.T) {
		edge := &InboundConnection{depURL: target, status: NewConnectionStatus(STATUS_ROUTE_WAITING)}
		targetEdge := &OutboundConnection{depURL: source, status: NewConnectionStatus(STATUS_ROUTE_WAITING)}
		m := &NodeHandshake{
			topologyContexts: Context{
				contextURL.String(): {
					targetManager.String(): &ServiceStatus{
						serviceURL: targetManager,
						outboundEdges: map[string]*OutboundConnection{
							target.String(): targetEdge,
						},
					},
				},
			},
		}
		m.secureInboundCons(contextURL.String(), &ServiceStatus{
			managerCon: &ManagerConnection{status: NewConnectionStatus(STATUS_MANAGER_SECURED)},
			inboundCons: map[string]*InboundConnection{
				source.String(): {depURL: target, status: NewConnectionStatus(STATUS_MANAGER_SECURED)},
			},
			inboundEdges: map[string]*InboundConnection{source.String(): edge},
		}, map[string]EdgeConnectionMsg{
			source.String(): {Status: STATUS_MANAGER_SECURED},
		}, map[string]EdgeConnectionMsg{
			source.String(): {Status: STATUS_ROUTE_WAITING, DepURL: target.String(), CacheHash: "computed"},
		})
		if edge.status.Get() != STATUS_ROUTE_WAITING || edge.cacheHash != "computed" {
			t.Fatalf("edge status = %s hash = %s", edge.status.Get(), edge.cacheHash)
		}
		if targetEdge.cacheHash != "computed" {
			t.Fatalf("target outbound hash = %s, want computed", targetEdge.cacheHash)
		}
	})
}

func TestTickInboundWhenCallerIsNotContext(t *testing.T) {
	contextURL := testManagerURL(t, "root")
	caller := testManagerURL(t, "upstream")
	target := testOutboundRouteURL(t, "downstream", "send")
	route := testOutboundRouteURL(t, "upstream", "recv").String()
	callerKey := caller.As(mushroom.HANDLER).String()

	eval := func(m *NodeHandshake) ServiceStatusMsg {
		t.Helper()
		depStatus, err := datatype.NewFromInterface(ServiceStatusMsg{Inbounds: map[string]EdgeConnectionMsg{
			route: {Status: STATUS_ROUTE_WAITING, DepURL: target.String()},
		}})
		if err != nil {
			t.Fatalf("dep-status: %v", err)
		}
		req := &message.Request{
			Command: EvaluateStatus,
			Parameters: datatype.New().
				Set("context-url", contextURL.String()).
				Set("service-url", caller.String()).
				Set("dep-status", depStatus),
		}
		reply := m.onEvaluateStatus(req)
		if !reply.IsOK() {
			t.Fatalf("onEvaluateStatus: %s", reply.ErrorMessage())
		}
		encoded, err := json.Marshal(reply.ReplyParameters()["dep-status"])
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var status ServiceStatusMsg
		if err := json.Unmarshal(encoded, &status); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return status
	}

	t.Run("missing outbound is not found", func(t *testing.T) {
		status := eval(&NodeHandshake{})
		if got := status.Inbounds[route].Status; got != STATUS_ROUTE_NOT_FOUND {
			t.Fatalf("status = %s, want %s", got, STATUS_ROUTE_NOT_FOUND)
		}
	})

	t.Run("unsecured outbound is a mismatch", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				contextURL.String(): {
					callerKey: &ServiceStatus{
						outbounds: map[string]*OutboundConnection{
							target.String(): {status: NewConnectionStatus(STATUS_ROUTE_UNSET)},
						},
					},
				},
			},
		}
		status := eval(m)
		if got := status.Inbounds[route].Status; got != STATUS_ROUTE_MISMATCH {
			t.Fatalf("status = %s, want %s", got, STATUS_ROUTE_MISMATCH)
		}
	})

	t.Run("secured outbound is ticked", func(t *testing.T) {
		outbound := &OutboundConnection{
			status:    NewConnectionStatus(STATUS_ROUTE_SECURED),
			cacheHash: "computed",
		}
		outbound.status.tick = time.Now().Add(-time.Hour)
		before := outbound.status.tick
		m := &NodeHandshake{
			topologyContexts: Context{
				contextURL.String(): {
					callerKey: &ServiceStatus{
						outbounds: map[string]*OutboundConnection{target.String(): outbound},
					},
				},
			},
		}
		status := eval(m)
		got := status.Inbounds[route]
		if got.Status != STATUS_ROUTE_SECURED || got.CacheHash != "computed" {
			t.Fatalf("status = %s hash = %s, want secured and computed", got.Status, got.CacheHash)
		}
		if !outbound.status.tick.After(before) {
			t.Fatal("secured outbound was not ticked")
		}
	})
}

func TestOnSecureInboundEdgeInvertsToOutbound(t *testing.T) {
	root := testManagerURL(t, "root")
	source := testOutboundRouteURL(t, "upstream", "recv")
	target := testOutboundRouteURL(t, "downstream", "send")
	targetManager := target.As(mushroom.SERVICE).New(config.ServiceManagerCategory)

	m := &NodeHandshake{
		managerSelf:       &testRouteInboundsHost{},
		publicKeys:        map[string]string{},
		handshakeInterval: -1,
	}
	req := &message.Request{
		Command: SecureInboundCon,
		Parameters: datatype.New().
			Set("context-url", root.String()).
			Set("service-url", root.String()).
			Set("inbounds", datatype.New().Set(source.String(), datatype.New().
				Set("source-url", source.String()).
				Set("target-url", target.String()))),
	}
	reply := m.onSecureInboundCon(req)
	if !reply.IsOK() {
		t.Fatalf("onSecureInboundCon: %s", reply.ErrorMessage())
	}
	dep := m.topologyContexts[root.String()][targetManager.String()]
	if dep == nil || dep.outbounds == nil {
		t.Fatal("inbound target outbound was not stored")
	}
	outbound := dep.outbounds[target.String()]
	if outbound == nil {
		t.Fatal("outbound missing for target route")
	}
	if outbound.status.Get() != STATUS_ROUTE_UNSET {
		t.Fatalf("outbound status = %s, want %s", outbound.status.Get(), STATUS_ROUTE_UNSET)
	}
	if outbound.depURL.String() != source.String() {
		t.Fatalf("outbound dep = %s, want %s", outbound.depURL.String(), source.String())
	}

	status := evalInboundEdges(t, m, root, root, map[string]EdgeConnectionMsg{
		source.String(): {Status: STATUS_ROUTE_UNSET, DepURL: target.String()},
	})
	if got := status.InboundEdges[source.String()].Status; got != STATUS_ROUTE_UNSET {
		t.Fatalf("evaluated status = %s, want %s", got, STATUS_ROUTE_UNSET)
	}
}
