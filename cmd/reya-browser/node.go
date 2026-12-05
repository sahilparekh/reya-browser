package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/cluster"
	"github.com/sahilparekh/reya-browser/internal/config"
)

const nodeUsage = `usage:
  reya-browser node add NAME --url URL --key-file FILE [--ca-file FILE] [--labels k=v,...]
                             [--weight N] [--max-sessions N] [--profiles NAMES]
                             [--dashboard-url URL] [--insecure-http] [--json]
  reya-browser node list [--json]
  reya-browser node test NAME [--json]
  reya-browser node drain NAME
  reya-browser node undrain NAME
  reya-browser node remove NAME [--force]

Nodes make this service a front: it places its agents' sessions on other reya-browser services
(the nodes) and forwards every call about a session to the node that runs it. Agents keep
talking to this service alone, with the same API, MCP tools and SDKs. With no node, nothing
changes.

A node is an ordinary service (reya-browser start, with server.bind and TLS set) with a front
key made on it:

  on the node:   reya-browser key create front-1 --front --out front.key
  on the front:  reya-browser node add node-1 --url https://node-1.example:7777 --key-file front.key

The key is copied into this data directory (mode 0600), and is never printed or logged. It is
sent only to the node's address, over HTTPS; plain http is accepted for a loopback address, or
for another one with --insecure-http (the key then crosses the network unencrypted). --ca-file
adds certificates to trust for the node (there is no way to skip verification). Redirects are
not followed.

Profiles, the vault, recordings, downloads, human takeover, secret requests and the live view
stay on the node, with its operator: use the node's own dashboard (--dashboard-url) for them.

  --url URL            the node's address: https://host:port
  --key-file FILE      a file (mode 0600) holding the node's front key
  --ca-file FILE       PEM certificates to trust for the node
  --labels k=v,...     labels sessions can ask for (node_labels on POST /v1/sessions)
  --weight N           the node's share of new sessions, 1-100 (default 1)
  --max-sessions N     the front's sessions on the node at most (default the node's limit)
  --profiles NAMES     persistent profiles that live on the node (their sessions go there)
  --dashboard-url URL  where the node's dashboard is, shown next to its sessions
  --insecure-http      allow http:// to a host that is not loopback

drain stops new sessions on the node (its sessions run on); undrain lifts it. remove refuses
while the node holds sessions of this front (or cannot be asked), unless --force.

A running service picks up changes to its nodes at once; the first node, or the last one
removed, takes effect when the service restarts.
`

func runNode(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(stdout, nodeUsage)
		return 0
	}
	cmd := "node " + args[0]
	switch args[0] {
	case "add", "list", "ls", "test", "drain", "undrain", "remove", "rm":
	default:
		fmt.Fprint(stderr, nodeUsage)
		return 2
	}
	loaded, dirs, code := loadForService(cmd, stderr)
	if code != 0 {
		return code
	}
	store := cluster.OpenStore(dirs.Data)
	switch args[0] {
	case "add":
		return nodeAdd(cmd, store, loaded.Config, dirs, args[1:], stdout, stderr)
	case "list", "ls":
		return nodeList(cmd, store, loaded.Config, dirs, args[1:], stdout, stderr)
	case "test":
		return nodeTest(cmd, store, args[1:], stdout, stderr)
	case "drain", "undrain":
		return nodeDrain(cmd, store, args[0] == "drain", args[1:], stdout, stderr)
	default:
		return nodeRemove(cmd, store, args[1:], stdout, stderr)
	}
}

// cleanOut makes what a node (or a running front, about its nodes) said safe for a terminal.
func cleanOut(s string) string { return cluster.Clean(s, 300) }

func nodeFail(cmd string, stderr io.Writer, err error) int {
	if errors.Is(err, cluster.ErrNotFound) {
		fmt.Fprintf(stderr, "reya-browser %s: no such node; see `reya-browser node list`\n", cmd)
		return 1
	}
	fmt.Fprintf(stderr, "reya-browser %s: %s\n", cmd, cleanOut(err.Error()))
	return 1
}

