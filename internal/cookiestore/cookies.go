package cookiestore

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// ErrNoDatabase means the profile has no cookie database (it never stored
// a cookie, or the path is not a browser profile).
var ErrNoDatabase = errors.New("cookiestore: no cookie database in this profile")

// ErrUnsupported means the database is SQLite but not a cookie store this
// package understands (no cookies table, or a table layout it cannot map).
var ErrUnsupported = errors.New("cookiestore: unsupported cookie database layout")

// MaxDatabaseSize caps the database file read into memory.
const MaxDatabaseSize = 512 << 20

// SameSite is a cookie's SameSite attribute.
type SameSite string

// SameSite values.
const (
	SameSiteUnspecified SameSite = "unspecified"
	SameSiteNone        SameSite = "none"
	SameSiteLax         SameSite = "lax"
	SameSiteStrict      SameSite = "strict"
)

// ValueState says what is known about a cookie's value.
type ValueState string

// Value states.
const (
	// ValuePlain: the value was stored unencrypted.
	ValuePlain ValueState = "plain"
	// ValueDecrypted: a key decrypted it.
	ValueDecrypted ValueState = "decrypted"
	// ValueEncrypted: it is encrypted and no decryption was asked for.
	ValueEncrypted ValueState = "encrypted"
	// ValueUndecryptable: it is encrypted and no key decrypted it.
	ValueUndecryptable ValueState = "undecryptable"
	// ValueConflicting: the row holds both a plain and an encrypted value.
	// The browser refuses to load such a row, so neither is returned.
	ValueConflicting ValueState = "conflicting"
)

// Value holds a cookie value. It never prints, logs or marshals its
// content: fmt verbs, slog and encoding/json all show "[redacted]". Only
// Reveal returns it, and only when the read asked for values.
//
// The redaction does not rest on the methods alone: the text sits two
// pointers deep behind unexported types. Where fmt cannot call a method (an
// unexported field of the caller's struct) it prints the first pointer as
// an address; where it prints a pointer with a verb that does not fit
// (%s of a *T inside a slice) it follows one pointer and then prints the
// second as an address. Either way the text is never reached.
type Value struct {
	box *secretBox
}

// secretBox points at the text of a Value.
type secretBox struct{ text *secretText }

// secretText holds the text.
type secretText struct{ s string }

// newValue returns a present Value holding s.
func newValue(s string) Value { return Value{box: &secretBox{text: &secretText{s: s}}} }

const redacted = "[redacted]"

// Reveal returns the value and whether it is present (it is only when the
// read was made with Options.Values and the value could be read).
func (v Value) Reveal() (string, bool) {
	if v.box == nil || v.box.text == nil {
		return "", false
	}
	return v.box.text.s, true
}

// Present reports whether the value was read.
func (v Value) Present() bool { return v.box != nil }

// String implements fmt.Stringer without the value.
func (v Value) String() string { return redacted }

// GoString implements fmt.GoStringer without the value.
func (v Value) GoString() string { return redacted }

// Format implements fmt.Formatter: every verb prints "[redacted]".
func (v Value) Format(f fmt.State, _ rune) { io.WriteString(f, redacted) }

// LogValue implements slog.LogValuer without the value.
func (v Value) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalJSON implements json.Marshaler without the value.
func (v Value) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }

// MarshalText implements encoding.TextMarshaler without the value.
func (v Value) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// Cookie is one stored cookie. Its Value is redacted unless revealed.
type Cookie struct {
	// Host is the stored host key: "example.com" for a host-only cookie,
	// ".example.com" for a domain cookie (sent to subdomains too).
	Host       string     `json:"host"`
	Name       string     `json:"name"`
	Path       string     `json:"path"`
	Value      Value      `json:"-"`
	State      ValueState `json:"value_state"`
	Secure     bool       `json:"secure"`
	HTTPOnly   bool       `json:"http_only"`
	SameSite   SameSite   `json:"same_site"`
	Expires    time.Time  `json:"expires,omitzero"` // zero for a session cookie
	Session    bool       `json:"session"`
	Persistent bool       `json:"persistent"`
	Priority   string     `json:"priority,omitempty"` // low, medium, high
	// PartitionKey is the top-level site of a partitioned cookie; empty
	// for an unpartitioned one.
	PartitionKey      string    `json:"partition_key,omitempty"`
	CrossSiteAncestor bool      `json:"cross_site_ancestor,omitempty"`
	SourceScheme      string    `json:"source_scheme,omitempty"` // unset, non-secure, secure
	SourcePort        int       `json:"source_port,omitempty"`   // -1 unknown
	Created           time.Time `json:"created,omitzero"`
	LastAccess        time.Time `json:"last_access,omitzero"`
	LastUpdate        time.Time `json:"last_update,omitzero"`
	DecryptedWith     string    `json:"decrypted_with,omitempty"` // the Key.Name that worked
}

