package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func baseSurface() *Surface {
	return &Surface{
		API: 1, ClientHeader: "X-Reya-Client",
		Tools: []Tool{{Name: "click", Title: "Click", Description: "Click.", Annotations: Annotations{Idempotent: true},
			InputSchema: json.RawMessage(`{"type":"object","properties":{"target":{"type":"string"},` +
				`"button":{"type":"string","enum":["left","right"]},"count":{"type":"integer","minimum":1,"maximum":3},` +
				`"steps":{"type":"array","items":{"type":"object","properties":{"tool":{"type":"string"}},"required":["tool"]}}},` +
				`"required":["target"]}`)}},
		Envelope:   []Object{{Name: "Result", Fields: []Field{{Name: "ok", Type: "boolean", Required: true}}}},
		ErrorCodes: []ErrorCode{{Code: "ELEMENT_NOT_FOUND", Status: 200}},
		Events:     Events{Envelope: []string{"seq"}, Webhook: []string{"session.ready"}, WebhookDefault: []string{"session.ready"}, WebhookTest: "webhook.test"},
		Routes:     []Route{{Pattern: "/v1/{tool}", Methods: map[string]string{"POST": "agent"}}},
		Config:     []ConfigKey{{Key: "sessions.max", Type: "integer", Default: "4", Env: []string{"REYA_BROWSER_SESSIONS_MAX"}}},
		CLI:        []Command{{Command: "start", Flags: []string{"timeout"}, ExitCodes: []int{0, 1, 2}}},
	}
}

func clone(t *testing.T, s *Surface) *Surface {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var c Surface
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	return &c
}

func classes(changes []Change) map[string]Class {
	m := map[string]Class{}
	for _, c := range changes {
		m[c.ID] = c.Class
	}
	return m
}

func TestCompareClassifies(t *testing.T) {
	cases := []struct {
		name   string
		edit   func(s *Surface)
		id     string
		expect Class
	}{
		{"tool removed", func(s *Surface) { s.Tools = nil }, "tool:click:removed", Breaking},
		{"tool added", func(s *Surface) { s.Tools = append(s.Tools, Tool{Name: "hover", InputSchema: json.RawMessage(`{}`)}) }, "tool:hover:added", Additive},
		{"argument removed", func(s *Surface) {
			s.Tools[0].InputSchema = json.RawMessage(`{"type":"object","properties":{"button":{"type":"string","enum":["left","right"]},"count":{"type":"integer","minimum":1,"maximum":3},"steps":{"type":"array","items":{"type":"object","properties":{"tool":{"type":"string"}},"required":["tool"]}}}}`)
		}, "tool:click:arg:target:removed", Breaking},
		{"argument type changed", func(s *Surface) {
			s.Tools[0].InputSchema = bytes.Replace(s.Tools[0].InputSchema, []byte(`"target":{"type":"string"}`), []byte(`"target":{"type":"integer"}`), 1)
		}, "tool:click:arg:target:type", Breaking},
		{"argument widened", func(s *Surface) {
			s.Tools[0].InputSchema = bytes.Replace(s.Tools[0].InputSchema, []byte(`"target":{"type":"string"}`), []byte(`"target":{"type":["string","integer"]}`), 1)
		}, "tool:click:arg:target:type", Additive},
		{"new required argument", func(s *Surface) {
			s.Tools[0].InputSchema = bytes.Replace(s.Tools[0].InputSchema, []byte(`"required":["target"]}`), []byte(`"required":["target","x"]}`), 1)
			s.Tools[0].InputSchema = bytes.Replace(s.Tools[0].InputSchema, []byte(`"target":{"type":"string"}`), []byte(`"target":{"type":"string"},"x":{"type":"string"}`), 1)
		}, "tool:click:arg:x:added-required", Breaking},
		{"new optional argument", func(s *Surface) {
			s.Tools[0].InputSchema = bytes.Replace(s.Tools[0].InputSchema, []byte(`"target":{"type":"string"}`), []byte(`"target":{"type":"string"},"x":{"type":"string"}`), 1)
		}, "tool:click:arg:x:added", Additive},
		{"enum value removed", func(s *Surface) {
			s.Tools[0].InputSchema = bytes.Replace(s.Tools[0].InputSchema, []byte(`["left","right"]`), []byte(`["left"]`), 1)
		}, "tool:click:arg:button:enum", Breaking},
		{"enum value added", func(s *Surface) {
			s.Tools[0].InputSchema = bytes.Replace(s.Tools[0].InputSchema, []byte(`["left","right"]`), []byte(`["left","right","middle"]`), 1)
		}, "tool:click:arg:button:enum:added", Additive},
		{"range narrowed", func(s *Surface) {
			s.Tools[0].InputSchema = bytes.Replace(s.Tools[0].InputSchema, []byte(`"maximum":3`), []byte(`"maximum":2`), 1)
		}, "tool:click:arg:count:range", Breaking},
		{"nested member removed", func(s *Surface) {
			s.Tools[0].InputSchema = bytes.Replace(s.Tools[0].InputSchema, []byte(`"properties":{"tool":{"type":"string"}},"required":["tool"]`), []byte(`"properties":{}`), 1)
		}, "tool:click:arg:steps[].tool:removed", Breaking},
		{"idempotent hint lost", func(s *Surface) { s.Tools[0].Annotations.Idempotent = false }, "tool:click:hints", Breaking},
		{"description changed", func(s *Surface) { s.Tools[0].Description = "Click it." }, "tool:click:description", Changed},
		{"result field removed", func(s *Surface) { s.Envelope[0].Fields = nil }, "result:Result.ok:removed", Breaking},
		{"result field optional", func(s *Surface) { s.Envelope[0].Fields[0].Required = false }, "result:Result.ok:optional", Breaking},
		{"error code removed", func(s *Surface) { s.ErrorCodes = nil }, "error:ELEMENT_NOT_FOUND:removed", Breaking},
		{"error status changed", func(s *Surface) { s.ErrorCodes[0].Status = 404 }, "error:ELEMENT_NOT_FOUND:status", Breaking},
		{"error code added", func(s *Surface) { s.ErrorCodes = append(s.ErrorCodes, ErrorCode{Code: "NEW", Status: 200}) }, "error:NEW:added", Additive},
		{"webhook event removed", func(s *Surface) { s.Events.Webhook = nil }, "webhook-event:session.ready:removed", Breaking},
		{"experimental event removed", func(s *Surface) { s.Events.InCode = nil }, "", ""},
		{"route removed", func(s *Surface) { s.Routes = nil }, "route:/v1/{tool}:removed", Breaking},
		{"route credential changed", func(s *Surface) { s.Routes[0].Methods["POST"] = "operator" }, "route:POST /v1/{tool}:credential", Breaking},
		{"route method added", func(s *Surface) { s.Routes[0].Methods["GET"] = "agent" }, "route:GET /v1/{tool}:added", Additive},
		{"config key removed", func(s *Surface) { s.Config = nil }, "config:sessions.max:removed", Breaking},
		{"config type changed", func(s *Surface) { s.Config[0].Type = "string" }, "config:sessions.max:type", Breaking},
		{"config default changed", func(s *Surface) { s.Config[0].Default = "8" }, "config:sessions.max:default", Breaking},
		{"config key added", func(s *Surface) { s.Config = append(s.Config, ConfigKey{Key: "x.y", Type: "string"}) }, "config:x.y:added", Additive},
		{"command removed", func(s *Surface) { s.CLI = nil }, "cli:start:removed", Breaking},
		{"flag removed", func(s *Surface) { s.CLI[0].Flags = nil }, "cli:start:flag:timeout:removed", Breaking},
		{"flag added", func(s *Surface) { s.CLI[0].Flags = append(s.CLI[0].Flags, "wait") }, "cli:start:flag:wait:added", Additive},
		{"exit code removed", func(s *Surface) { s.CLI[0].ExitCodes = []int{0, 1} }, "cli:start:exit:2:removed", Breaking},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := baseSurface()
			old.Events.InCode = []string{"tab.opened"}
			cur := clone(t, old)
			tc.edit(cur)
			got := classes(compare(old, cur))
			if tc.id == "" {
				for id, c := range got {
					if c == Breaking {
						t.Errorf("unexpected breaking change %s", id)
					}
				}
				return
			}
			if got[tc.id] != tc.expect {
				t.Errorf("change %s: got class %q, want %q (all: %v)", tc.id, got[tc.id], tc.expect, got)
			}
		})
	}
}

