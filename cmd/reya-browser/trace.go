package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/runtime"
)

const traceUsage = `Usage: reya-browser trace list [--json]
       reya-browser trace log SESSION [--last N] [--json]
       reya-browser trace export SESSION [--out FILE] [--bodies] [--no-thumbs] [--no-dom]
       reya-browser trace dom SESSION [on|off] [--json]

The action log: every command an agent sent to a session, with what it targeted, how it ended
and the address before and after, masked like everything the agent sees.

list    the recordings kept (newest first), live ones included
log     a session's entries (by id or name; the newest recording of that name)
export  write a trace archive (.zip): the action log, its screenshots, the network log and the
        session's events. With the background service running it is asked, so a live session's
        network log and events are included (--bodies adds text response bodies); otherwise the
        archive is built from the files on disk, with the network log saved when the session
        ended. A DOM recording is included as dom/<tab>.jsonl (rrweb events) unless --no-dom.
dom     show, or turn on or off, the DOM recording of a running session (needs the background
        service). record.visual = "dom" or "both" turns it on for every new session; agents
        cannot turn it on or off. The dashboard's session page replays it.

Recordings live under <data>/recordings and are deleted after record.retention_days.

Exit codes: 0 done, 1 failed, 2 usage error.
`

func runTrace(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(stdout, traceUsage)
		return 0
	}
	verb := args[0]
	fs := flag.NewFlagSet("trace "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, traceUsage) }
	jsonOut, last, out, bodies, noThumbs, noDOM := new(bool), new(int), new(string), new(bool), new(bool), new(bool)
	switch verb {
	case "list":
		fs.BoolVar(jsonOut, "json", false, "print JSON")
	case "log":
		fs.BoolVar(jsonOut, "json", false, "print one JSON entry per line")
		fs.IntVar(last, "last", 0, "only the last N entries (0: all)")
	case "export":
		fs.StringVar(out, "out", "", "file to write (default: <name>-<time>"+record.TraceExt+" here)")
		fs.BoolVar(bodies, "bodies", false, "include text response bodies (a live session only)")
		fs.BoolVar(noThumbs, "no-thumbs", false, "leave the screenshots out")
		fs.BoolVar(noDOM, "no-dom", false, "leave the DOM recording out")
	case "dom":
		fs.BoolVar(jsonOut, "json", false, "print JSON")
	default:
		fmt.Fprintf(stderr, "reya-browser trace: unknown command %q\n", verb)
		fmt.Fprint(stderr, traceUsage)
		return 2
	}
	pos, err := parseInterleaved(fs, args[1:])
	if err != nil {
		return usageCode(err)
	}
	want := 1
	if verb == "list" {
		want = 0
	}
	if verb == "dom" && len(pos) == 2 && (pos[1] == "on" || pos[1] == "off" || pos[1] == "status") {
		want = 2
	}
	if len(pos) != want || *last < 0 {
		fmt.Fprint(stderr, traceUsage)
		return 2
	}
	cmd := "trace " + verb
	loaded, dirs, code := loadForService(cmd, stderr)
	if code != 0 {
		return 1
	}
	if verb == "dom" {
		set := ""
		if len(pos) == 2 && pos[1] != "status" {
			set = pos[1]
		}
		return traceDOM(loaded.Config, dirs, pos[0], set, *jsonOut, stdout, stderr)
	}
	// The files on disk were masked when they were written; reading them needs neither the
	// vault nor the service.
	st, err := record.Open(record.Options{Root: runtime.RecordingsDir(dirs), ReadOnly: true})
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser %s: %v\n", cmd, err)
		return 1
	}
	defer st.Close()
	switch verb {
	case "list":
		return traceList(st, *jsonOut, stdout)
	case "log":
		return traceLog(st, pos[0], *last, *jsonOut, stdout, stderr)
	}
	return traceExport(st, loaded.Config, dirs, pos[0], *out, *bodies, !*noThumbs, !*noDOM, stdout, stderr)
}