// cookieView is a Cookie without its value, for printing.
type cookieView struct {
	Host, Name, Path    string
	Value               string
	State               ValueState
	Secure, HTTPOnly    bool
	SameSite            SameSite
	Expires             time.Time
	Session, Persistent bool
	Priority            string
	PartitionKey        string
	CrossSiteAncestor   bool
	SourceScheme        string
	SourcePort          int
	Created, LastAccess time.Time
	LastUpdate          time.Time
	DecryptedWith       string
}

func (c Cookie) view() cookieView {
	return cookieView{Host: c.Host, Name: c.Name, Path: c.Path, Value: redacted, State: c.State, Secure: c.Secure,
		HTTPOnly: c.HTTPOnly, SameSite: c.SameSite, Expires: c.Expires, Session: c.Session, Persistent: c.Persistent,
		Priority: c.Priority, PartitionKey: c.PartitionKey, CrossSiteAncestor: c.CrossSiteAncestor,
		SourceScheme: c.SourceScheme, SourcePort: c.SourcePort, Created: c.Created, LastAccess: c.LastAccess,
		LastUpdate: c.LastUpdate, DecryptedWith: c.DecryptedWith}
}

// String implements fmt.Stringer; the value is redacted.
func (c Cookie) String() string { return fmt.Sprintf("%+v", c.view()) }

// GoString implements fmt.GoStringer; the value is redacted.
func (c Cookie) GoString() string { return fmt.Sprintf("%#v", c.view()) }

// Format implements fmt.Formatter: %v, %+v, %#v, %s and %q print the
// cookie with its value redacted; other verbs print the same as %v.
func (c Cookie) Format(f fmt.State, verb rune) {
	switch {
	case verb == 'v' && f.Flag('#'):
		io.WriteString(f, c.GoString())
	case verb == 'v' && f.Flag('+'):
		io.WriteString(f, c.String())
	case verb == 'q':
		fmt.Fprintf(f, "%q", c.String())
	default:
		fmt.Fprintf(f, "%v", c.view())
	}
}

// LogValue implements slog.LogValuer; the value is redacted.
func (c Cookie) LogValue() slog.Value {
	return slog.GroupValue(slog.String("host", c.Host), slog.String("name", c.Name), slog.String("path", c.Path),
		slog.String("value", redacted), slog.String("state", string(c.State)))
}

// MarshalJSON implements json.Marshaler; the value is left out.
func (c Cookie) MarshalJSON() ([]byte, error) {
	type plain Cookie // no methods: no recursion
	return json.Marshal(plain(c))
}

// Partitioned reports whether the cookie is partitioned (CHIPS).
func (c *Cookie) Partitioned() bool { return c.PartitionKey != "" }

// HostOnly reports whether the cookie is sent only to its exact host.
func (c *Cookie) HostOnly() bool { return !strings.HasPrefix(c.Host, ".") }

// Expired reports whether a persistent cookie expired before now.
func (c *Cookie) Expired(now time.Time) bool {
	return !c.Expires.IsZero() && !c.Expires.After(now)
}

// Filter selects cookies. Empty fields select everything.
type Filter struct {
	// Hosts keeps cookies relevant to any of these hosts (see HostApplies).
	Hosts []string
	// Site widens each host to its registrable domain first, so
	// "www.example.co.uk" keeps every cookie of example.co.uk and its
	// subdomains.
	Site bool
	// Names keeps cookies with one of these names (exact).
	Names []string
	// IncludeExpired keeps cookies whose expiry has passed (the browser
	// deletes them lazily).
	IncludeExpired bool
	// ExcludePartitioned drops partitioned cookies.
	ExcludePartitioned bool
}

