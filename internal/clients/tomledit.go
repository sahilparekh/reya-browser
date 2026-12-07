package clients

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
)

// The TOML editor never writes the file out from a parsed form: it finds the text of one table
// ([mcp_servers.NAME] and its sub-tables) and changes only that, so comments, order and spacing
// elsewhere stay byte for byte. go-toml checks the file before and after.

// tomlSection is a table header and what follows it up to the next header.
type tomlSection struct {
	path       []string
	array      bool
	start      int // the start of the header's line
	headerEnd  int // after the header line's newline
	end        int // the start of the next header's line, or len(src)
	items      []tomlItem
	lastSignif int // after the last line in the section that is neither blank nor a comment
}

// tomlItem is one key = value line (the value may span lines).
type tomlItem struct {
	key              []string
	start            int // the start of the line
	valStart, valEnd int // the value, without a trailing comment
	end              int // after the newline that ends the item
}

type tomlScanner struct {
	src []byte
	i   int
}

var errNotTOML = errors.New("not valid TOML")

// scanTOML splits src into the root part (path nil) and its tables. It expects a file that
// go-toml has accepted, but fails cleanly on anything it does not follow.
func scanTOML(src []byte) ([]tomlSection, error) {
	s := &tomlScanner{src: src}
	cur := tomlSection{start: 0, headerEnd: 0}
	var out []tomlSection
	for s.i < len(src) {
		lineStart := s.i
		s.spaces()
		if s.i >= len(src) {
			break
		}
		switch c := src[s.i]; {
		case c == '\n':
			s.i++
		case c == '\r' && s.i+1 < len(src) && src[s.i+1] == '\n':
			s.i += 2
		case c == '#':
			s.toEOL()
		case c == '[':
			path, array, err := s.header()
			if err != nil {
				return nil, err
			}
			cur.end = lineStart
			out = append(out, cur)
			cur = tomlSection{path: path, array: array, start: lineStart}
			if err := s.endOfLine(); err != nil {
				return nil, err
			}
			cur.headerEnd = s.i
			cur.lastSignif = s.i
		default:
			key, err := s.key('=')
			if err != nil {
				return nil, err
			}
			s.i++ // '='
			s.spaces()
			it := tomlItem{key: key, start: lineStart, valStart: s.i}
			if err := s.value(&it); err != nil {
				return nil, err
			}
			cur.items = append(cur.items, it)
			cur.lastSignif = it.end
		}
	}
	cur.end = len(src)
	return append(out, cur), nil
}

func (s *tomlScanner) errorf(format string, args ...any) error {
	line := 1 + strings.Count(string(s.src[:min(s.i, len(s.src))]), "\n")
	return fmt.Errorf("%w: line %d: %s", errNotTOML, line, fmt.Sprintf(format, args...))
}

func (s *tomlScanner) spaces() {
	for s.i < len(s.src) && (s.src[s.i] == ' ' || s.src[s.i] == '\t') {
		s.i++
	}
}

func (s *tomlScanner) toEOL() {
	for s.i < len(s.src) && s.src[s.i] != '\n' {
		s.i++
	}
	if s.i < len(s.src) {
		s.i++
	}
}

// endOfLine accepts white space and a comment up to the end of the line.
func (s *tomlScanner) endOfLine() error {
	s.spaces()
	if s.i < len(s.src) && s.src[s.i] == '\r' {
		s.i++
	}
	if s.i >= len(s.src) {
		return nil
	}
	switch s.src[s.i] {
	case '\n':
		s.i++
		return nil
	case '#':
		s.toEOL()
		return nil
	}
	return s.errorf("unexpected %q", s.src[s.i])
}

// header reads [a.b] or [[a.b]] and returns the key path.
func (s *tomlScanner) header() ([]string, bool, error) {
	s.i++
	array := s.i < len(s.src) && s.src[s.i] == '['
	if array {
		s.i++
	}
	key, err := s.key(']')
	if err != nil {
		return nil, false, err
	}
	s.i++
	if array {
		if s.i >= len(s.src) || s.src[s.i] != ']' {
			return nil, false, s.errorf("expected ]]")
		}
		s.i++
	}
	return key, array, nil
}

