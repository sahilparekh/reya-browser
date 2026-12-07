package clients

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"unicode/utf8"
)

// The JSON editor changes one member of a settings file in place and leaves every other byte as
// it was: the order of keys, the spacing, and in files that allow them (jsonc) comments and
// trailing commas. It parses the file into a tree of byte ranges, edits text at those ranges,
// and parses the result again before it is written.

// jnode is a parsed JSON value: its byte range and, for objects and arrays, its parts.
type jnode struct {
	kind       byte // '{', '[', '"', or 'v' for a number, true, false or null
	start, end int  // src[start:end] is the value
	members    []jmember
	elems      []jnode
}

// jmember is one member of an object.
type jmember struct {
	key      string
	keyStart int
	val      jnode
	comma    int // the comma after the value, or -1
}

type jparser struct {
	src   []byte
	pos   int
	jsonc bool
}

// errNotJSON wraps every parse failure.
var errNotJSON = errors.New("not valid JSON")

// parseJSON parses src, which holds one value (an empty or blank file is an error: callers
// treat it as a new file). With jsonc, comments (// and /* */) and trailing commas are allowed.
func parseJSON(src []byte, jsonc bool) (jnode, error) {
	p := &jparser{src: src, jsonc: jsonc}
	if bytes.HasPrefix(src, []byte("\xef\xbb\xbf")) {
		p.pos = 3
	}
	if err := p.space(); err != nil {
		return jnode{}, err
	}
	n, err := p.value(0)
	if err != nil {
		return jnode{}, err
	}
	if err := p.space(); err != nil {
		return jnode{}, err
	}
	if p.pos != len(src) {
		return jnode{}, p.errorf("unexpected %q after the value", p.src[p.pos])
	}
	return n, nil
}

func (p *jparser) errorf(format string, args ...any) error {
	line := 1 + bytes.Count(p.src[:min(p.pos, len(p.src))], []byte("\n"))
	return fmt.Errorf("%w: line %d: %s", errNotJSON, line, fmt.Sprintf(format, args...))
}

// space skips white space and, with jsonc, comments.
func (p *jparser) space() error {
	for p.pos < len(p.src) {
		switch c := p.src[p.pos]; {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			p.pos++
		case c == '/' && p.pos+1 < len(p.src) && (p.src[p.pos+1] == '/' || p.src[p.pos+1] == '*'):
			if !p.jsonc {
				return p.errorf("a comment, which this file may not hold")
			}
			if p.src[p.pos+1] == '/' {
				i := bytes.IndexByte(p.src[p.pos:], '\n')
				if i < 0 {
					p.pos = len(p.src)
				} else {
					p.pos += i
				}
				continue
			}
			i := bytes.Index(p.src[p.pos+2:], []byte("*/"))
			if i < 0 {
				return p.errorf("a comment that does not end")
			}
			p.pos += 2 + i + 2
		default:
			return nil
		}
	}
	return nil
}

const maxDepth = 200

func (p *jparser) value(depth int) (jnode, error) {
	if depth > maxDepth {
		return jnode{}, p.errorf("nested too deeply")
	}
	if p.pos >= len(p.src) {
		return jnode{}, p.errorf("unexpected end of file")
	}
	start := p.pos
	switch c := p.src[p.pos]; {
	case c == '{':
		return p.object(depth)
	case c == '[':
		return p.array(depth)
	case c == '"':
		if err := p.str(); err != nil {
			return jnode{}, err
		}
		return jnode{kind: '"', start: start, end: p.pos}, nil
	case c == '-' || (c >= '0' && c <= '9'):
		for p.pos < len(p.src) && strings.IndexByte("+-.eE0123456789", p.src[p.pos]) >= 0 {
			p.pos++
		}
		if !json.Valid(p.src[start:p.pos]) {
			return jnode{}, p.errorf("bad number %q", p.src[start:p.pos])
		}
		return jnode{kind: 'v', start: start, end: p.pos}, nil
	default:
		for _, lit := range []string{"true", "false", "null"} {
			if bytes.HasPrefix(p.src[p.pos:], []byte(lit)) {
				p.pos += len(lit)
				return jnode{kind: 'v', start: start, end: p.pos}, nil
			}
		}
		return jnode{}, p.errorf("unexpected %q", c)
	}
}

