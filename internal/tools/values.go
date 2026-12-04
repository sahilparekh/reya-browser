package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"

	"github.com/google/jsonschema-go/jsonschema"
)

// FillValue is the value given for one form field in `fill`. It is a string (text, date, an option
// label or value, a radio label), a boolean (checkbox or switch), or a list of strings (multi-select
// options, or file paths for a file input). A JSON number is accepted as text, exactly as written
// (3.50 stays "3.50").
type FillValue struct {
	kind  fillKind
	str   string
	b     bool
	items []string
}

type fillKind uint8

const (
	fillUnset fillKind = iota
	fillString
	fillBool
	fillList
)

// StringValue returns a FillValue holding text.
func StringValue(s string) FillValue { return FillValue{kind: fillString, str: s} }

// BoolValue returns a FillValue holding a checkbox state.
func BoolValue(b bool) FillValue { return FillValue{kind: fillBool, b: b} }

// ListValue returns a FillValue holding several options or file paths.
func ListValue(items ...string) FillValue {
	return FillValue{kind: fillList, items: append([]string(nil), items...)}
}

// String returns the text and whether the value is a string.
func (v FillValue) String() (string, bool) { return v.str, v.kind == fillString }

// Bool returns the boolean and whether the value is a boolean.
func (v FillValue) Bool() (bool, bool) { return v.b, v.kind == fillBool }

// List returns the strings and whether the value is a list.
func (v FillValue) List() ([]string, bool) {
	return append([]string(nil), v.items...), v.kind == fillList
}

// IsZero reports whether no value was given.
func (v FillValue) IsZero() bool { return v.kind == fillUnset }

// MarshalJSON encodes the value in its JSON form (string, boolean or array).
func (v FillValue) MarshalJSON() ([]byte, error) {
	switch v.kind {
	case fillString:
		return json.Marshal(v.str)
	case fillBool:
		return json.Marshal(v.b)
	case fillList:
		if v.items == nil {
			return []byte("[]"), nil
		}
		return json.Marshal(v.items)
	default:
		return []byte("null"), nil
	}
}

// UnmarshalJSON accepts a string, a boolean or an array of strings.
func (v *FillValue) UnmarshalJSON(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	switch x := raw.(type) {
	case json.Number:
		*v = StringValue(x.String())
	case nil:
		*v = FillValue{}
	case string:
		*v = StringValue(x)
	case bool:
		*v = BoolValue(x)
	case []any:
		items := make([]string, 0, len(x))
		for _, it := range x {
			s, ok := it.(string)
			if !ok {
				return errors.New("a list value must contain only strings")
			}
			items = append(items, s)
		}
		*v = ListValue(items...)
	default:
		return errors.New("value must be a string, a number, a boolean or a list of strings")
	}
	return nil
}

// Field is one entry of [FieldList]: a target (an @ref or selector) and the value to set.
type Field struct {
	Target string
	Value  FillValue
}

// FieldList is `fill`'s fields object, {target: value, …}, kept in the order the agent wrote it:
// fields are filled in that order and filling stops at the first error.
type FieldList []Field

// Get returns the value for target.
func (l FieldList) Get(target string) (FillValue, bool) {
	for _, f := range l {
		if f.Target == target {
			return f.Value, true
		}
	}
	return FillValue{}, false
}

// MarshalJSON encodes the list as a JSON object, in order.
func (l FieldList) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range l {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(f.Target)
		if err != nil {
			return nil, err
		}
		v, err := f.Value.MarshalJSON()
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// UnmarshalJSON decodes a JSON object, keeping member order. Duplicate targets are rejected.
func (l *FieldList) UnmarshalJSON(b []byte) error {
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		*l = nil
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return errors.New("fields must be an object of {target: value}")
	}
	out := FieldList{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := tok.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		if _, dup := out.Get(key); dup {
			return fmt.Errorf("fields lists %q twice", key)
		}
		var v FillValue
		if err := v.UnmarshalJSON(raw); err != nil {
			return fmt.Errorf("fields[%q]: %w", key, err)
		}
		out = append(out, Field{Target: key, Value: v})
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	*l = out
	return nil
}

// Since is `console`'s since: an event cursor, or "nav" for everything since the last navigation.
type Since struct {
	cursor int64
	nav    bool
}

// SinceCursor returns a Since holding an event cursor.
func SinceCursor(c int64) Since { return Since{cursor: c} }

// SinceNav returns a Since meaning "since the last navigation".
func SinceNav() Since { return Since{nav: true} }

// Cursor returns the cursor and whether the value is a cursor.
func (s Since) Cursor() (int64, bool) { return s.cursor, !s.nav }

// Nav reports whether the value means "since the last navigation".
func (s Since) Nav() bool { return s.nav }

// IsZero reports whether the value is the zero cursor.
func (s Since) IsZero() bool { return !s.nav && s.cursor == 0 }

// MarshalJSON encodes a cursor as a number and nav as "nav".
func (s Since) MarshalJSON() ([]byte, error) {
	if s.nav {
		return []byte(`"nav"`), nil
	}
	return []byte(strconv.FormatInt(s.cursor, 10)), nil
}

// UnmarshalJSON accepts a non-negative integer or "nav".
func (s *Since) UnmarshalJSON(b []byte) error {
	var str string
	if err := json.Unmarshal(b, &str); err == nil {
		if str != "nav" {
			return fmt.Errorf("since must be a cursor or \"nav\", got %q", str)
		}
		*s = SinceNav()
		return nil
	}
	var f float64
	if err := json.Unmarshal(b, &f); err != nil || f < 0 || f != float64(int64(f)) {
		return errors.New("since must be a non-negative integer cursor or \"nav\"")
	}
	*s = SinceCursor(int64(f))
	return nil
}

// typeSchemas overrides schema inference for types whose JSON form differs from their Go shape.
func typeSchemas() map[reflect.Type]*jsonschema.Schema {
	return map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[FillValue](): fillValueSchema(),
		reflect.TypeFor[FieldList](): {
			Type:                 "object",
			AdditionalProperties: fillValueSchema(),
		},
		reflect.TypeFor[Since](): {Types: []string{"integer", "string"}},
	}
}

func fillValueSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		Types: []string{"string", "number", "boolean", "array"},
		Items: &jsonschema.Schema{Type: "string"},
	}
}