func traceList(st *record.Store, jsonOut bool, stdout io.Writer) int {
	list := st.List()
	if jsonOut {
		if list == nil {
			list = []record.Meta{}
		}
		b, _ := json.MarshalIndent(map[string]any{"recordings": list}, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return 0
	}
	if len(list) == 0 {
		fmt.Fprintln(stdout, "no recordings")
		return 0
	}
	for _, m := range list {
		state := "open"
		if m.Ended != nil {
			state = "ended " + m.Ended.Local().Format("2006-01-02 15:04")
		}
		name := m.Name
		if name == "" {
			name = "-"
		}
		extra := ""
		if m.Limited {
			extra += " · size limit reached"
		}
		if m.Network {
			extra += " · network log"
		}
		fmt.Fprintf(stdout, "%s  %-16s %s  %d entries, %s · %s%s\n", m.Session, name,
			m.Created.Local().Format("2006-01-02 15:04"), m.Entries, sizeText(m.Bytes), state, extra)
	}
	return 0
}

func traceLog(st *record.Store, ref string, last int, jsonOut bool, stdout, stderr io.Writer) int {
	q := record.Query{Last: last}
	var after int64
	for {
		q.After = after
		pg, err := st.Read(ref, q)
		if err != nil {
			fmt.Fprintf(stderr, "reya-browser trace log: %v\n", err)
			return 1
		}
		if jsonOut {
			enc := json.NewEncoder(stdout)
			enc.SetEscapeHTML(false)
			for _, e := range pg.Entries {
				_ = enc.Encode(e)
			}
		} else {
			if len(pg.Entries) == 0 && after == 0 {
				fmt.Fprintln(stdout, "no actions logged")
			}
			for i := range pg.Entries {
				fmt.Fprintln(stdout, pg.Entries[i].Line())
			}
		}
		if !pg.More || pg.Next <= after {
			return 0
		}
		after = pg.Next
	}
}

func traceExport(st *record.Store, cfg config.Config, dirs config.Dirs, ref, out string, bodies, thumbs, dom bool, stdout, stderr io.Writer) int {
	m, ok := st.Find(ref)
	if !ok {
		fmt.Fprintf(stderr, "reya-browser trace export: there is no recording of session %q\n", ref)
		return 1
	}
	if out == "" {
		name := m.Name
		if name == "" {
			name = m.Session
		}
		out = record.SafeName(name) + "-" + time.Now().Format("20060102-150405") + record.TraceExt
	}
	if !strings.HasSuffix(strings.ToLower(out), ".zip") {
		fmt.Fprintln(stderr, "reya-browser trace export: the file name must end in .zip")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	c := newController(cfg, dirs)
	if c.running() {
		n, err := exportFromService(ctx, c, m.Session, out, bodies, thumbs, dom)
		if err != nil {
			fmt.Fprintf(stderr, "reya-browser trace export: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "wrote %s (%s)\n", out, sizeText(n))
		return 0
	}
	if bodies {
		fmt.Fprintln(stderr, "reya-browser trace export: --bodies needs the background service and a session that still runs; the saved network log is used as it is")
	}
	man, n, err := st.ExportFile(ctx, m.Session, out, record.ExportOptions{
		NoThumbs: !thumbs, NoDOM: !dom, MaxBytes: int64(cfg.Record.ExportMaxMB) << 20, Version: version})
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser trace export: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "wrote %s (%s): %d actions, %d screenshots, %d requests", out, sizeText(n),
		man.Contents.Actions, man.Contents.Thumbs, man.Contents.Network)
	if man.Contents.DOMTabs > 0 {
		fmt.Fprintf(stdout, ", %d DOM events of %d tabs", man.Contents.DOMEvents, man.Contents.DOMTabs)
	}
	fmt.Fprintln(stdout)
	for _, note := range man.Notes {
		fmt.Fprintln(stdout, "note:", note)
	}
	return 0
}

// exportFromService asks the running service for the trace and writes it to out, which must not
// exist yet.
func exportFromService(ctx context.Context, c *controller, id, out string, bodies, thumbs, dom bool) (int64, error) {
	tok, err := tokenFor(c.cfg.Server.OperatorToken, c.paths.OperatorTokenFile, "server.operator_token_file", false, false)
	if err != nil {
		return 0, err
	}
	q := url.Values{"bodies": {strconv.FormatBool(bodies)}, "thumbs": {strconv.FormatBool(thumbs)}, "dom": {strconv.FormatBool(dom)}}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/v1/sessions/"+url.PathEscape(id)+"/export?"+q.Encode(), nil)
	if err != nil {
		return 0, err
	}
	hr.Header.Set("Authorization", "Bearer "+tok)
	hc := *c.hc
	hc.Timeout = 0 // ctx bounds it; a large trace takes a while
	res, err := hc.Do(hr)
	if err != nil {
		return 0, fmt.Errorf("the service did not answer: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		var env struct {
			Error *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
				Hint    string `json:"hint"`
			} `json:"error"`
		}
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		if json.Unmarshal(raw, &env) == nil && env.Error != nil {
			msg := env.Error.Code + ": " + env.Error.Message
			if env.Error.Hint != "" {
				msg += " " + env.Error.Hint
			}
			return 0, errors.New(msg)
		}
		return 0, fmt.Errorf("the service answered %s", res.Status)
	}
	f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return 0, fmt.Errorf("%s already exists; it is not overwritten", out)
		}
		return 0, err
	}
	n, err := io.Copy(f, res.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && res.ContentLength >= 0 && n != res.ContentLength {
		err = errors.New("the trace was cut off")
	}
	if err != nil {
		_ = os.Remove(out)
		return 0, err
	}
	return n, nil
}

func sizeText(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// traceDOM shows a running session's DOM recording, or turns it on or off (set "on" or "off"),
// through the background service.
func traceDOM(cfg config.Config, dirs config.Dirs, ref, set string, jsonOut bool, stdout, stderr io.Writer) int {
	c := newController(cfg, dirs)
	if !c.running() {
		fmt.Fprintln(stderr, "reya-browser trace dom: the background service is not running; DOM recording is turned on for a running session")
		return 1
	}
	tok, err := tokenFor(c.cfg.Server.OperatorToken, c.paths.OperatorTokenFile, "server.operator_token_file", false, false)
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser trace dom: %v\n", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	method, body := http.MethodGet, io.Reader(nil)
	if set != "" {
		method, body = http.MethodPost, strings.NewReader(`{"dom":`+strconv.FormatBool(set == "on")+`}`)
	}
	hr, err := http.NewRequestWithContext(ctx, method, "http://localhost/v1/sessions/"+url.PathEscape(ref)+"/recording", body)
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser trace dom: %v\n", err)
		return 1
	}
	hr.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		hr.Header.Set("Content-Type", "application/json")
	}
	res, err := c.hc.Do(hr)
	if err != nil {
		fmt.Fprintf(stderr, "reya-browser trace dom: the service did not answer: %v\n", err)
		return 1
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var env struct {
		Data  *runtime.DOMRecording `json:"data"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Hint    string `json:"hint"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &env) != nil || env.Data == nil {
		if env.Error != nil {
			msg := env.Error.Code + ": " + env.Error.Message
			if env.Error.Hint != "" {
				msg += " " + env.Error.Hint
			}
			fmt.Fprintf(stderr, "reya-browser trace dom: %s\n", msg)
		} else {
			fmt.Fprintf(stderr, "reya-browser trace dom: the service answered %s\n", res.Status)
		}
		return 1
	}
	d := env.Data
	if jsonOut {
		b, _ := json.MarshalIndent(d, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return 0
	}
	state := "off"
	switch {
	case d.Limited:
		state = "off (reached record.dom_max_mb)"
	case d.On && d.Suspended:
		state = "on, suspended for a private pause"
	case d.On:
		state = "on"
	}
	fmt.Fprintf(stdout, "%s: DOM recording %s; %d events in %d batches, %s stored", d.Session, state, d.Events, d.Batches, sizeText(d.Bytes))
	if d.Dropped > 0 {
		fmt.Fprintf(stdout, ", %d dropped", d.Dropped)
	}
	fmt.Fprintln(stdout)
	return 0
}