func nodeAdd(cmd string, store *cluster.Store, cfg config.Config, dirs config.Dirs, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	rawURL := fs.String("url", "", "the node's address: https://host:port")
	keyFile := fs.String("key-file", "", "a file (mode 0600) holding the node's front key")
	caFile := fs.String("ca-file", "", "PEM certificates to trust for the node")
	labels := fs.String("labels", "", "labels sessions can ask for: k=v,...")
	weight := fs.Int("weight", 1, "the node's share of new sessions (1-100)")
	maxSessions := fs.Int("max-sessions", 0, "the front's sessions on the node at most (0: the node's limit)")
	profiles := fs.String("profiles", "", "persistent profiles that live on the node, comma-separated")
	dash := fs.String("dashboard-url", "", "where the node's dashboard is reached")
	insecure := fs.Bool("insecure-http", false, "allow http:// to a host that is not loopback (the key crosses the network unencrypted)")
	jsonOut := fs.Bool("json", false, "print the node and the check as JSON")
	name, err := splitArgs(fs, args)
	if err != nil {
		return flagError(cmd, err, stderr)
	}
	if name == "" || *rawURL == "" || *keyFile == "" {
		fmt.Fprint(stderr, nodeUsage)
		return 2
	}
	if !cluster.ValidName(name) {
		fmt.Fprintf(stderr, "reya-browser %s: a node name is 1-32 lowercase letters, digits and '-' (and not %q)\n", cmd, cluster.LocalLabel)
		return 2
	}
	u, err := cluster.CheckURL(*rawURL, *insecure)
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return 2
	}
	lab, err := cluster.ParseLabels(*labels)
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return 2
	}
	key, err := cluster.ReadKeyFile(*keyFile)
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: the key file: %v\n", cmd, err)
		return 1
	}
	var ca []byte
	if *caFile != "" {
		if ca, err = cluster.ReadCAFile(*caFile); err != nil {
			fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
			return 1
		}
	}
	n, err := store.Add(cluster.Node{Name: name, URL: u, Labels: lab, Weight: *weight, MaxSessions: *maxSessions,
		Profiles: splitList(*profiles), DashboardURL: *dash, InsecureHTTP: *insecure}, key, ca)
	key = ""
	if err != nil {
		return nodeFail(cmd, stderr, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	info, perr := store.Probe(ctx, name)
	cancel()
	if *jsonOut {
		v := map[string]any{"node": n}
		if perr != nil {
			v["check"] = map[string]any{"ok": false, "error": perr.Error()}
		} else {
			v["check"] = map[string]any{"ok": true, "version": info.Version, "sessions": info.Sessions, "limit": info.Limit}
		}
		b, _ := json.MarshalIndent(v, "", "  ")
		fmt.Fprintln(stdout, string(b))
	} else {
		fmt.Fprintf(stdout, "node %s added: %s\n", n.Name, n.URL)
		if perr != nil {
			fmt.Fprintf(stdout, "  the node does not answer yet: %s\n  it gets sessions once it does (see `reya-browser node test %s`)\n", cleanOut(perr.Error()), n.Name)
		} else {
			fmt.Fprintf(stdout, "  answers: version %s, %d of %d sessions\n", cleanOut(info.Version), info.Sessions, info.Limit)
		}
	}
	if _, isFront, answered := frontHealth(cfg, dirs); answered && !isFront {
		fmt.Fprintln(stderr, "the running service is not a front yet: restart it (reya-browser stop, then start) to place sessions on nodes")
	}
	return 0
}

func nodeList(cmd string, store *cluster.Store, cfg config.Config, dirs config.Dirs, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "print the nodes as JSON")
	if err := fs.Parse(args); err != nil {
		return flagError(cmd, err, stderr)
	}
	nodes, err := store.Load()
	if err != nil {
		return nodeFail(cmd, stderr, err)
	}
	live, isFront, answered := frontHealth(cfg, dirs)
	byName := map[string]cluster.NodeStatus{}
	for _, s := range live {
		byName[s.Name] = s
	}
	type row struct {
		cluster.Node
		Status *cluster.NodeStatus `json:"status,omitempty"`
	}
	rows := make([]row, 0, len(nodes))
	for _, n := range nodes {
		r := row{Node: n}
		if s, ok := byName[n.Name]; ok {
			r.Status = &s
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	if *jsonOut {
		b, _ := json.MarshalIndent(map[string]any{"nodes": rows, "front_running": isFront}, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return 0
	}
	if len(rows) == 0 {
		fmt.Fprintln(stdout, "no nodes: this service runs every session itself")
		return 0
	}
	for _, r := range rows {
		state := "service not running or not answering"
		switch {
		case isFront:
			state = "unknown"
		case answered:
			state = "service not a front yet: restart it"
		}
		extra := ""
		if r.Status != nil {
			state = cleanOut(r.Status.State)
			extra = fmt.Sprintf(" · %d session(s) from here, %d/%d on the node", r.Status.Sessions, r.Status.NodeSessions, r.Status.Limit)
			if r.Status.LastError != "" && r.Status.State != cluster.StateUp {
				extra += " · " + cleanOut(r.Status.LastError)
			}
		}
		if r.Draining {
			state += ", draining"
		}
		fmt.Fprintf(stdout, "%-16s %s  [%s]%s\n", r.Name, r.URL, state, extra)
		var opts []string
		if len(r.Labels) > 0 {
			ks := make([]string, 0, len(r.Labels))
			for k, v := range r.Labels {
				ks = append(ks, k+"="+v)
			}
			sort.Strings(ks)
			opts = append(opts, "labels "+strings.Join(ks, ","))
		}
		if r.Weight > 1 {
			opts = append(opts, fmt.Sprintf("weight %d", r.Weight))
		}
		if r.MaxSessions > 0 {
			opts = append(opts, fmt.Sprintf("at most %d session(s)", r.MaxSessions))
		}
		if len(r.Profiles) > 0 {
			opts = append(opts, "profiles "+strings.Join(r.Profiles, ","))
		}
		if r.DashboardURL != "" {
			opts = append(opts, "dashboard "+r.DashboardURL)
		}
		if len(opts) > 0 {
			fmt.Fprintf(stdout, "  %s\n", strings.Join(opts, " · "))
		}
		if r.Status != nil {
			for _, w := range r.Status.Waiting {
				why := "paused: " + cleanOut(w.Paused)
				if w.Secret {
					why = "waiting for a secret (answer it on the node)"
				}
				fmt.Fprintf(stdout, "  session %s (%s) %s\n", cleanOut(w.Session), cleanOut(w.ID), why)
			}
		}
	}
	return 0
}

func nodeTest(cmd string, store *cluster.Store, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "print the answer as JSON")
	name, err := splitArgs(fs, args)
	if err != nil {
		return flagError(cmd, err, stderr)
	}
	if name == "" {
		fmt.Fprint(stderr, nodeUsage)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	info, err := store.Probe(ctx, name)
	if err != nil {
		return nodeFail(cmd, stderr, err)
	}
	if *jsonOut {
		b, _ := json.MarshalIndent(info, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return 0
	}
	fmt.Fprintf(stdout, "node %s answers: version %s, %d of %d sessions, headed %t\n", name, cleanOut(info.Version), info.Sessions,
		info.Limit, info.Headed)
	fmt.Fprintf(stdout, "  sessions of this front there: %d\n", len(info.Held))
	if len(info.Profiles) > 0 {
		fmt.Fprintf(stdout, "  profiles the key may use: %s\n", cleanOut(strings.Join(info.Profiles, ", ")))
	}
	return 0
}

func nodeDrain(cmd string, store *cluster.Store, on bool, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	name, err := splitArgs(fs, args)
	if err != nil {
		return flagError(cmd, err, stderr)
	}
	if name == "" {
		fmt.Fprint(stderr, nodeUsage)
		return 2
	}
	if err := store.SetDraining(name, on); err != nil {
		return nodeFail(cmd, stderr, err)
	}
	if on {
		fmt.Fprintf(stdout, "node %s drains: no new sessions go there; its sessions run on\n", name)
	} else {
		fmt.Fprintf(stdout, "node %s takes new sessions again\n", name)
	}
	return 0
}

func nodeRemove(cmd string, store *cluster.Store, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	force := fs.Bool("force", false, "remove the node even while it holds sessions of this front, or cannot be asked")
	name, err := splitArgs(fs, args)
	if err != nil {
		return flagError(cmd, err, stderr)
	}
	if name == "" {
		fmt.Fprint(stderr, nodeUsage)
		return 2
	}
	if !*force {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		info, err := store.Probe(ctx, name)
		cancel()
		switch {
		case errors.Is(err, cluster.ErrNotFound):
			return nodeFail(cmd, stderr, err)
		case err != nil:
			fmt.Fprintf(stderr, "reya-browser %s: the node cannot be asked whether it holds sessions of this front (%s); drain it first, or remove it with --force\n", cmd, cleanOut(err.Error()))
			return 1
		case len(info.Held) > 0:
			fmt.Fprintf(stderr, "reya-browser %s: the node holds %d session(s) of this front; drain it and let them end, or remove it with --force (they are then out of reach from here)\n", cmd, len(info.Held))
			return 1
		}
	}
	if err := store.Remove(name); err != nil {
		return nodeFail(cmd, stderr, err)
	}
	fmt.Fprintf(stdout, "node %s removed\n", name)
	return 0
}

// frontHealth asks the running service, with the operator token, for its nodes' state. It
// reports whether the service answered, and whether it is a front.
func frontHealth(cfg config.Config, dirs config.Dirs) (nodes []cluster.NodeStatus, isFront, answered bool) {
	c := newController(cfg, dirs)
	if !c.running() {
		return nil, false, false
	}
	tok, err := tokenFor(cfg.Server.OperatorToken, c.paths.OperatorTokenFile, "server.operator_token_file", false, false)
	if err != nil {
		return nil, false, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := c.request(ctx, http.MethodGet, "/v1/health", tok)
	if err != nil {
		return nil, false, false
	}
	defer res.Body.Close()
	var h struct {
		Cluster *struct {
			Nodes []cluster.NodeStatus `json:"nodes"`
		} `json:"cluster"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&h) != nil {
		return nil, false, false
	}
	if h.Cluster == nil {
		return nil, false, true
	}
	return h.Cluster.Nodes, true, true
}
