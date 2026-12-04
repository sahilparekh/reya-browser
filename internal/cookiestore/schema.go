package cookiestore

import (
	"strconv"
	"strings"
)

// column is one column of a CREATE TABLE statement.
type column struct {
	name  string
	typ   string // declared type, upper case
	rowid bool   // INTEGER PRIMARY KEY: the value is the row's rowid
	def   *value // DEFAULT literal, for rows written before ALTER TABLE ADD COLUMN
	// slot is the column's position in the stored record; -1 for a
	// VIRTUAL generated column, which is not stored.
	slot int
}

// tableDef is what parseCreateTable learns from a CREATE TABLE statement.
type tableDef struct {
	columns      []column
	withoutRowid bool
}

// index returns the position of the first column named one of names
// (case-insensitive), or -1.
func (t *tableDef) index(names ...string) int {
	for _, n := range names {
		for i, c := range t.columns {
			if strings.EqualFold(c.name, n) {
				return i
			}
		}
	}
	return -1
}

// sqlTokens splits SQL into identifiers/keywords, quoted identifiers,
// string literals, numbers and single punctuation characters.
func sqlTokens(s string) []string {
	var out []string
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '-' && i+1 < len(s) && s[i+1] == '-':
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			j := strings.Index(s[i+2:], "*/")
			if j < 0 {
				return out
			}
			i += j + 4
		case c == '"' || c == '`' || c == '\'' || c == '[':
			end := c
			if c == '[' {
				end = ']'
			}
			j := i + 1
			var b strings.Builder
			b.WriteByte(c)
			for j < len(s) {
				if s[j] == end {
					if end != ']' && j+1 < len(s) && s[j+1] == end { // doubled quote
						b.WriteByte(end)
						j += 2
						continue
					}
					break
				}
				b.WriteByte(s[j])
				j++
			}
			out = append(out, b.String())
			i = j + 1
		case isIdentByte(c):
			j := i
			for j < len(s) && isIdentByte(s[j]) {
				j++
			}
			out = append(out, s[i:j])
			i = j
		default:
			out = append(out, s[i:i+1])
			i++
		}
	}
	return out
}