func bareKeyChar(c byte) bool {
	return c == '_' || c == '-' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// key reads a dotted key up to stop ('=' or ']'), leaving s.i on stop.
func (s *tomlScanner) key(stop byte) ([]string, error) {
	var parts []string
	for {
		s.spaces()
		if s.i >= len(s.src) {
			return nil, s.errorf("unexpected end of file in a key")
		}
		switch c := s.src[s.i]; {
		case c == '"':
			start := s.i
			s.i++
			for s.i < len(s.src) && s.src[s.i] != '"' && s.src[s.i] != '\n' {
				if s.src[s.i] == '\\' {
					s.i++
				}
				s.i++
			}
			if s.i >= len(s.src) || s.src[s.i] != '"' {
				return nil, s.errorf("a quoted key that does not end")
			}
			s.i++
			var k string
			if err := json.Unmarshal(s.src[start:s.i], &k); err != nil {
				// An escape JSON does not know (\e, \xHH): not one of our keys anyway.
				k = string(s.src[start+1 : s.i-1])
			}
			parts = append(parts, k)
		case c == '\'':
			start := s.i + 1
			s.i++
			for s.i < len(s.src) && s.src[s.i] != '\'' && s.src[s.i] != '\n' {
				s.i++
			}
			if s.i >= len(s.src) || s.src[s.i] != '\'' {
				return nil, s.errorf("a quoted key that does not end")
			}
			parts = append(parts, string(s.src[start:s.i]))
			s.i++
		case bareKeyChar(c):
			start := s.i
			for s.i < len(s.src) && bareKeyChar(s.src[s.i]) {
				s.i++
			}
			parts = append(parts, string(s.src[start:s.i]))
		default:
			return nil, s.errorf("unexpected %q in a key", c)
		}
		s.spaces()
		if s.i >= len(s.src) {
			return nil, s.errorf("unexpected end of file in a key")
		}
		switch s.src[s.i] {
		case '.':
			s.i++
		case stop:
			return parts, nil
		default:
			return nil, s.errorf("unexpected %q in a key", s.src[s.i])
		}
	}
}

// value reads a value, which may span lines inside brackets or multi-line strings, and the
// rest of its last line.
func (s *tomlScanner) value(it *tomlItem) error {
	depth := 0
	it.valEnd = s.i
	for s.i < len(s.src) {
		c := s.src[s.i]
		switch {
		case c == '\n':
			s.i++
			if depth == 0 {
				it.end = s.i
				return nil
			}
			continue
		case c == ' ' || c == '\t' || c == '\r':
			s.i++
			continue
		case c == '#':
			for s.i < len(s.src) && s.src[s.i] != '\n' {
				s.i++
			}
			continue
		case c == '"' || c == '\'':
			if err := s.str(c); err != nil {
				return err
			}
		case c == '[' || c == '{':
			depth++
			s.i++
		case c == ']' || c == '}':
			depth--
			s.i++
		default:
			s.i++
		}
		if depth == 0 {
			it.valEnd = s.i
		}
	}
	if depth != 0 {
		return s.errorf("a value that does not end")
	}
	it.end = s.i
	return nil
}

// str skips a string that starts with quote q: basic or literal, single- or multi-line.
func (s *tomlScanner) str(q byte) error {
	triple := strings.Repeat(string(q), 3)
	if strings.HasPrefix(string(s.src[s.i:min(s.i+3, len(s.src))]), triple) {
		s.i += 3
		for s.i < len(s.src) {
			if q == '"' && s.src[s.i] == '\\' {
				s.i += 2
				continue
			}
			if strings.HasPrefix(string(s.src[s.i:min(s.i+3, len(s.src))]), triple) {
				s.i += 3
				// Up to two more quotes belong to the string.
				for k := 0; k < 2 && s.i < len(s.src) && s.src[s.i] == q; k++ {
					s.i++
				}
				return nil
			}
			s.i++
		}
		return s.errorf("a multi-line string that does not end")
	}
	s.i++
	for s.i < len(s.src) && s.src[s.i] != '\n' {
		if q == '"' && s.src[s.i] == '\\' {
			s.i += 2
			continue
		}
		if s.src[s.i] == q {
			s.i++
			return nil
		}
		s.i++
	}
	return s.errorf("a string that does not end")
}

// tomlQuote writes s as a TOML string: a literal string ('…') when that needs no escaping and s
// has a backslash or a double quote (so a Windows path reads as it is), else a basic string.
func tomlQuote(s string) string {
	plainLiteral := !strings.ContainsAny(s, "'\n\r") && utf8.ValidString(s)
	for _, r := range s {
		if r < 0x20 && r != '\t' || r == 0x7f {
			plainLiteral = false
		}
	}
	if plainLiteral && strings.ContainsAny(s, `\"`) {
		return "'" + s + "'"
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func tomlArray(list []string) string {
	q := make([]string, len(list))
	for i, s := range list {
		q[i] = tomlQuote(s)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// tomlServers is where Codex keeps MCP servers.
const tomlServers = "mcp_servers"

func samePath(a, b []string) bool {
	return len(a) == len(b) && (len(a) == 0 || reflect.DeepEqual(a, b))
}

func hasPrefix(p, prefix []string) bool {
	return len(p) >= len(prefix) && samePath(p[:len(prefix)], prefix)
}

// decodeTOML parses a whole file.
func decodeTOML(src []byte) (map[string]any, error) {
	m := map[string]any{}
	if err := toml.Unmarshal(src, &m); err != nil {
		return nil, fmt.Errorf("%w: %v", errNotTOML, err)
	}
	return m, nil
}

// tomlEntry returns the decoded entry name under [mcp_servers], if the file has one.
func tomlEntry(src []byte, name string) (map[string]any, bool, error) {
	m, err := decodeTOML(src)
	if err != nil {
		return nil, false, err
	}
	servers, ok := m[tomlServers].(map[string]any)
	if !ok {
		return nil, false, nil
	}
	e, ok := servers[name]
	if !ok {
		return nil, false, nil
	}
	em, ok := e.(map[string]any)
	if !ok {
		return nil, true, fmt.Errorf("%s.%s is not a table", tomlServers, name)
	}
	return em, true, nil
}

// ourSections are the sections of [mcp_servers.NAME] and its sub-tables.
func ourSections(secs []tomlSection, name string) (main *tomlSection, all []tomlSection) {
	table := []string{tomlServers, name}
	for i := range secs {
		if secs[i].path != nil && hasPrefix(secs[i].path, table) {
			all = append(all, secs[i])
			if len(secs[i].path) == 2 && !secs[i].array {
				main = &secs[i]
			}
		}
	}
	return main, all
}

// tomlSet makes [mcp_servers.NAME] hold command and args. A missing table is added at the end of
// the file; in an existing one only those two keys change.
func tomlSet(src []byte, name, command string, args []string) ([]byte, error) {
	before, err := decodeTOML(src)
	if err != nil {
		return nil, err
	}
	secs, err := scanTOML(src)
	if err != nil {
		return nil, err
	}
	main, _ := ourSections(secs, name)
	_, exists, _ := tomlEntry(src, name)
	switch {
	case main == nil && exists:
		return nil, fmt.Errorf("[%s.%s] is written in a form this program does not edit (an inline table or dotted keys); change it by hand", tomlServers, name)
	case main == nil:
		table := "[" + tomlServers + "." + tomlKey(name) + "]\n" +
			"command = " + tomlQuote(command) + "\n" +
			"args = " + tomlArray(args) + "\n"
		out := string(src)
		switch {
		case len(strings.TrimSpace(out)) == 0:
			out = table
		case strings.HasSuffix(out, "\n"):
			out += "\n" + table
		default:
			out += "\n\n" + table
		}
		return verifyTOML(before, []byte(out), name, command, args)
	}
	out := src
	values := []struct{ key, text string }{{"command", tomlQuote(command)}, {"args", tomlArray(args)}}
	for i, v := range values {
		secs, err := scanTOML(out)
		if err != nil {
			return nil, err
		}
		main, _ := ourSections(secs, name)
		var found, prev *tomlItem
		for j := range main.items {
			if samePath(main.items[j].key, []string{v.key}) {
				found = &main.items[j]
			}
			if i > 0 && samePath(main.items[j].key, []string{values[i-1].key}) {
				prev = &main.items[j]
			}
		}
		switch {
		case found != nil:
			if string(out[found.valStart:found.valEnd]) != v.text {
				out = splice(out, found.valStart, found.valEnd, v.text)
			}
		default:
			at := main.headerEnd
			if prev != nil {
				at = prev.end
			}
			line := v.key + " = " + v.text + "\n"
			if at > 0 && out[at-1] != '\n' {
				line = "\n" + line
			}
			out = splice(out, at, at, line)
		}
	}
	return verifyTOML(before, out, name, command, args)
}

// tomlKey quotes a key when it is not bare.
func tomlKey(k string) string {
	for i := 0; i < len(k); i++ {
		if !bareKeyChar(k[i]) {
			return tomlQuote(k)
		}
	}
	return k
}

// tomlRemove takes [mcp_servers.NAME] and its sub-tables out.
func tomlRemove(src []byte, name string) ([]byte, error) {
	before, err := decodeTOML(src)
	if err != nil {
		return nil, err
	}
	secs, err := scanTOML(src)
	if err != nil {
		return nil, err
	}
	_, all := ourSections(secs, name)
	_, exists, _ := tomlEntry(src, name)
	if len(all) == 0 {
		if exists {
			return nil, fmt.Errorf("[%s.%s] is written in a form this program does not edit (an inline table or dotted keys); remove it by hand", tomlServers, name)
		}
		return src, nil
	}
	out := src
	// From the last section back, so earlier offsets stay valid.
	for i := len(all) - 1; i >= 0; i-- {
		sec := all[i]
		s, e := sec.start, sec.lastSignif
		if e < sec.headerEnd {
			e = sec.headerEnd
		}
		before, after := string(out[:s]), string(out[e:])
		if strings.HasSuffix(before, "\n\n") && (after == "" || strings.HasPrefix(after, "\n") || strings.HasPrefix(after, "\r\n")) {
			s--
		}
		out = splice(out, s, e, "")
	}
	after, err := decodeTOML(out)
	if err != nil {
		return nil, fmt.Errorf("the edited file would not be valid (%v); nothing changed", err)
	}
	dropEntry(before, name)
	dropEmptyServers(before)
	dropEmptyServers(after)
	if !reflect.DeepEqual(before, after) {
		return nil, errors.New("removing the table would change other settings; nothing changed")
	}
	return out, nil
}

// dropEntry deletes mcp_servers.NAME from a decoded file.
func dropEntry(m map[string]any, name string) {
	if servers, ok := m[tomlServers].(map[string]any); ok {
		delete(servers, name)
	}
}

// dropEmptyServers deletes an empty mcp_servers table, so a file with an empty [mcp_servers]
// header compares equal to one without it.
func dropEmptyServers(m map[string]any) {
	if s, ok := m[tomlServers].(map[string]any); ok && len(s) == 0 {
		delete(m, tomlServers)
	}
}

// verifyTOML checks an edited file: it parses, the entry holds what was asked, and nothing else
// differs from before.
func verifyTOML(before map[string]any, out []byte, name, command string, args []string) ([]byte, error) {
	after, err := decodeTOML(out)
	if err != nil {
		return nil, fmt.Errorf("the edited file would not be valid (%v); nothing changed", err)
	}
	e, _, err := tomlEntry(out, name)
	if err != nil {
		return nil, err
	}
	gotArgs, _ := e["args"].([]any)
	want := make([]any, len(args))
	for i, a := range args {
		want[i] = a
	}
	if e["command"] != command || !reflect.DeepEqual(gotArgs, want) && !(len(gotArgs) == 0 && len(want) == 0) {
		return nil, errors.New("the edited file would not hold the entry as intended; nothing changed")
	}
	// Apart from command and args of the entry, everything decodes as before.
	strip := func(m map[string]any) {
		if s, ok := m[tomlServers].(map[string]any); ok {
			if e, ok := s[name].(map[string]any); ok {
				delete(e, "command")
				delete(e, "args")
				if len(e) == 0 {
					delete(s, name)
				}
			}
		}
		dropEmptyServers(m)
	}
	strip(before)
	strip(after)
	if !reflect.DeepEqual(before, after) {
		return nil, errors.New("the edit would change other settings; nothing changed")
	}
	return out, nil
}
