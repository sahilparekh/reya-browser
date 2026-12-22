package runtime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/vault"
)

// A password an agent types as plain text is no stored secret: the agent knows it, and nothing
// it is shown hides it. What the service keeps is another matter: the action log, the DOM
// recording, the network log saved with them and the traces and scripts made from them outlive
// the task and are read by others. There such a text is hidden like a secret, from the moment
// it is typed until the recording takes no more entries (see page.WithPasswordSink).

// PlainPasswordName is the name such a text is labelled with: [secret:typed].
const PlainPasswordName = "typed"

// plainPasswordLinger is how long after its session a typed password is still hidden: longer
// than a late command may still be added to the log (record.lateWindow).
const plainPasswordLinger = 2 * time.Minute

// logWords are words every recording is full of: its labels, its placeholders, its own fields
// and what it says of a password field. As a password one of them protects nothing, and hiding
// it everywhere would garble every entry, so it is hidden only where it was typed (the call's
// arguments).
var logWords = map[string]bool{"secret": true, "typed": true, "totp": true, "password": true, "text": true, "value": true,
	"target": true, "targets": true, "type": true, "name": true, "role": true, "label": true, "textbox": true, "input": true,
	"tool": true, "fill": true, "click": true, "open": true, "batch": true, "action": true, "args": true, "session": true,
	"source": true, "caller": true, "parent": true, "step": true, "steps": true, "replay": true, "error": true, "code": true,
	"message": true, "result": true, "data": true, "locators": true, "notes": true, "true": true, "false": true, "null": true,
	"http": true, "https": true, "event": true, "events": true, "node": true, "attributes": true, "timestamp": true}

// NotePassword tells the service of a text an agent types into a password field. Placeholders
// in it are left to their secrets.
func (rt *Session) NotePassword(text string) {
	parts, err := vault.ParsePlaceholders(text)
	if err != nil {
		parts = []vault.Part{{Kind: vault.PartLiteral, Text: text}}
	}
	for _, p := range parts {
		if p.Kind == vault.PartLiteral && !logWords[strings.ToLower(p.Text)] {
			rt.svc.passwords.add(rt.passwordOwner(), PlainPasswordName, p.Text)
		}
	}
}

// passwordOwner keys the session's typed passwords: by the runtime, since a session that is
// restarted keeps its id.
func (rt *Session) passwordOwner() string { return fmt.Sprintf("%s/%p", rt.id, rt) }

// dropPasswords forgets the session's typed passwords once nothing more is logged for it.
func (rt *Session) dropPasswords() {
	time.AfterFunc(plainPasswordLinger, func() { rt.svc.passwords.drop(rt.passwordOwner()) })
}

// maskPasswords hides typed passwords in every string of a JSON document that is about to be
// kept. Numbers stay as they are, so the document stays one.
func (s *Service) maskPasswords(b []byte) []byte {
	t := s.passwords.table.Load()
	if t.Len() == 0 || bytes.Equal(t.MaskBytes(b), b) {
		return b
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return t.MaskBytes(b)
	}
	var walk func(any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case string:
			return t.MaskString(x)
		case []any:
			for i := range x {
				x[i] = walk(x[i])
			}
		case map[string]any:
			for k := range x {
				x[k] = walk(x[k])
			}
		}
		return v
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if enc.Encode(walk(v)) != nil {
		return t.MaskBytes(b)
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}
