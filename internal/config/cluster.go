package config

import "time"

// Cluster configures a front: a service that places sessions on other reya-browser services
// (nodes) and routes each call to the node that holds its session. Nodes are added with
// `reya-browser node add`, which keeps them in nodes.json in the data directory; with no nodes
// these settings change nothing.
type Cluster struct {
	// Local lets this service also run browsers itself when it has nodes: for sessions that ask
	// for node "local", for persistent profiles that live here, and when no node can take a
	// session. False makes it a pure router (the cleaner setup in production): a session is
	// placed on a node or refused with NO_NODE_AVAILABLE.
	Local bool `toml:"local"`
	// HealthInterval is how often each node is asked for its health, capacity and the sessions
	// it holds for this front. A node that does not answer is asked less often (up to a minute)
	// until it answers again.
	HealthInterval Duration `toml:"health_interval"`
}

func defaultCluster() Cluster { return Cluster{Local: true, HealthInterval: Duration(5 * time.Second)} }

// check validates cluster.*.
func (c Cluster) check(bad func(key, format string, args ...any)) {
	if d := c.HealthInterval.Std(); d < time.Second || d > 5*time.Minute {
		bad("cluster.health_interval", "%s must be between 1s and 5m", c.HealthInterval)
	}
}