func (p *jparser) str() error {
	start := p.pos
	p.pos++
	for p.pos < len(p.src) {
		switch c := p.src[p.pos]; {
		case c == '\\':
			p.pos += 2
		case c == '"':
			p.pos++
			if !json.Valid(p.src[start:p.pos]) {
				return p.errorf("bad string")
			}
			return nil
		case c < 0x20:
			return p.errorf("a control character in a string")
		default:
			p.pos++
		}
	}
	return p.errorf("a string that does not end")
}

func (p *jparser) object(depth int) (jnode, error) {
	n := jnode{kind: '{', start: p.pos}
	p.pos++
	for {
		if err := p.space(); err != nil {
			return n, err
		}
		if p.pos >= len(p.src) {
			return n, p.errorf("an object that does not end")
		}
		if p.src[p.pos] == '}' {
			if len(n.members) > 0 && n.members[len(n.members)-1].comma >= 0 && !p.jsonc {
				return n, p.errorf("a trailing comma, which this file may not hold")
			}
			p.pos++
			n.end = p.pos
			return n, nil
		}
		if len(n.members) > 0 && n.members[len(n.members)-1].comma < 0 {
			return n, p.errorf("expected , or } in an object")
		}
		if p.src[p.pos] != '"' {
			return n, p.errorf("expected a key in an object")
		}
		m := jmember{keyStart: p.pos, comma: -1}
		if err := p.str(); err != nil {
			return n, err
		}
		if err := json.Unmarshal(p.src[m.keyStart:p.pos], &m.key); err != nil {
			return n, p.errorf("bad key")
		}
		if err := p.space(); err != nil {
			return n, err
		}
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return n, p.errorf("expected : after a key")
		}
		p.pos++
		if err := p.space(); err != nil {
			return n, err
		}
		v, err := p.value(depth + 1)
		if err != nil {
			return n, err
		}
		m.val = v
		if err := p.space(); err != nil {
			return n, err
		}
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			m.comma = p.pos
			p.pos++
		}
		n.members = append(n.members, m)
	}
}

func (p *jparser) array(depth int) (jnode, error) {
	n := jnode{kind: '[', start: p.pos}
	p.pos++
	comma := true // a value may follow
	trailing := false
	for {
		if err := p.space(); err != nil {
			return n, err
		}
		if p.pos >= len(p.src) {
			return n, p.errorf("an array that does not end")
		}
		if p.src[p.pos] == ']' {
			if trailing && !p.jsonc {
				return n, p.errorf("a trailing comma, which this file may not hold")
			}
			p.pos++
			n.end = p.pos
			return n, nil
		}
		if !comma {
			return n, p.errorf("expected , or ] in an array")
		}
		v, err := p.value(depth + 1)
		if err != nil {
			return n, err
		}
		n.elems = append(n.elems, v)
		if err := p.space(); err != nil {
			return n, err
		}
		comma, trailing = false, false
		if p.pos < len(p.src) && p.src[p.pos] == ',' {
			comma, trailing = true, true
			p.pos++
		}
	}
}

// member returns the last member named key (the one a JSON reader keeps), or nil.
func (n *jnode) member(key string) *jmember {
	for i := len(n.members) - 1; i >= 0; i-- {
		if n.members[i].key == key {
			return &n.members[i]
		}
	}
	return nil
}

// plain writes n as strict JSON, without comments or trailing commas.
func plain(src []byte, n jnode, b *bytes.Buffer) {
	switch n.kind {
	case '{':
		b.WriteByte('{')
		for i, m := range n.members {
			if i > 0 {
				b.WriteByte(',')
			}
			k, _ := json.Marshal(m.key)
			b.Write(k)
			b.WriteByte(':')
			plain(src, m.val, b)
		}
		b.WriteByte('}')
	case '[':
		b.WriteByte('[')
		for i, e := range n.elems {
			if i > 0 {
				b.WriteByte(',')
			}
			plain(src, e, b)
		}
		b.WriteByte(']')
	default:
		b.Write(src[n.start:n.end])
	}
}

// decoded is n as a Go value (map[string]any, []any, string, float64, bool or nil).
func decoded(src []byte, n jnode) any {
	var b bytes.Buffer
	plain(src, n, &b)
	var v any
	_ = json.Unmarshal(b.Bytes(), &v)
	return v
}