// Options configures Read.
type Options struct {
	// UserDataDir is the browser's user data directory; Profile names the
	// profile inside it ("Default" when empty).
	UserDataDir string
	Profile     string
	// ProfileDir is the profile directory itself, used instead of
	// UserDataDir/Profile when set (its parent is taken as the user data
	// directory for the lock check).
	ProfileDir string

	// InUse is the caller's own check that no browser uses the profile (for
	// example a lock of its own); a non-nil error refuses the read. The
	// browser's SingletonLock is always checked as well.
	InUse func() error

	Filter Filter

	// Keys decrypt encrypted values, tried in order (see DefaultKeys). With
	// no keys, encrypted values are reported as ValueEncrypted and no key
	// source is touched.
	Keys []Key
	// Values asks for cookie values to be returned (Value.Reveal). Without
	// it, values are decrypted only to check that they can be (State) and
	// then dropped.
	Values bool

	// Now is the clock for expiry (time.Now when nil).
	Now func() time.Time
}

// Result is what Read found.
type Result struct {
	// Database is the cookie database file read.
	Database string `json:"database"`
	// Version is the database's schema version (meta.version), 0 if absent.
	Version int `json:"version"`
	// Cookies are the selected cookies, in table order.
	Cookies []Cookie `json:"cookies"`
	// Rows counts every row of the cookie table.
	Rows int `json:"rows"`
	// Expired counts rows dropped because they expired.
	Expired int `json:"expired"`
	// Undecryptable counts selected cookies that no key decrypted.
	Undecryptable int `json:"undecryptable"`
	// Conflicting counts selected rows with both a plain and an encrypted
	// value, which the browser itself refuses to load.
	Conflicting int `json:"conflicting,omitempty"`
	// KeyErrors says, per key name, why a key source gave no password
	// (never contains a password).
	KeyErrors map[string]string `json:"key_errors,omitempty"`
}

// ProfilePaths resolves o's profile directory and user data directory.
func (o *Options) ProfilePaths() (profileDir, userDataDir string, err error) {
	switch {
	case o.ProfileDir != "":
		profileDir = filepath.Clean(o.ProfileDir)
		userDataDir = filepath.Dir(profileDir)
	case o.UserDataDir != "":
		name := o.Profile
		if name == "" {
			name = "Default"
		}
		if name != filepath.Base(name) || name == "." || name == ".." {
			return "", "", fmt.Errorf("cookiestore: bad profile name %q", name)
		}
		userDataDir = filepath.Clean(o.UserDataDir)
		profileDir = filepath.Join(userDataDir, name)
	default:
		return "", "", errors.New("cookiestore: no profile given")
	}
	return profileDir, userDataDir, nil
}

// Locate returns the cookie database of a profile directory: Network/Cookies
// (current browsers) or Cookies (older ones).
func Locate(profileDir string) (string, error) {
	for _, p := range []string{filepath.Join(profileDir, "Network", "Cookies"), filepath.Join(profileDir, "Cookies")} {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			return p, nil
		}
	}
	return "", fmt.Errorf("%w (%s)", ErrNoDatabase, profileDir)
}

// Read reads the cookies of a profile whose browser is not running. It
// refuses (ErrProfileInUse) when the browser's lock is held or o.InUse
// objects, before and again after reading the file.
func Read(ctx context.Context, o Options) (*Result, error) {
	profileDir, udd, err := o.ProfilePaths()
	if err != nil {
		return nil, err
	}
	check := func() error {
		for _, d := range []string{udd, profileDir} {
			if err := CheckNotRunning(d); err != nil {
				return err
			}
		}
		if o.InUse != nil {
			if err := o.InUse(); err != nil {
				return fmt.Errorf("%w: %v", ErrProfileInUse, err)
			}
		}
		return nil
	}
	if err := check(); err != nil {
		return nil, err
	}
	db, err := Locate(profileDir)
	if err != nil {
		return nil, err
	}
	img, err := loadFiles(db)
	if err != nil {
		return nil, err
	}
	// A browser that started while the file was read may have changed it.
	if err := check(); err != nil {
		return nil, err
	}
	return readImage(ctx, db, img, o)
}

