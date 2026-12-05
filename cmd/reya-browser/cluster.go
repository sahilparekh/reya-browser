package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/sahilparekh/reya-browser/internal/agent"
	"github.com/sahilparekh/reya-browser/internal/apikey"
	"github.com/sahilparekh/reya-browser/internal/cluster"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// clusterOperator sees every session of the front, as the operator does.
var clusterOperator = session.Caller{Owner: "cluster:front", Human: true}

// startCluster makes the service a front when the data directory has nodes (`reya-browser node
// add`): it returns a router that places and forwards the agent's sessions, or nil when there
// are no nodes, in which case nothing about the service changes. Nodes added while the service
// runs are picked up by a running router; the first node needs a restart. Only the background
// service is ever a front (a stdio MCP process runs its own engine, without nodes).
func startCluster(cfg config.Config, dirs config.Dirs, svc *runtime.Service, keys *apikey.Store, log *slog.Logger) (*cluster.Router, error) {
	store := cluster.OpenStore(dirs.Data)
	if !cluster.Configured(store) {
		return nil, nil
	}
	mgr := svc.Manager()
	r, err := cluster.New(cluster.Options{
		Store:          store,
		Local:          cfg.Cluster.Local,
		HealthInterval: cfg.Cluster.HealthInterval.Std(),
		LocalMax:       cfg.Sessions.Max,
		LocalFind: func(c session.Caller, ref string) bool {
			for _, i := range mgr.List(c).Sessions {
				if i.ID == ref || i.Name == ref {
					return true
				}
			}
			return false
		},
		LocalCount: func(tenant string) int {
			n := 0
			for _, i := range mgr.List(clusterOperator).Sessions {
				if i.Key == tenant && (i.State == session.StateReady || i.State == session.StateStarting) {
					n++
				}
			}
			return n
		},
		LocalProfile: func(name string) bool {
			p := svc.Profiles()
			if p == nil {
				return false
			}
			_, err := p.Meta(name)
			return err == nil
		},
		Publish: func(e events.Event) { svc.Bus().Publish(e) },
		Tenant:  tenantOf(keys),
		Logger:  log,
	})
	if err != nil {
		return nil, err
	}
	log.Info("front: placing sessions on nodes", "local", cfg.Cluster.Local)
	return r, nil
}

// tenantOf says what the front knows of a tenant label a node reports: one of its active API
// keys, one that ended (revoked, expired, removed: its sessions on the nodes are closed), or
// unsure while the key file cannot be read.
func tenantOf(keys *apikey.Store) func(string) cluster.TenantState {
	return func(label string) cluster.TenantState {
		if keys == nil || keys.Err() != nil {
			return cluster.TenantUnsure
		}
		if keys.Valid(label, -1) {
			return cluster.TenantKnown
		}
		return cluster.TenantGone
	}
}

// withCluster gives an agent its router; a nil router leaves the agent as it is.
func withCluster(ag *agent.Agent, r *cluster.Router) *agent.Agent {
	if r != nil {
		ag.SetRouter(r)
	}
	return ag
}

// closeCluster ends the router's node-side clients, before the service itself closes.
func closeCluster(r *cluster.Router) {
	if r == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r.Close(ctx)
}