// normal is v as JSON would read it back, for comparing with a decoded value.
func normal(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// field is one key of a server entry and the value this program gives it.
type field struct {
	Key   string
	Value any
}

// object is an ordered JSON object.
type object []field

func (o object) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(f.Key)
		b.Write(k)
		b.WriteByte(':')
		v, err := marshal(f.Value)
		if err != nil {
			return nil, err
		}
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// marshal is json.Marshal without HTML escaping.
func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// render writes v indented as the file is: continuation lines start with prefix, each level
// adds unit. An empty unit means a file written on one line: v is written compactly.
func render(v any, prefix, unit string) string {
	raw, _ := marshal(v)
	if unit == "" {
		return string(raw)
	}
	var b bytes.Buffer
	_ = json.Indent(&b, raw, prefix, unit)
	return b.String()
}

// indentUnit guesses the file's indentation step: a tab, or the smallest indent of a line; ""
// for a file written on one line.
func indentUnit(src []byte) string {
	if t := bytes.TrimSpace(src); len(t) > 2 && !bytes.Contains(t, []byte("\n")) {
		return ""
	}
	best := 0
	for _, line := range strings.Split(string(src), "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed == "" || len(trimmed) == len(line) {
			continue
		}
		lead := line[:len(line)-len(trimmed)]
		if strings.HasPrefix(lead, "\t") {
			return "\t"
		}
		if best == 0 || len(lead) < best {
			best = len(lead)
		}
	}
	if best == 0 {
		best = 2
	}
	return strings.Repeat(" ", best)
}

func lineStart(src []byte, i int) int { return bytes.LastIndexByte(src[:i], '\n') + 1 }

// lineIndent is the white space that starts the line holding src[i].
func lineIndent(src []byte, i int) string {
	s := lineStart(src, i)
	e := s
	for e < len(src) && (src[e] == ' ' || src[e] == '\t') {
		e++
	}
	return string(src[s:e])
}

// onlySpaceBefore reports whether nothing but white space precedes src[i] on its line.
func onlySpaceBefore(src []byte, i int) bool {
	return len(bytes.TrimLeft(src[lineStart(src, i):i], " \t")) == 0
}

// splice replaces src[s:e] with text.
func splice(src []byte, s, e int, text string) []byte {
	out := make([]byte, 0, len(src)-(e-s)+len(text))
	out = append(out, src[:s]...)
	out = append(out, text...)
	return append(out, src[e:]...)
}

// insertMember adds "key": value as the last member of the object o.
func insertMember(src []byte, o jnode, key string, value any) []byte {
	unit := indentUnit(src)
	objIndent := lineIndent(src, o.start)
	indent := objIndent + unit
	if len(o.members) > 0 {
		last := o.members[len(o.members)-1]
		if onlySpaceBefore(src, last.keyStart) {
			indent = lineIndent(src, last.keyStart)
		}
	}
	k, _ := marshal(key)
	if unit == "" {
		// A file on one line stays on one line.
		text := string(k) + ":" + render(value, "", "")
		if len(o.members) > 0 {
			last := o.members[len(o.members)-1]
			if last.comma < 0 {
				text = "," + text
			}
			return splice(src, o.end-1, o.end-1, text)
		}
		return splice(src, o.start+1, o.start+1, text)
	}
	text := "\n" + indent + string(k) + ": " + render(value, indent, unit)
	closeAt := o.end - 1
	// After the last thing inside the object (a value, a comma or a comment).
	p := closeAt
	for p > o.start+1 && strings.IndexByte(" \t\r\n", src[p-1]) >= 0 {
		p--
	}
	if !bytes.Contains(src[p:closeAt], []byte("\n")) {
		text += "\n" + objIndent
		// The object closed on the line of its last content: what was between them goes.
		out := splice(src, p, closeAt, text)
		return addComma(out, o)
	}
	return addComma(splice(src, p, p, text), o)
}

// addComma puts a comma after the last member of o when it has none (its position precedes
// every edit insertMember made, so it is still valid).
func addComma(src []byte, o jnode) []byte {
	if len(o.members) == 0 {
		return src
	}
	last := o.members[len(o.members)-1]
	if last.comma >= 0 {
		return src
	}
	return splice(src, last.val.end, last.val.end, ",")
}