func isIdentByte(c byte) bool {
	return c == '_' || c == '$' || c == '.' || c == '+' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// unquote strips SQL identifier quotes from a token.
func unquote(t string) string {
	if len(t) > 0 && (t[0] == '"' || t[0] == '`' || t[0] == '[' || t[0] == '\'') {
		return t[1:]
	}
	return t
}

// parseCreateTable reads the column list of a CREATE TABLE statement.
func parseCreateTable(sql string) (*tableDef, bool) {
	toks := sqlTokens(sql)
	open := -1
	for i, t := range toks {
		if t == "(" {
			open = i
			break
		}
	}
	if open < 0 {
		return nil, false
	}
	// Split the parenthesized list at top-level commas.
	var defs [][]string
	var cur []string
	depth := 0
	end := -1
	for i := open + 1; i < len(toks) && end < 0; i++ {
		t := toks[i]
		switch t {
		case "(":
			depth++
		case ")":
			if depth == 0 {
				end = i
				continue
			}
			depth--
		case ",":
			if depth == 0 {
				defs = append(defs, cur)
				cur = nil
				continue
			}
		}
		cur = append(cur, t)
	}
	if end < 0 {
		return nil, false
	}
	defs = append(defs, cur)
	td := &tableDef{}
	for i := end + 1; i+1 < len(toks); i++ {
		if strings.EqualFold(toks[i], "WITHOUT") && strings.EqualFold(toks[i+1], "ROWID") {
			td.withoutRowid = true
		}
	}
	pkCol := "" // the single column of a table-level PRIMARY KEY
	for _, d := range defs {
		if len(d) == 0 {
			continue
		}
		switch strings.ToUpper(d[0]) {
		case "CONSTRAINT", "PRIMARY", "UNIQUE", "CHECK", "FOREIGN":
			if c, ok := tablePrimaryKey(d); ok {
				pkCol = c
			}
			continue // a table constraint
		}
		c := column{name: unquote(d[0])}
		// The declared type is the run of plain words after the name, up
		// to the first constraint keyword.
		var typ []string
		j := 1
		for ; j < len(d); j++ {
			u := strings.ToUpper(d[j])
			if isConstraintWord(u) || d[j] == "(" {
				break
			}
			typ = append(typ, u)
		}
		c.typ = strings.Join(typ, " ")
		rest := d[j:]
		generated, stored := false, false
		depth := 0
		for k := 0; k < len(rest); k++ {
			switch rest[k] {
			case "(":
				depth++
				continue
			case ")":
				depth--
				continue
			}
			if depth > 0 {
				continue // inside a CHECK, DEFAULT or AS expression
			}
			u := strings.ToUpper(rest[k])
			switch {
			case u == "PRIMARY" && k+1 < len(rest) && strings.EqualFold(rest[k+1], "KEY"):
				desc := k+2 < len(rest) && strings.EqualFold(rest[k+2], "DESC")
				if c.typ == "INTEGER" && !desc {
					c.rowid = true
				}
			case u == "DEFAULT" && k+1 < len(rest):
				c.def = parseDefault(rest[k+1:])
			case u == "AS" && k+1 < len(rest) && rest[k+1] == "(":
				generated = true
			case u == "STORED":
				stored = true
			}
		}
		c.slot = 0
		if generated && !stored {
			c.slot = -1
		}
		td.columns = append(td.columns, c)
	}
	if pkCol != "" {
		for i := range td.columns {
			if strings.EqualFold(td.columns[i].name, pkCol) && td.columns[i].typ == "INTEGER" {
				td.columns[i].rowid = true
			}
		}
	}
	slot := 0
	for i := range td.columns {
		if td.withoutRowid {
			td.columns[i].rowid = false
		}
		if td.columns[i].slot >= 0 {
			td.columns[i].slot = slot
			slot++
		}
	}
	return td, true
}

// tablePrimaryKey returns the column of a table constraint
// "[CONSTRAINT name] PRIMARY KEY (col [COLLATE c] [ASC|DESC])" naming
// exactly one column. (A DESC here still makes an INTEGER column the rowid,
// unlike DESC in a column constraint.)
func tablePrimaryKey(d []string) (string, bool) {
	i := 0
	if strings.EqualFold(d[0], "CONSTRAINT") {
		i = 2
	}
	if i+3 >= len(d) || !strings.EqualFold(d[i], "PRIMARY") || !strings.EqualFold(d[i+1], "KEY") || d[i+2] != "(" {
		return "", false
	}
	col := unquote(d[i+3])
	for k := i + 4; k < len(d); k++ {
		switch {
		case d[k] == ")":
			return col, true
		case d[k] == ",":
			return "", false // several columns: no alias
		}
	}
	return "", false
}

func isConstraintWord(u string) bool {
	switch u {
	case "CONSTRAINT", "PRIMARY", "NOT", "NULL", "UNIQUE", "CHECK", "DEFAULT", "COLLATE", "REFERENCES", "GENERATED", "AS":
		return true
	}
	return false
}

// parseDefault reads a DEFAULT value: a literal (number, hex integer,
// string, NULL, TRUE/FALSE), optionally signed, parenthesised, or a CAST of
// one of those. Anything else (an expression SQLite would evaluate) gives nil.
func parseDefault(t []string) *value {
	v, _, ok := parseConst(t)
	if !ok {
		return nil
	}
	return &v
}

// parseConst parses a constant at the start of t and returns it with the
// number of tokens used.
func parseConst(t []string) (value, int, bool) {
	if len(t) == 0 {
		return value{}, 0, false
	}
	switch {
	case t[0] == "(":
		v, n, ok := parseConst(t[1:])
		if !ok || 1+n >= len(t) || t[1+n] != ")" {
			return value{}, 0, false
		}
		return v, n + 2, true
	case t[0] == "-" || t[0] == "+":
		v, n, ok := parseConst(t[1:])
		if !ok {
			return value{}, 0, false
		}
		if t[0] == "-" {
			switch v.kind {
			case kindInt:
				v.i = -v.i
			case kindFloat:
				v.f = -v.f
			default:
				return value{}, 0, false
			}
		}
		return v, n + 1, true
	case strings.EqualFold(t[0], "CAST"):
		// CAST ( const AS type )
		if len(t) < 2 || t[1] != "(" {
			return value{}, 0, false
		}
		v, n, ok := parseConst(t[2:])
		k := 2 + n
		if !ok || k >= len(t) || !strings.EqualFold(t[k], "AS") {
			return value{}, 0, false
		}
		var typ []string
		k++
		for k < len(t) && t[k] != ")" {
			typ = append(typ, strings.ToUpper(unquote(t[k])))
			k++
		}
		if k >= len(t) {
			return value{}, 0, false
		}
		return castConst(v, strings.Join(typ, " ")), k + 1, true
	}
	tok := t[0]
	switch u := strings.ToUpper(tok); {
	case u == "NULL":
		return value{kind: kindNull}, 1, true
	case u == "TRUE":
		return value{kind: kindInt, i: 1}, 1, true
	case u == "FALSE":
		return value{kind: kindInt, i: 0}, 1, true
	case tok[0] == '\'':
		return value{kind: kindText, b: []byte(tok[1:])}, 1, true
	case len(tok) > 2 && (strings.HasPrefix(tok, "0x") || strings.HasPrefix(tok, "0X")):
		// A hex literal is a 64-bit two's complement integer.
		u, err := strconv.ParseUint(tok[2:], 16, 64)
		if err != nil {
			return value{}, 0, false
		}
		return value{kind: kindInt, i: int64(u)}, 1, true
	}
	tok = strings.TrimPrefix(tok, "+") // "+5" is one token
	if !isNumberToken(tok) {
		return value{}, 0, false
	}
	if n, err := strconv.ParseInt(tok, 10, 64); err == nil {
		return value{kind: kindInt, i: n}, 1, true
	}
	if x, err := strconv.ParseFloat(tok, 64); err == nil {
		return value{kind: kindFloat, f: x}, 1, true
	}
	return value{}, 0, false
}

// isNumberToken reports whether tok is a plain decimal SQL number
// (strconv also accepts forms SQL does not, such as "Inf" or "0b1").
func isNumberToken(tok string) bool {
	if tok == "" || (tok[0] < '0' || tok[0] > '9') && tok[0] != '.' {
		return false
	}
	for _, c := range tok {
		if !(c >= '0' && c <= '9' || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-') {
			return false
		}
	}
	return true
}

// castConst applies CAST(v AS typ) for the type affinities SQLite knows.
func castConst(v value, typ string) value {
	switch {
	case strings.Contains(typ, "INT"):
		switch v.kind {
		case kindFloat:
			return value{kind: kindInt, i: int64(v.f)}
		case kindText, kindBlob:
			n, _ := strconv.ParseInt(strings.TrimSpace(string(v.b)), 10, 64)
			return value{kind: kindInt, i: n}
		}
	case strings.Contains(typ, "CHAR") || strings.Contains(typ, "CLOB") || strings.Contains(typ, "TEXT"):
		switch v.kind {
		case kindInt:
			return value{kind: kindText, b: []byte(strconv.FormatInt(v.i, 10))}
		case kindFloat:
			return value{kind: kindText, b: []byte(strconv.FormatFloat(v.f, 'g', -1, 64))}
		case kindBlob:
			v.kind = kindText
		}
	case strings.Contains(typ, "REAL") || strings.Contains(typ, "FLOA") || strings.Contains(typ, "DOUB"):
		switch v.kind {
		case kindInt:
			return value{kind: kindFloat, f: float64(v.i)}
		case kindText, kindBlob:
			x, _ := strconv.ParseFloat(strings.TrimSpace(string(v.b)), 64)
			return value{kind: kindFloat, f: x}
		}
	}
	return v
}