// ReadFile reads a cookie database file directly, for example a copy. It
// does no lock check: the caller vouches that nothing writes the file.
func ReadFile(ctx context.Context, path string, o Options) (*Result, error) {
	img, err := loadFiles(path)
	if err != nil {
		return nil, err
	}
	return readImage(ctx, path, img, o)
}

type image struct{ main, wal []byte }

func loadFiles(path string) (image, error) {
	var img image
	main, ok, err := readRegular(path)
	if err != nil {
		return img, err
	}
	if !ok {
		return img, fmt.Errorf("%w (%s)", ErrNoDatabase, path)
	}
	img.main = main
	j, ok, err := readRegular(path + "-journal")
	if err != nil {
		return img, err
	}
	if ok && isHotJournal(j) {
		return img, ErrHotJournal
	}
	if img.wal, _, err = readRegular(path + "-wal"); err != nil {
		return img, err
	}
	return img, nil
}

// ErrNotRegular means the database, or a file beside it, is not a regular
// file (a link, a named pipe, a device…). Such a file is never opened: a
// pipe would block the read forever.
var ErrNotRegular = errors.New("cookiestore: not a regular file")

// readRegular reads path, which must be a regular file of at most
// MaxDatabaseSize bytes. ok is false when it does not exist.
func readRegular(path string) (data []byte, ok bool, err error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !fi.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: %s", ErrNotRegular, path)
	}
	f, err := openNoFollow(path)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %s (%v)", ErrNotRegular, path, err)
	}
	defer f.Close()
	fi, err = f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !fi.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: %s", ErrNotRegular, path)
	}
	if fi.Size() > MaxDatabaseSize {
		return nil, false, fmt.Errorf("cookiestore: %s is larger than %d bytes", path, MaxDatabaseSize)
	}
	data, err = io.ReadAll(io.LimitReader(f, MaxDatabaseSize+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > MaxDatabaseSize {
		return nil, false, fmt.Errorf("cookiestore: %s is larger than %d bytes", path, MaxDatabaseSize)
	}
	return data, true, nil
}

// cookieColumns maps column roles to positions in the cookies table.
type cookieColumns struct {
	host, name, value, enc, path, expires, secure, httpOnly, sameSite, firstParty,
	hasExpires, persistent, priority, created, lastAccess, lastUpdate, topFrame,
	crossSite, sourceScheme, sourcePort int
}

// slots returns how many record columns must be decoded to reach every
// mapped column.
func (c cookieColumns) slots(t *tableDef) int {
	n := 0
	for _, i := range []int{c.host, c.name, c.value, c.enc, c.path, c.expires, c.secure, c.httpOnly, c.sameSite, c.firstParty,
		c.hasExpires, c.persistent, c.priority, c.created, c.lastAccess, c.lastUpdate, c.topFrame, c.crossSite, c.sourceScheme, c.sourcePort} {
		if i >= 0 && t.columns[i].slot+1 > n {
			n = t.columns[i].slot + 1
		}
	}
	return max(n, 1)
}

func mapColumns(t *tableDef) (cookieColumns, error) {
	c := cookieColumns{
		host:         t.index("host_key"),
		name:         t.index("name"),
		value:        t.index("value"),
		enc:          t.index("encrypted_value"),
		path:         t.index("path"),
		expires:      t.index("expires_utc"),
		secure:       t.index("is_secure", "secure"),
		httpOnly:     t.index("is_httponly", "httponly"),
		sameSite:     t.index("samesite"),
		firstParty:   t.index("firstpartyonly"),
		hasExpires:   t.index("has_expires"),
		persistent:   t.index("is_persistent", "persistent"),
		priority:     t.index("priority"),
		created:      t.index("creation_utc"),
		lastAccess:   t.index("last_access_utc"),
		lastUpdate:   t.index("last_update_utc"),
		topFrame:     t.index("top_frame_site_key"),
		crossSite:    t.index("has_cross_site_ancestor"),
		sourceScheme: t.index("source_scheme"),
		sourcePort:   t.index("source_port"),
	}
	if c.host < 0 || c.name < 0 || c.value < 0 && c.enc < 0 {
		return c, fmt.Errorf("%w: the cookies table has no host_key, name or value column", ErrUnsupported)
	}
	return c, nil
}

// chromeEpochOffset is the number of seconds between 1601-01-01 and
// 1970-01-01: browser timestamps count microseconds from 1601.
const chromeEpochOffset = 11644473600

// chromeTime converts a browser timestamp; 0 is the zero time.
func chromeTime(us int64) time.Time {
	if us <= 0 {
		return time.Time{}
	}
	return time.UnixMicro(us - chromeEpochOffset*1_000_000).UTC()
}

func readImage(ctx context.Context, path string, img image, o Options) (*Result, error) {
	f, err := openSQLite(img.main, img.wal)
	if err != nil {
		return nil, err
	}
	schema, err := f.schema()
	if err != nil {
		return nil, err
	}
	res := &Result{Database: path}
	var cookies, meta *schemaEntry
	for i := range schema {
		e := &schema[i]
		if e.typ != "table" {
			continue
		}
		switch strings.ToLower(e.name) {
		case "cookies":
			cookies = e
		case "meta":
			meta = e
		}
	}
	if cookies == nil {
		return nil, fmt.Errorf("%w: no cookies table", ErrUnsupported)
	}
	if meta != nil {
		res.Version = readMetaVersion(ctx, f, meta)
	}
	td, ok := parseCreateTable(cookies.sql)
	if !ok || td.withoutRowid {
		return nil, fmt.Errorf("%w: the cookies table definition", ErrUnsupported)
	}
	cols, err := mapColumns(td)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if o.Now != nil {
		now = o.Now()
	}
	var hosts []string
	for _, h := range o.Filter.Hosts {
		n, err := NormalizeHost(h)
		if err != nil {
			return nil, err
		}
		if o.Filter.Site {
			n = Registrable(n)
		}
		hosts = append(hosts, n)
	}
	names := map[string]bool{}
	for _, n := range o.Filter.Names {
		names[n] = true
	}
	var dec *decrypter
	if len(o.Keys) > 0 {
		dec = newDecrypter(o.Keys)
	}
	hashPrefix := res.Version >= 24
	err = f.scanTable(ctx, cookies.root, cols.slots(td), func(r row) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		res.Rows++
		get := func(i int) value {
			if i < 0 || i >= len(td.columns) || td.columns[i].slot < 0 {
				return value{}
			}
			if td.columns[i].rowid {
				return value{kind: kindInt, i: r.rowid}
			}
			if k := td.columns[i].slot; k < len(r.vals) {
				return r.vals[k]
			}
			if d := td.columns[i].def; d != nil {
				v := *d
				if v.kind == kindText {
					v.b = encodeText(f.enc, string(v.b))
				}
				return v
			}
			return value{}
		}
		str := func(i int) string { return f.text(get(i)) }
		num := func(i int, def int64) int64 {
			v := get(i)
			switch v.kind {
			case kindInt:
				return v.i
			case kindFloat:
				return int64(v.f)
			case kindText:
				if n, err := strconv.ParseInt(f.text(v), 10, 64); err == nil {
					return n
				}
			}
			return def
		}
		c := Cookie{
			Host:         str(cols.host),
			Name:         str(cols.name),
			Path:         str(cols.path),
			Secure:       num(cols.secure, 0) != 0,
			HTTPOnly:     num(cols.httpOnly, 0) != 0,
			Created:      chromeTime(num(cols.created, 0)),
			LastAccess:   chromeTime(num(cols.lastAccess, 0)),
			LastUpdate:   chromeTime(num(cols.lastUpdate, 0)),
			PartitionKey: str(cols.topFrame),
			SourcePort:   int(num(cols.sourcePort, -1)),
		}
		c.CrossSiteAncestor = c.PartitionKey != "" && num(cols.crossSite, 0) != 0
		exp := num(cols.expires, 0)
		if cols.hasExpires >= 0 && num(cols.hasExpires, 1) == 0 {
			exp = 0
		}
		c.Expires = chromeTime(exp)
		c.Session = c.Expires.IsZero()
		c.Persistent = num(cols.persistent, boolInt(!c.Session)) != 0
		ssCol := cols.sameSite
		if ssCol < 0 {
			ssCol = cols.firstParty // the same values under its older name
		}
		c.SameSite = SameSiteUnspecified
		if ssCol >= 0 {
			n := num(ssCol, -1)
			if n == 0 && res.Version > 0 && res.Version < 11 {
				// Before version 11, 0 also meant "no attribute given".
				n = -1
			}
			c.SameSite = sameSiteOf(n)
		}
		if cols.priority >= 0 {
			c.Priority = map[int64]string{0: "low", 1: "medium", 2: "high"}[num(cols.priority, 1)]
		}
		if cols.sourceScheme >= 0 {
			c.SourceScheme = map[int64]string{0: "unset", 1: "non-secure", 2: "secure"}[num(cols.sourceScheme, 0)]
		}
		if !o.Filter.IncludeExpired && c.Expired(now) {
			res.Expired++
			return nil
		}
		if o.Filter.ExcludePartitioned && c.Partitioned() {
			return nil
		}
		if len(names) > 0 && !names[c.Name] {
			return nil
		}
		if len(hosts) > 0 {
			hit := false
			for _, h := range hosts {
				if HostApplies(c.Host, h) {
					hit = true
					break
				}
			}
			if !hit {
				return nil
			}
		}
		enc := get(cols.enc)
		plain := str(cols.value)
		if (enc.kind == kindBlob || enc.kind == kindText) && len(enc.b) > 0 {
			raw := enc.b
			switch {
			case plain != "":
				// The browser drops a row that has both.
				c.State = ValueConflicting
				res.Conflicting++
			case dec == nil:
				c.State = ValueEncrypted
			default:
				pt, key, ok := dec.decrypt(ctx, raw, c.Host, hashPrefix)
				if ok {
					c.State = ValueDecrypted
					c.DecryptedWith = key
					if o.Values {
						c.Value = newValue(string(pt))
					}
					clear(pt)
				} else {
					c.State = ValueUndecryptable
					res.Undecryptable++
				}
			}
		} else {
			c.State = ValuePlain
			if o.Values {
				c.Value = newValue(plain)
			}
		}
		res.Cookies = append(res.Cookies, c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if dec != nil && len(dec.errs) > 0 {
		res.KeyErrors = map[string]string{}
		for k, e := range dec.errs {
			res.KeyErrors[k] = e.Error()
		}
	}
	return res, nil
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func sameSiteOf(n int64) SameSite {
	switch n {
	case 0:
		return SameSiteNone
	case 1:
		return SameSiteLax
	case 2:
		return SameSiteStrict
	}
	return SameSiteUnspecified
}

// readMetaVersion reads meta.version (0 when it cannot).
func readMetaVersion(ctx context.Context, f *sqliteFile, meta *schemaEntry) int {
	td, ok := parseCreateTable(meta.sql)
	if !ok {
		return 0
	}
	ki, vi := td.index("key"), td.index("value")
	if ki < 0 || vi < 0 {
		return 0
	}
	version := 0
	ks, vs := td.columns[ki].slot, td.columns[vi].slot
	if ks < 0 || vs < 0 {
		return 0
	}
	_ = f.scanTable(ctx, meta.root, max(ks, vs)+1, func(r row) error {
		if ks >= len(r.vals) || vs >= len(r.vals) {
			return nil
		}
		if f.text(r.vals[ks]) == "version" {
			if n, err := strconv.Atoi(strings.TrimSpace(f.text(r.vals[vs]))); err == nil {
				version = n
			}
		}
		return nil
	})
	return version
}

// encodeText encodes s in the database text encoding.
func encodeText(enc int, s string) []byte {
	if enc == encUTF8 {
		return []byte(s)
	}
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2*len(u))
	for i, x := range u {
		if enc == encUTF16LE {
			binary.LittleEndian.PutUint16(b[2*i:], x)
		} else {
			binary.BigEndian.PutUint16(b[2*i:], x)
		}
	}
	return b
}