// removeMember takes member i out of the object o, with its separator.
func removeMember(src []byte, o jnode, i int) []byte {
	m := o.members[i]
	if i > 0 && onlySpaceBefore(src, m.keyStart) {
		// The member's own lines go; comments on the line before stay.
		prev := o.members[i-1]
		e := m.val.end
		if m.comma >= 0 {
			e = m.comma + 1
		}
		rest := e
		for rest < len(src) && (src[rest] == ' ' || src[rest] == '\t' || src[rest] == '\r') {
			rest++
		}
		if rest == len(src) || src[rest] == '\n' {
			e = min(rest+1, len(src))
		}
		out := splice(src, lineStart(src, m.keyStart), e, "")
		if i == len(o.members)-1 && m.comma < 0 {
			// The previous member is now the last: its comma goes too.
			out = splice(out, prev.comma, prev.comma+1, "")
		}
		return out
	}
	if i > 0 {
		prev := o.members[i-1]
		return splice(src, prev.comma, m.val.end, "")
	}
	s, e := m.keyStart, m.val.end
	if m.comma >= 0 {
		e = m.comma + 1
	}
	if onlySpaceBefore(src, s) {
		rest := e
		for rest < len(src) && (src[rest] == ' ' || src[rest] == '\t' || src[rest] == '\r') {
			rest++
		}
		if rest == len(src) || src[rest] == '\n' {
			s = lineStart(src, s)
			e = min(rest+1, len(src))
		}
	}
	return splice(src, s, e, "")
}

// replaceValue puts value in place of n, indented as the line it starts on.
func replaceValue(src []byte, n jnode, value any) []byte {
	return splice(src, n.start, n.end, render(value, lineIndent(src, n.start), indentUnit(src)))
}

// jsonShape is how a client's JSON file holds MCP servers: an object under Container (a path of
// keys from the top), one member per server name.
type jsonShape struct {
	Container []string
	JSONC     bool
}

// jsonEntry returns the decoded entry name, if the file has one.
func jsonEntry(src []byte, sh jsonShape, name string) (any, bool, error) {
	if len(bytes.TrimSpace(src)) == 0 {
		return nil, false, nil
	}
	root, err := parseJSON(src, sh.JSONC)
	if err != nil {
		return nil, false, err
	}
	n := root
	for _, k := range sh.Container {
		if n.kind != '{' {
			return nil, false, fmt.Errorf("%w: %q is not an object", errNotJSON, k)
		}
		m := n.member(k)
		if m == nil {
			return nil, false, nil
		}
		n = m.val
	}
	if n.kind != '{' {
		return nil, false, fmt.Errorf("%w: %q is not an object", errNotJSON, strings.Join(sh.Container, "."))
	}
	m := n.member(name)
	if m == nil {
		return nil, false, nil
	}
	return decoded(src, m.val), true, nil
}

// locate parses src and follows path from the top; it returns the node reached and how many
// keys of path exist.
func locate(src []byte, sh jsonShape, path []string) (jnode, int, error) {
	n, err := parseJSON(src, sh.JSONC)
	if err != nil {
		return n, 0, err
	}
	for i, k := range path {
		if n.kind != '{' {
			return n, i, fmt.Errorf("%w: %q is not an object", errNotJSON, strings.Join(path[:i], "."))
		}
		m := n.member(k)
		if m == nil {
			return n, i, nil
		}
		n = m.val
	}
	return n, len(path), nil
}

// jsonSet makes the entry name hold the fields: a missing entry is added whole; in an existing
// object only these fields change (other keys, such as env, stay).
func jsonSet(src []byte, sh jsonShape, name string, fields object) ([]byte, error) {
	out, err := jsonSetText(src, sh, name, fields)
	if err != nil {
		return nil, err
	}
	return out, jsonVerify(src, out, sh, name, fields)
}

