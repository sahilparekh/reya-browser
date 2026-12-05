// Command gen writes the public-surface snapshot and the generated reference tables of the
// documentation from the service's own code, so neither can drift from what the service does.
//
// It writes, from the repository root:
//
//	docs/api/surface.json   tools with their input schemas, the result envelope, error codes,
//	                        event types, HTTP routes, configuration keys with their defaults,
//	                        environment variables, and CLI commands with their flags
//	docs/tools.md           the generated block: every tool, its arguments and examples
//	docs/errors.md          the generated block: every error code
//	docs/configuration.md   the generated block: every configuration key
//
// Only the blocks between the BEGIN/END GENERATED markers of the pages are rewritten; the prose
// around them is hand-written. The CLI part builds the binary into a temporary directory and
// reads each command's -h output, with a scratch data directory.
//
// Usage:
//
//	go run ./docs/gen                 write the files
//	go run ./docs/gen -check          change nothing; exit 1 when a file is out of date
//	go run ./docs/gen -compare OLD    classify the changes from the snapshot OLD to
//	                                  docs/api/surface.json; exit 1 when a breaking change
//	                                  is not acknowledged in docs/api/breaking-changes.txt
//
// See docs/versioning.md for what the snapshot covers and how breaking changes are handled.
package main

//go:generate go run .

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	surfacePath = "docs/api/surface.json"
	ackPath     = "docs/api/breaking-changes.txt"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("gen", flag.ContinueOnError)
	fl.SetOutput(stderr)
	check := fl.Bool("check", false, "change nothing; exit 1 if a generated file is out of date")
	cmp := fl.String("compare", "", "classify the changes from this older snapshot to the current one, and exit 1 on an unacknowledged breaking change")
	against := fl.String("against", "", "with -compare: the newer snapshot (default "+surfacePath+")")
	ack := fl.String("ack", "", "with -compare: the acknowledgement file (default "+ackPath+")")
	rootFlag := fl.String("root", "", "repository root (default: found from the working directory)")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	root := *rootFlag
	if root == "" {
		var err error
		if root, err = findRoot(); err != nil {
			fmt.Fprintln(stderr, "gen:", err)
			return 1
		}
	}
	if *cmp != "" {
		newer := *against
		if newer == "" {
			newer = filepath.Join(root, surfacePath)
		}
		ackFile := *ack
		if ackFile == "" {
			ackFile = filepath.Join(root, ackPath)
		}
		return runCompare(*cmp, newer, ackFile, stdout, stderr)
	}
	files, err := generate(root)
	if err != nil {
		fmt.Fprintln(stderr, "gen:", err)
		return 1
	}
	stale := 0
	for _, rel := range keys(files) {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		old, err := os.ReadFile(abs)
		if err == nil && bytes.Equal(old, files[rel]) {
			continue
		}
		if *check {
			fmt.Fprintf(stderr, "gen: %s is out of date\n", rel)
			stale++
			continue
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			fmt.Fprintln(stderr, "gen:", err)
			return 1
		}
		if err := os.WriteFile(abs, files[rel], 0o644); err != nil {
			fmt.Fprintln(stderr, "gen:", err)
			return 1
		}
		fmt.Fprintf(stdout, "wrote %s\n", rel)
	}
	if stale > 0 {
		fmt.Fprintln(stderr, "gen: run `go run ./docs/gen` and commit the result; if the public surface changed, see docs/versioning.md")
		return 1
	}
	return 0
}

// generate returns every generated file by its slash-separated path under root.
func generate(root string) (map[string][]byte, error) {
	cmds, err := gatherCLI(root)
	if err != nil {
		return nil, err
	}
	s, err := build(root, cmds)
	if err != nil {
		return nil, err
	}
	snap, err := encode(s)
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{surfacePath: snap}
	toolsBody, err := renderTools(s)
	if err != nil {
		return nil, err
	}
	for _, p := range []struct{ path, block, body string }{
		{"docs/tools.md", "tools", toolsBody},
		{"docs/errors.md", "errors", renderErrors(s)},
		{"docs/configuration.md", "configuration", renderConfig(s)},
	} {
		page, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(p.path)))
		if err != nil {
			return nil, fmt.Errorf("%s: %w (the page's prose is hand-written; create it with the generated block's markers)", p.path, err)
		}
		b, err := splice(page, p.block, p.body)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.path, err)
		}
		out[p.path] = b
	}
	return out, nil
}

func readSurface(path string) (*Surface, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s Surface
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &s, nil
}

// readAck reads the acknowledged breaking changes: one change id per line; blank lines and
// lines starting with # are ignored.
func readAck(path string) (map[string]bool, error) {
	out := map[string]bool{}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out[line] = true
	}
	return out, sc.Err()
}

func runCompare(olderPath, newerPath, ackFile string, stdout, stderr io.Writer) int {
	older, err := readSurface(olderPath)
	if err != nil {
		fmt.Fprintln(stderr, "gen:", err)
		return 1
	}
	newer, err := readSurface(newerPath)
	if err != nil {
		fmt.Fprintln(stderr, "gen:", err)
		return 1
	}
	acked, err := readAck(ackFile)
	if err != nil {
		fmt.Fprintln(stderr, "gen:", err)
		return 1
	}
	changes := compare(older, newer)
	counts := map[Class]int{}
	var unacked []Change
	for _, c := range changes {
		counts[c.Class]++
		mark := ""
		if c.Class == Breaking {
			if acked[c.ID] {
				mark = " (acknowledged)"
			} else {
				unacked = append(unacked, c)
			}
		}
		fmt.Fprintf(stdout, "%-9s %s%s\n          id: %s\n", c.Class, c.Text, mark, c.ID)
	}
	fmt.Fprintf(stdout, "%d breaking, %d additive, %d other changes\n", counts[Breaking], counts[Additive], counts[Changed])
	if len(unacked) == 0 {
		return 0
	}
	ids := make([]string, 0, len(unacked))
	for _, c := range unacked {
		ids = append(ids, c.ID)
	}
	sort.Strings(ids)
	fmt.Fprintf(stderr, "\ngen: %d breaking change(s) not acknowledged. If they are intended, add these lines to %s\n"+
		"and describe them in CHANGELOG.md (see docs/versioning.md):\n\n%s\n", len(unacked), ackPath, strings.Join(ids, "\n"))
	return 1
}

// findRoot walks up from the working directory to the directory holding go.mod.
func findRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("no go.mod above the working directory; pass -root")
		}
		dir = parent
	}
}
