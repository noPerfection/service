package manager

import (
	"encoding/json"
	"testing"

	"github.com/noPerfection/datatype"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/topology"
	"github.com/noPerfection/topology/config"
)

func evalInboundCons(t *testing.T, m *NodeHandshake, contextURL, callerURL mushroom.TopologyURL, cons map[string]EdgeConnectionMsg) ServiceStatusMsg {
	t.Helper()
	depStatus, err := datatype.NewFromInterface(ServiceStatusMsg{InboundCons: cons})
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

func TestEvaluateInboundCons(t *testing.T) {
	root := testManagerURL(t, "root")
	callerRoute := testOutboundRouteURL(t, "caller", "send")
	callerManager := callerRoute.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
	route := "pkg:$?var=services[name:receiver]&category=main&command=recv"

	t.Run("missing client is not found", func(t *testing.T) {
		m := &NodeHandshake{}
		status := evalInboundCons(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_MANAGER_UNSET, DepURL: callerRoute.String()},
		})
		if got := status.InboundCons[route].Status; got != STATUS_MANAGER_NOT_FOUND {
			t.Fatalf("status = %s, want %s", got, STATUS_MANAGER_NOT_FOUND)
		}
	})

	t.Run("unsecured manager status is returned", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					callerManager.String(): &ServiceStatus{
						managerCon: &ManagerConnection{
							status: NewConnectionStatus(STATUS_MANAGER_WAITING),
							client: &topology.Client{},
						},
					},
				},
			},
		}
		status := evalInboundCons(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_MANAGER_UNSET, DepURL: callerRoute.String()},
		})
		if got := status.InboundCons[route].Status; got != STATUS_MANAGER_WAITING {
			t.Fatalf("status = %s, want %s", got, STATUS_MANAGER_WAITING)
		}
	})

	t.Run("secured hashes match", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					callerManager.String(): &ServiceStatus{
						managerCon: &ManagerConnection{
							status: NewConnectionStatus(STATUS_MANAGER_SECURED),
							client: &topology.Client{},
							hash:   "computed",
						},
					},
				},
			},
		}
		status := evalInboundCons(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_MANAGER_SECURED, DepURL: callerRoute.String(), CacheHash: "computed"},
		})
		got := status.InboundCons[route]
		if got.Status != STATUS_MANAGER_SECURED || got.CacheHash != "computed" {
			t.Fatalf("status = %s hash = %s, want secured and computed", got.Status, got.CacheHash)
		}
	})

	t.Run("secured manager keeps an unsecured received status", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					callerManager.String(): &ServiceStatus{
						managerCon: &ManagerConnection{
							status: NewConnectionStatus(STATUS_MANAGER_SECURED),
							client: &topology.Client{},
							hash:   "computed",
						},
					},
				},
			},
		}
		status := evalInboundCons(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_MANAGER_WAITING, DepURL: callerRoute.String(), CacheHash: "other"},
		})
		if got := status.InboundCons[route].Status; got != STATUS_MANAGER_WAITING {
			t.Fatalf("status = %s, want %s", got, STATUS_MANAGER_WAITING)
		}
	})

	t.Run("secured hashes mismatch", func(t *testing.T) {
		m := &NodeHandshake{
			topologyContexts: Context{
				root.String(): {
					callerManager.String(): &ServiceStatus{
						managerCon: &ManagerConnection{
							status: NewConnectionStatus(STATUS_MANAGER_SECURED),
							client: &topology.Client{},
							hash:   "computed",
						},
					},
				},
			},
		}
		status := evalInboundCons(t, m, root, root, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_MANAGER_SECURED, DepURL: callerRoute.String(), CacheHash: "other"},
		})
		if got := status.InboundCons[route].Status; got != STATUS_MANAGER_MISMATCH {
			t.Fatalf("status = %s, want %s", got, STATUS_MANAGER_MISMATCH)
		}
	})
}

