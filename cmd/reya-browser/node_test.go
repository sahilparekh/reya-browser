package main

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/apikey"
	"github.com/sahilparekh/reya-browser/internal/cluster"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

// The node commands keep the node's key private: it is read from a 0600 file, stored 0600, and
// printed by nothing; nodes that cannot be asked are not removed without --force.
func TestNodeCommands(t *testing.T) {
	_, cfg, dirs := daemonHome(t)
	all := &strings.Builder{}
	runAll := func(args ...string) (int, string, string) {
		code, out, errs := runOut(args...)
		all.WriteString(out + errs)
		return code, out, errs
	}
	if code, out, _ := runAll("node", "-h"); code != 0 || !strings.Contains(out, "reya-browser node add NAME --url URL --key-file FILE") {
		t.Fatalf("node -h: %d %s", code, out)
	}
	if code, out, _ := runAll("help"); code != 0 || !strings.Contains(out, "node add NAME") {
		t.Fatalf("help does not list node: %s", out)
	}
	// A front key, made on the node.
	code, out, errs := runAll("key", "create", "front-1", "--front")
	if code != 0 {
		t.Fatalf("key create --front: %d %s", code, errs)
	}
	key := strings.TrimSpace(out)
	if !strings.Contains(errs, "front") || !strings.Contains(errs, "60000 requests/min") {
		t.Fatalf("front key description: %s", errs)
	}
	_, out, _ = runAll("key", "list", "--json")
	var listed struct {
		Keys []apikey.Info `json:"keys"`
	}
	if err := json.Unmarshal([]byte(out), &listed); err != nil || len(listed.Keys) != 1 || !listed.Keys[0].Restrict.Front {
		t.Fatalf("key list: %s", out)
	}

	kdir := t.TempDir()
	open := filepath.Join(kdir, "open.key")
	_ = os.WriteFile(open, []byte(key+"\n"), 0o644)
	_ = permtest.Chmod(open, 0o644)
	if code, _, errs := runAll("node", "add", "n1", "--url", "https://127.0.0.1:1", "--key-file", open); code != 1 || !strings.Contains(errs, "0600") {
		t.Fatalf("a key file open to others: %d %s", code, errs)
	}
	priv := filepath.Join(kdir, "front.key")
	_ = os.WriteFile(priv, []byte(key+"\n"), 0o600)
	for _, args := range [][]string{
		{"node", "add", "n1", "--url", "http://10.0.0.1:7777", "--key-file", priv},
		{"node", "add", "n1", "--url", "https://user:pw@10.0.0.1:7777", "--key-file", priv},
		{"node", "add", "local", "--url", "https://127.0.0.1:1", "--key-file", priv},
		{"node", "add", "n1", "--url", "https://127.0.0.1:1", "--key-file", priv, "--labels", "bad"},
		{"node", "add", "n1", "--url", "https://127.0.0.1:1"},
		{"node", "add", "n1", "--key", key},
		{"node", "frob"},
	} {
		if code, _, errs := runAll(args...); code == 0 {
			t.Errorf("%v accepted: %s", args, errs)
		}
	}
	code, out, errs = runAll("node", "add", "n1", "--url", "https://127.0.0.1:1", "--key-file", priv, "--labels", "region=eu",
		"--weight", "2", "--dashboard-url", "https://n1.example/dashboard")
	if code != 0 || !strings.Contains(out, "node n1 added") || !strings.Contains(out, "does not answer yet") {
		t.Fatalf("node add: %d %s %s", code, out, errs)
	}
	st := cluster.OpenStore(dirs.Data)
	fi, err := os.Stat(filepath.Join(dirs.Data, cluster.KeyDir, "n1.key"))
	if err != nil || permtest.Perm(t, filepath.Join(dirs.Data, cluster.KeyDir, "n1.key")) != 0o600 {
		t.Fatalf("stored key: %v %v", fi, err)
	}
	if k, err := st.Key("n1"); err != nil || k != key {
		t.Fatalf("stored key: %v", err)
	}
	code, out, _ = runAll("node", "list")
	if code != 0 || !strings.Contains(out, "n1") || !strings.Contains(out, "https://127.0.0.1:1") || !strings.Contains(out, "region=eu") ||
		!strings.Contains(out, "not running or not answering") {
		t.Fatalf("node list: %s", out)
	}
	if code, out, _ := runAll("node", "list", "--json"); code != 0 || !strings.Contains(out, `"name": "n1"`) {
		t.Fatalf("node list --json: %s", out)
	}
	if code, _, _ := runAll("node", "drain", "n1"); code != 0 {
		t.Fatal("drain")
	}
	if _, out, _ := runAll("node", "list"); !strings.Contains(out, "draining") {
		t.Fatalf("list after drain: %s", out)
	}
	if code, _, _ := runAll("node", "undrain", "n1"); code != 0 {
		t.Fatal("undrain")
	}
	if code, _, errs := runAll("node", "test", "n1"); code != 1 || errs == "" {
		t.Fatalf("test of a node that does not answer: %d %s", code, errs)
	}
	if code, _, errs := runAll("node", "remove", "n1"); code != 1 || !strings.Contains(errs, "--force") {
		t.Fatalf("remove of a node that cannot be asked: %d %s", code, errs)
	}
	if code, _, _ := runAll("node", "remove", "nobody", "--force"); code != 1 {
		t.Fatal("remove of a missing node")
	}
	if code, out, _ := runAll("node", "remove", "n1", "--force"); code != 0 || !strings.Contains(out, "removed") {
		t.Fatalf("remove --force: %d %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(dirs.Data, cluster.KeyDir, "n1.key")); !os.IsNotExist(err) {
		t.Fatal("the key outlived its node")
	}
	// The one place the key was shown is key create's stdout.
	if strings.Count(all.String(), key) != 1 {
		t.Fatalf("the key appears %d times in the commands' output", strings.Count(all.String(), key))
	}

	// No nodes: the service is not a front.
	r, err := startCluster(cfg, dirs, nil, nil, slog.New(slog.DiscardHandler))
	if err != nil || r != nil {
		t.Fatalf("startCluster without nodes: %v %v", r, err)
	}
}