func TestCompareSameIsEmpty(t *testing.T) {
	s := baseSurface()
	if ch := compare(s, clone(t, s)); len(ch) != 0 {
		t.Errorf("identical snapshots differ: %v", ch)
	}
}

func TestRunCompareNeedsAcknowledgement(t *testing.T) {
	dir := t.TempDir()
	old := baseSurface()
	cur := clone(t, old)
	cur.Config = nil
	write := func(name string, s *Surface) string {
		b, err := encode(s)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	oldPath, curPath := write("old.json", old), write("cur.json", cur)
	ack := filepath.Join(dir, "ack.txt")
	var out, errOut bytes.Buffer
	if code := runCompare(oldPath, curPath, ack, &out, &errOut); code != 1 {
		t.Fatalf("an unacknowledged breaking change passed: %d\n%s", code, out.String())
	}
	if !strings.Contains(errOut.String(), "config:sessions.max:removed") {
		t.Errorf("the refusal does not name the change id:\n%s", errOut.String())
	}
	if err := os.WriteFile(ack, []byte("# intended\nconfig:sessions.max:removed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := runCompare(oldPath, curPath, ack, &out, &errOut); code != 0 {
		t.Fatalf("an acknowledged breaking change failed: %d\n%s", code, errOut.String())
	}
}

func TestFlagsAndExitCodesFromHelp(t *testing.T) {
	text := "Usage: reya-browser trace list [--json]\n       reya-browser trace export SESSION [--out FILE] [--bodies]\n\n" +
		"export  write a trace archive; --bodies adds bodies, unless --no-dom\n\nExit codes: 0 done, 1 failed, 2 usage error.\n"
	if got := strings.Join(flagsIn(text, "trace export", "export"), ","); got != "bodies,out" {
		t.Errorf("flags of a shared help text: %s", got)
	}
	own := "Usage: reya-browser start [flags]\n\nFlags:\n  -timeout duration\n    \thow long (mention --other here)\n"
	if got := strings.Join(flagsIn(own, "start", ""), ","); got != "timeout" {
		t.Errorf("flags of a command's own help: %s", got)
	}
	if got := exitCodesIn(text); len(got) != 3 || got[2] != 2 {
		t.Errorf("exit codes: %v", got)
	}
	seg := usageSegment("service install [--allow-root] | uninstall | status [--json]", "service status")
	if seg != "status [--json]" {
		t.Errorf("usage segment: %q", seg)
	}
}