func TestSecureInboundCons(t *testing.T) {
	callerRoute := testOutboundRouteURL(t, "caller", "send")
	callerManager := callerRoute.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
	route := "pkg:$?var=services[name:receiver]&category=main&command=recv"

	t.Run("waiting evaluation is skipped", func(t *testing.T) {
		inboundCon := &InboundConnection{
			status: NewConnectionStatus(STATUS_MANAGER_UNSET),
			depURL: callerRoute,
		}
		m := &NodeHandshake{}
		m.secureInboundCons("ctx", &ServiceStatus{
			inboundCons: map[string]*InboundConnection{route: inboundCon},
		}, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_MANAGER_WAITING},
		}, nil)
		if inboundCon.status.Get() != STATUS_MANAGER_UNSET {
			t.Fatalf("status = %s, want %s", inboundCon.status.Get(), STATUS_MANAGER_UNSET)
		}
	})

	t.Run("not found without a secured caller is unset", func(t *testing.T) {
		inboundCon := &InboundConnection{
			status: NewConnectionStatus(STATUS_MANAGER_WAITING),
			depURL: callerRoute,
		}
		m := &NodeHandshake{
			topologyContexts: Context{
				"ctx": {
					callerManager.String(): &ServiceStatus{
						serviceURL: callerManager,
						managerCon: &ManagerConnection{status: NewConnectionStatus(STATUS_MANAGER_WAITING)},
					},
				},
			},
		}
		m.secureInboundCons("ctx", &ServiceStatus{
			inboundCons: map[string]*InboundConnection{route: inboundCon},
		}, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_MANAGER_NOT_FOUND, DepURL: callerRoute.String()},
		}, nil)
		if inboundCon.status.Get() != STATUS_MANAGER_UNSET {
			t.Fatalf("status = %s, want %s", inboundCon.status.Get(), STATUS_MANAGER_UNSET)
		}
	})

	t.Run("secured evaluation restores a crashed root", func(t *testing.T) {
		inboundCon := &InboundConnection{status: NewConnectionStatus(STATUS_MANAGER_UNSET)}
		m := &NodeHandshake{}
		m.secureInboundCons("ctx", &ServiceStatus{
			inboundCons: map[string]*InboundConnection{route: inboundCon},
		}, map[string]EdgeConnectionMsg{
			route: {Status: STATUS_MANAGER_SECURED, CacheHash: "computed"},
		}, nil)
		if inboundCon.status.Get() != STATUS_MANAGER_SECURED {
			t.Fatalf("status = %s, want %s", inboundCon.status.Get(), STATUS_MANAGER_SECURED)
		}
		if inboundCon.cacheHash != "computed" {
			t.Fatalf("hash = %s, want computed", inboundCon.cacheHash)
		}
	})
}

func TestSecureOneInboundConBusy(t *testing.T) {
	contextURL := testManagerURL(t, "root")
	callerRoute := testOutboundRouteURL(t, "caller", "send")
	callerManager := callerRoute.As(mushroom.SERVICE).New(config.ServiceManagerCategory)
	m := &NodeHandshake{
		serviceURL:       contextURL,
		topologyContexts: Context{},
		publicKeys:       map[string]string{},
	}
	depStatus := m.initiateDepServiceStatus(contextURL.String(), callerManager)
	depStatus.managerCon = &ManagerConnection{
		status:        NewConnectionStatus(STATUS_MANAGER_WAITING),
		client:        &topology.Client{},
		lockGoroutine: true,
	}

	_, err := m.secureOneInboundCon(contextURL, outboundSecureItem{
		PublicKey:    "caller-public",
		SourceURL:    "route",
		TargetURL:    callerRoute.String(),
		EndpointID:   "caller-manager",
		EndpointPort: "0",
	})
	if err == nil {
		t.Fatal("expected busy error")
	}
	if !depStatus.managerCon.halt {
		t.Fatal("halt was not set")
	}
	if depStatus.managerCon.status.Get() != STATUS_MANAGER_BUSY {
		t.Fatalf("status = %s, want %s", depStatus.managerCon.status.Get(), STATUS_MANAGER_BUSY)
	}
}
