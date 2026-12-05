package cluster

import (
	"bytes"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/osperm"
	"github.com/sahilparekh/reya-browser/internal/profile"
)

// Files of the node store in the data directory.
const (
	// FileName holds the nodes (no secret: keys are files of their own beside it).
	FileName = "nodes.json"
	// KeyDir holds each node's key (<name>.key) and custom CA certificates (<name>.ca.pem).
	KeyDir = "nodes"
)

// Limits of the node store.
const (
	MaxNodes     = 64
	maxLabels    = 16
	maxPinned    = 64
	maxKeyBytes  = 512
	maxCABytes   = 1 << 20
	fileVersion  = 1
	lockWait     = 5 * time.Second
	maxWeight    = 100
	maxNodeLimit = 1000
)

// Node is one configured node. It holds no secret: the node's key is in KeyDir.
type Node struct {
	Name string `json:"name"`
	// URL is the node's base address: https://host:port. Plain http is accepted only for a
	// loopback host, or with InsecureHTTP.
	URL string `json:"url"`
	// Labels are matched by sessions that ask for them (node_labels on POST /v1/sessions).
	Labels map[string]string `json:"labels,omitempty"`
	// Weight scales the node's share of new sessions (default 1).
	Weight int `json:"weight,omitempty"`
	// MaxSessions bounds the front's sessions on the node (0: the node's own limit).
	MaxSessions int `json:"max_sessions,omitempty"`
	// Profiles pins persistent profiles to the node: sessions with them go there and nowhere
	// else.
	Profiles []string `json:"profiles,omitempty"`
	// DashboardURL is where the node's operator dashboard is reached, shown next to its sessions.
	DashboardURL string `json:"dashboard_url,omitempty"`
	// Draining stops new sessions from being placed on the node; its sessions run on.
	Draining bool `json:"draining,omitempty"`
	// InsecureHTTP allows a plain http URL to a host that is not loopback: the key then
	// crosses the network unencrypted.
	InsecureHTTP bool `json:"insecure_http,omitempty"`
	// CA is set when certificates to trust were stored for the node (KeyDir/<name>.ca.pem).
	CA    bool      `json:"ca,omitempty"`
	Added time.Time `json:"added"`
}

type fileFormat struct {
	Version int    `json:"version"`
	Nodes   []Node `json:"nodes"`
}