func jsonSetText(src []byte, sh jsonShape, name string, fields object) ([]byte, error) {
	if len(bytes.TrimSpace(src)) == 0 {
		src = []byte("{}\n")
	}
	path := append(append([]string{}, sh.Container...), name)
	n, depth, err := locate(src, sh, path)
	if err != nil {
		return nil, err
	}
	if depth < len(path) {
		if n.kind != '{' {
			return nil, fmt.Errorf("%w: %q is not an object", errNotJSON, strings.Join(path[:depth], "."))
		}
		// Build the missing part from the inside out.
		var v any = fields
		for i := len(path) - 1; i > depth; i-- {
			v = object{{Key: path[i], Value: v}}
		}
		return check(insertMember(src, n, path[depth], v), sh)
	}
	if n.kind != '{' {
		return check(replaceValue(src, n, fields), sh)
	}
	for _, f := range fields {
		n, _, err := locate(src, sh, path)
		if err != nil {
			return nil, err
		}
		m := n.member(f.Key)
		switch {
		case m == nil:
			src = insertMember(src, n, f.Key, f.Value)
		case !reflect.DeepEqual(decoded(src, m.val), normal(f.Value)):
			src = replaceValue(src, m.val, f.Value)
		}
	}
	return check(src, sh)
}

// jsonRemove takes the entry name out (every copy of it, should the file repeat the key).
func jsonRemove(src []byte, sh jsonShape, name string) ([]byte, error) {
	out, err := jsonRemoveText(src, sh, name)
	if err != nil {
		return nil, err
	}
	return out, jsonVerify(src, out, sh, name, nil)
}

func jsonRemoveText(src []byte, sh jsonShape, name string) ([]byte, error) {
	for {
		n, depth, err := locate(src, sh, sh.Container)
		if err != nil {
			return nil, err
		}
		if depth < len(sh.Container) || n.kind != '{' {
			return check(src, sh)
		}
		i := -1
		for j := len(n.members) - 1; j >= 0; j-- {
			if n.members[j].key == name {
				i = j
				break
			}
		}
		if i < 0 {
			return check(src, sh)
		}
		src = removeMember(src, n, i)
	}
}

// check parses an edited file again, so a mistake is never written.
func check(src []byte, sh jsonShape) ([]byte, error) {
	if _, err := parseJSON(src, sh.JSONC); err != nil {
		return nil, fmt.Errorf("the edited file would not be valid (%v); nothing changed", err)
	}
	if !utf8.Valid(src) {
		return nil, errors.New("the edited file would not be valid UTF-8; nothing changed")
	}
	return src, nil
}

// jsonVerify checks that an edit changed nothing but the entry: with the entry's own fields (or,
// for a removal, the whole entry) taken out of both, the files decode the same. With fields, the
// entry must also hold them.
func jsonVerify(before, after []byte, sh jsonShape, name string, fields object) error {
	decode := func(src []byte) (any, error) {
		if len(bytes.TrimSpace(src)) == 0 {
			return map[string]any{}, nil
		}
		n, err := parseJSON(src, sh.JSONC)
		if err != nil {
			return nil, err
		}
		return decoded(src, n), nil
	}
	b, err := decode(before)
	if err != nil {
		return err
	}
	a, err := decode(after)
	if err != nil {
		return err
	}
	if fields != nil {
		got, _ := dig(a, append(append([]string{}, sh.Container...), name)).(map[string]any)
		for _, f := range fields {
			if !reflect.DeepEqual(got[f.Key], normal(f.Value)) {
				return errors.New("the edited file would not hold the entry as intended; nothing changed")
			}
		}
	}
	strip := func(v any) {
		path := sh.Container
		parents := []map[string]any{}
		cur := v
		for _, k := range path {
			m, ok := cur.(map[string]any)
			if !ok {
				return
			}
			parents = append(parents, m)
			cur = m[k]
		}
		servers, ok := cur.(map[string]any)
		if !ok {
			return
		}
		if e, ok := servers[name].(map[string]any); ok && fields != nil {
			for _, f := range fields {
				delete(e, f.Key)
			}
			if len(e) == 0 {
				delete(servers, name)
			}
		} else {
			delete(servers, name)
		}
		// Containers left empty count as absent.
		for i := len(path) - 1; i >= 0; i-- {
			if c, ok := parents[i][path[i]].(map[string]any); ok && len(c) == 0 {
				delete(parents[i], path[i])
			} else {
				break
			}
		}
	}
	strip(b)
	strip(a)
	if !reflect.DeepEqual(a, b) {
		return errors.New("the edit would change other settings; nothing changed")
	}
	return nil
}

// dig follows path through decoded objects.
func dig(v any, path []string) any {
	for _, k := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}