var (
	nameRE      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	labelKeyRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,31}$`)
	labelValRE  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
	errNotFound = errors.New("no such node")
)

// ErrNotFound is returned for a node name that is not configured.
var ErrNotFound = errNotFound

// ValidName reports whether s can name a node: 1-32 characters of a-z, 0-9 and '-', starting with
// a letter or digit, and not "local" (the front itself).
func ValidName(s string) bool { return nameRE.MatchString(s) && s != LocalLabel }

// CheckURL validates a node's base URL and returns it in canonical form (no trailing slash).
func CheckURL(raw string, insecureHTTP bool) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.Opaque != "" {
		return "", fmt.Errorf("%q is not an address such as https://browser-1.example.com:9333", clip(raw))
	}
	if u.User != nil {
		return "", errors.New("the node's address must not hold a user name or password; give the key with --key-file")
	}
	if u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("give the node's address without a path, query or fragment")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	switch u.Scheme {
	case "https":
	case "http":
		if !loopbackHost(u.Hostname()) && !insecureHTTP {
			return "", errors.New("a node on another machine must be reached over https (plain http sends the key in the clear); " +
				"use https, or --insecure-http on a network you trust end to end")
		}
	default:
		return "", fmt.Errorf("the scheme %q is not http or https", clip(u.Scheme))
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), nil
}

func loopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// check validates a node and fills defaults.
func (n *Node) check() error {
	if !ValidName(n.Name) {
		return fmt.Errorf("the node name %q must be 1-32 characters of a-z, 0-9 or '-', starting with a letter or digit, and not %q",
			clip(n.Name), LocalLabel)
	}
	u, err := CheckURL(n.URL, n.InsecureHTTP)
	if err != nil {
		return err
	}
	n.URL = u
	if len(n.Labels) > maxLabels {
		return fmt.Errorf("a node has at most %d labels", maxLabels)
	}
	for k, v := range n.Labels {
		if !labelKeyRE.MatchString(k) || !labelValRE.MatchString(v) {
			return fmt.Errorf("the label %q=%q must be key=value with short names (a-z, 0-9, '_', '.', '-')", clip(k), clip(v))
		}
	}
	if n.Weight == 0 {
		n.Weight = 1
	}
	if n.Weight < 1 || n.Weight > maxWeight {
		return fmt.Errorf("the weight must be between 1 and %d", maxWeight)
	}
	if n.MaxSessions < 0 || n.MaxSessions > maxNodeLimit {
		return fmt.Errorf("max sessions must be between 0 (the node's own limit) and %d", maxNodeLimit)
	}
	if len(n.Profiles) > maxPinned {
		return fmt.Errorf("at most %d profiles can be pinned to a node", maxPinned)
	}
	for i, p := range n.Profiles {
		c, err := profile.NormalizeName(p)
		if err != nil {
			return fmt.Errorf("%q is not a profile name", clip(p))
		}
		n.Profiles[i] = c
	}
	slices.Sort(n.Profiles)
	n.Profiles = slices.Compact(n.Profiles)
	if d := strings.TrimSpace(n.DashboardURL); d != "" {
		u, err := url.Parse(d)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
			return errors.New("the dashboard address must be an http(s) URL without a user name or password")
		}
		n.DashboardURL = u.String()
	}
	return nil
}

// ParseLabels reads "k=v,k2=v2".
func ParseLabels(s string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok || !labelKeyRE.MatchString(k) || !labelValRE.MatchString(v) {
			return nil, fmt.Errorf("the label %q must be key=value with short names (a-z, 0-9, '_', '.', '-')", clip(part))
		}
		out[k] = v
	}
	return out, nil
}

// Store is the node list in a data directory. Commands change it under a lock file and replace
// it atomically; a running front reads it again when it changes.
type Store struct {
	dir string // the data directory
}

// OpenStore returns the store of a data directory.
func OpenStore(dataDir string) *Store { return &Store{dir: dataDir} }

// Path is the node file.
func (s *Store) Path() string { return filepath.Join(s.dir, FileName) }

func (s *Store) keyPath(name string) string { return filepath.Join(s.dir, KeyDir, name+".key") }
func (s *Store) caPath(name string) string  { return filepath.Join(s.dir, KeyDir, name+".ca.pem") }

// Stamp identifies the file's current contents cheaply (size and modification time), "" when
// it does not exist.
func (s *Store) Stamp() string {
	fi, err := os.Lstat(s.Path())
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d:%d", fi.Size(), fi.ModTime().UnixNano())
}

// Load reads the nodes. A missing file is no nodes. A file others may read or write, a link or
// a damaged file is an error.
func (s *Store) Load() ([]Node, error) {
	b, err := readPrivate(s.Path(), 1<<20)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ff fileFormat
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ff); err != nil {
		return nil, fmt.Errorf("cluster: %s is damaged: %v", s.Path(), err)
	}
	if ff.Version != fileVersion {
		return nil, fmt.Errorf("cluster: %s has version %d; this build reads %d", s.Path(), ff.Version, fileVersion)
	}
	seen := map[string]bool{}
	for i := range ff.Nodes {
		if err := ff.Nodes[i].check(); err != nil {
			return nil, fmt.Errorf("cluster: %s: node %q: %v", s.Path(), clip(ff.Nodes[i].Name), err)
		}
		if seen[ff.Nodes[i].Name] {
			return nil, fmt.Errorf("cluster: %s names the node %q twice", s.Path(), ff.Nodes[i].Name)
		}
		seen[ff.Nodes[i].Name] = true
	}
	return ff.Nodes, nil
}

// Key reads a node's key. It never appears in an error.
func (s *Store) Key(name string) (string, error) {
	if !ValidName(name) {
		return "", errNotFound
	}
	b, err := readPrivate(s.keyPath(name), maxKeyBytes)
	if err != nil {
		return "", fmt.Errorf("cluster: the key of node %s: %w", name, err)
	}
	k := strings.TrimSpace(string(b))
	if k == "" || strings.ContainsAny(k, " \t\r\n") {
		return "", fmt.Errorf("cluster: the key file of node %s does not hold one key", name)
	}
	return k, nil
}

// CA returns the certificates stored for a node, nil when none were.
func (s *Store) CA(n Node) (*x509.CertPool, error) {
	if !n.CA {
		return nil, nil
	}
	b, err := readPrivate(s.caPath(n.Name), maxCABytes)
	if err != nil {
		return nil, fmt.Errorf("cluster: the certificates of node %s: %w", n.Name, err)
	}
	return certPool(b)
}

// certPool is the system's pool with pem added.
func certPool(pem []byte) (*x509.CertPool, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("cluster: the CA file holds no PEM certificate")
	}
	return pool, nil
}

// ReadKeyFile reads a key from a file the operator gave: it must be a regular file of this
// user that others cannot read, holding one key.
func ReadKeyFile(path string) (string, error) {
	b, err := readPrivate(path, maxKeyBytes)
	if err != nil {
		return "", err
	}
	k := strings.TrimSpace(string(b))
	if k == "" || strings.ContainsAny(k, " \t\r\n") {
		return "", fmt.Errorf("%s does not hold one key", path)
	}
	return k, nil
}

// ReadCAFile reads PEM certificates and checks that they parse.
func ReadCAFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxCABytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxCABytes {
		return nil, fmt.Errorf("%s is too large for a CA file", path)
	}
	if _, err := certPool(b); err != nil {
		return nil, fmt.Errorf("%s holds no PEM certificate", path)
	}
	return b, nil
}

// Add stores a new node with its key (and certificates to trust, when given). The key is
// copied into the data directory with mode 0600.
func (s *Store) Add(n Node, key string, ca []byte) (Node, error) {
	n.CA = len(ca) > 0
	n.Draining = false
	if n.Added.IsZero() {
		n.Added = time.Now().UTC().Truncate(time.Second)
	}
	if err := n.check(); err != nil {
		return n, err
	}
	key = strings.TrimSpace(key)
	if key == "" || len(key) > maxKeyBytes || strings.ContainsAny(key, " \t\r\n") {
		return n, errors.New("the key file does not hold one key")
	}
	err := s.change(func(ff *fileFormat) error {
		if slices.ContainsFunc(ff.Nodes, func(o Node) bool { return o.Name == n.Name }) {
			return fmt.Errorf("a node named %s exists; remove it first", n.Name)
		}
		if slices.ContainsFunc(ff.Nodes, func(o Node) bool { return o.URL == n.URL }) {
			return fmt.Errorf("a node with the address %s exists", n.URL)
		}
		if len(ff.Nodes) >= MaxNodes {
			return fmt.Errorf("at most %d nodes can be configured", MaxNodes)
		}
		if err := writeAtomic(s.keyPath(n.Name), []byte(key+"\n")); err != nil {
			return err
		}
		if n.CA {
			if err := writeAtomic(s.caPath(n.Name), ca); err != nil {
				_ = os.Remove(s.keyPath(n.Name))
				return err
			}
		} else {
			_ = os.Remove(s.caPath(n.Name))
		}
		ff.Nodes = append(ff.Nodes, n)
		return nil
	})
	return n, err
}

// Remove deletes a node and its key.
func (s *Store) Remove(name string) error {
	return s.change(func(ff *fileFormat) error {
		i := slices.IndexFunc(ff.Nodes, func(o Node) bool { return o.Name == name })
		if i < 0 {
			return errNotFound
		}
		ff.Nodes = slices.Delete(ff.Nodes, i, i+1)
		_ = os.Remove(s.keyPath(name))
		_ = os.Remove(s.caPath(name))
		return nil
	})
}

// SetDraining drains or undrains a node.
func (s *Store) SetDraining(name string, on bool) error {
	return s.change(func(ff *fileFormat) error {
		i := slices.IndexFunc(ff.Nodes, func(o Node) bool { return o.Name == name })
		if i < 0 {
			return errNotFound
		}
		ff.Nodes[i].Draining = on
		return nil
	})
}

// change runs f on the file's contents under the lock and writes the result.
func (s *Store) change(f func(*fileFormat) error) error {
	if err := checkPrivateDir(s.dir); err != nil {
		return err
	}
	kd := filepath.Join(s.dir, KeyDir)
	if err := os.Mkdir(kd, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("cluster: %w", err)
	}
	if err := checkPrivateDir(kd); err != nil {
		return err
	}
	lock, err := lockFile(s.Path() + ".lock")
	if err != nil {
		return err
	}
	defer lock.Unlock()
	nodes, err := s.Load()
	if err != nil {
		return err
	}
	ff := &fileFormat{Version: fileVersion, Nodes: nodes}
	if ff.Nodes == nil {
		ff.Nodes = []Node{}
	}
	if err := f(ff); err != nil {
		return err
	}
	b, err := json.MarshalIndent(ff, "", "  ")
	if err != nil {
		return fmt.Errorf("cluster: %w", err)
	}
	return writeAtomic(s.Path(), append(b, '\n'))
}

func lockFile(path string) (*profile.FileLock, error) {
	deadline := time.Now().Add(lockWait)
	for {
		l, held, err := profile.TryLock(path)
		if err != nil {
			return nil, fmt.Errorf("cluster: lock: %w", err)
		}
		if !held {
			return l, nil
		}
		if time.Now().After(deadline) {
			return nil, errors.New("cluster: another command is changing the nodes; try again")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// writeAtomic replaces path with b, mode 0600.
func writeAtomic(path string, b []byte) error {
	tf, err := osperm.CreateTempPrivate(filepath.Dir(path), ".nodes-*")
	if err != nil {
		return fmt.Errorf("cluster: %w", err)
	}
	tmp := tf.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := tf.Write(b); err != nil {
		_ = tf.Close()
		return fmt.Errorf("cluster: %w", err)
	}
	if err := tf.Sync(); err != nil {
		_ = tf.Close()
		return fmt.Errorf("cluster: %w", err)
	}
	if err := tf.Close(); err != nil {
		return fmt.Errorf("cluster: %w", err)
	}
	if err := osperm.Replace(tmp, path); err != nil {
		return fmt.Errorf("cluster: %w", err)
	}
	ok = true
	return nil
}

// readPrivate reads a file that must be a regular file of this user, closed to others, without
// following a link, at most max bytes.
func readPrivate(path string, max int64) ([]byte, error) {
	var lfi fs.FileInfo
	if runtime.GOOS == "windows" {
		// No O_NOFOLLOW there: refuse a link before opening, and check after opening that the
		// file opened is the one looked at.
		var err error
		if lfi, err = os.Lstat(path); err != nil {
			return nil, err
		}
		if lfi.Mode()&fs.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is a symbolic link or not a regular file", path)
		}
	}
	f, err := os.OpenFile(path, openFlags, 0)
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) && isLoop(pe.Err) {
			return nil, fmt.Errorf("%s is a symbolic link", path)
		}
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	switch {
	case !fi.Mode().IsRegular():
		return nil, fmt.Errorf("%s is not a regular file", path)
	case lfi != nil && !os.SameFile(lfi, fi):
		return nil, fmt.Errorf("%s changed while it was read; try again", path)
	case osperm.TooOpenFile(f, fi, 0o077):
		return nil, fmt.Errorf("%s is open to other users (%s); make it 0600", path, osperm.Describe(fi))
	}
	if err := checkOwner(fi, path); err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s is larger than expected", path)
	}
	return b, nil
}

// checkPrivateDir refuses a link, a non-directory, a directory open to others or of another
// user.
func checkPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("cluster: %w", err)
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("cluster: %s is a symbolic link", dir)
	case !fi.IsDir():
		return fmt.Errorf("cluster: %s is not a directory", dir)
	case osperm.TooOpen(dir, fi, 0o077):
		return fmt.Errorf("cluster: %s is open to other users (%s); make it 0700", dir, osperm.Describe(fi))
	}
	return checkOwner(fi, dir)
}

func clip(s string) string {
	if r := []rune(s); len(r) > 40 {
		return string(r[:40]) + "…"
	}
	return s
}

// FrontIDFile holds the front's id in its data directory.
const FrontIDFile = "front-id"

// FrontID is this front's stable id, made on first use. It is no secret: it tells a node which
// front uses a front key, so that one key serves one front.
func (s *Store) FrontID() (string, error) {
	path := filepath.Join(s.dir, FrontIDFile)
	for range 2 {
		b, err := readPrivate(path, 128)
		if err == nil {
			id := strings.TrimSpace(string(b))
			if !ValidFrontID(id) {
				return "", fmt.Errorf("cluster: %s is damaged; remove it to make a new front id", path)
			}
			return id, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("cluster: %w", err)
		}
		var raw [16]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return "", err
		}
		f, err := osperm.CreatePrivate(path)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("cluster: %w", err)
		}
		_, werr := f.WriteString(hex.EncodeToString(raw[:]) + "\n")
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			_ = os.Remove(path)
			return "", fmt.Errorf("cluster: %w", werr)
		}
	}
	return "", errors.New("cluster: the front id cannot be made")
}
