package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/apikey"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/osperm/permtest"
)

func runOut(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return code, out.String(), errb.String()
}

// key create shows the key once, on stdout alone; list, revoke and rotate never show it, and the
// data directory holds no copy of it.
func TestKeyCommands(t *testing.T) {
	_, _, dirs := daemonHome(t)
	code, out, errs := runOut("key", "create", "ci-runner", "--expires", "30d", "--cidr", "10.0.0.0/8", "--tools", "open,snapshot",
		"--max-sessions", "2", "--profiles", "work", "--rate", "120")
	if code != 0 {
		t.Fatalf("create: %d %s", code, errs)
	}
	key := strings.TrimSpace(out)
	if !apikey.Looks(key) || strings.Count(out, "\n") != 1 {
		t.Fatalf("stdout is not the key alone: %q", out)
	}
	if strings.Contains(errs, key) || !strings.Contains(errs, "shown once") || !strings.Contains(errs, "at most 2 session(s)") {
		t.Fatalf("stderr: %s", errs)
	}
	id := apikey.IDOf(key)

	code, out, _ = runOut("key", "list")
	if code != 0 || !strings.Contains(out, id) || !strings.Contains(out, "ci-runner") || strings.Contains(out, key[len(apikey.Prefix)+17:]) {
		t.Fatalf("list: %d %s", code, out)
	}
	code, out, _ = runOut("key", "list", "--json")
	if code != 0 || strings.Contains(out, "hash") || strings.Contains(out, key) {
		t.Fatalf("list --json: %s", out)
	}
	var listed struct {
		Keys []apikey.Info `json:"keys"`
	}
	if err := json.Unmarshal([]byte(out), &listed); err != nil || len(listed.Keys) != 1 || listed.Keys[0].Restrict.Rate != 120 {
		t.Fatalf("list --json: %v %s", err, out)
	}

	// Refusals.
	for _, args := range [][]string{
		{"key", "create", "ci-runner"},
		{"key", "create", "Bad Name"},
		{"key", "create", "x", "--tools", "no-such-tool"},
		{"key", "create", "x", "--expires", "yesterday"},
		{"key", "create", "x", "--cidr", "nowhere"},
		{"key", "create", "x", "--key", "y"},
		{"key", "revoke", "nobody"},
		{"key", "frobnicate"},
	} {
		if code, out, errs := runOut(args...); code == 0 || apikey.Looks(strings.TrimSpace(out)) {
			t.Errorf("%v: %d %s %s", args, code, out, errs)
		}
	}

	// --out writes a new private file and nothing to stdout; it never overwrites.
	kf := filepath.Join(t.TempDir(), "agent.key")
	code, out, errs = runOut("key", "rotate", "ci-runner", "--out", kf)
	if code != 0 || out != "" {
		t.Fatalf("rotate --out: %d %q %s", code, out, errs)
	}
	st, err := os.Stat(kf)
	if err != nil || permtest.Perm(t, kf) != 0o600 {
		t.Fatalf("key file: %v %v", st, err)
	}
	b, _ := os.ReadFile(kf)
	rotated := strings.TrimSpace(string(b))
	if apikey.IDOf(rotated) != id || rotated == key {
		t.Fatal("rotation did not keep the id with a new secret")
	}
	if code, _, _ := runOut("key", "rotate", "ci-runner", "--out", kf); code == 0 {
		t.Fatal("--out overwrote a file")
	}
	// The refused rotation changed nothing: the file's key is still the current one.
	if k, f := apikey.Open(filepath.Join(dirs.Data, apikey.FileName)).Authenticate(rotated); f != "" || k.Generation != 2 {
		t.Fatalf("after a refused rotation: %v generation %d", f, k.Generation)
	}
	code, out, _ = runOut("key", "revoke", id)
	if code != 0 || !strings.Contains(out, "revoked") {
		t.Fatalf("revoke: %d %s", code, out)
	}
	if code, out, _ := runOut("key", "list"); code != 0 || strings.Contains(out, id) {
		t.Fatalf("revoked key listed without --all: %s", out)
	}
	if code, out, _ := runOut("key", "list", "--all"); code != 0 || !strings.Contains(out, "revoked") {
		t.Fatalf("list --all: %s", out)
	}

	// No secret anywhere in the data directory.
	secretPart := func(k string) string { return k[len(apikey.Prefix)+17:] }
	_ = filepath.Walk(dirs.Data, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		raw, _ := os.ReadFile(p)
		for _, k := range []string{key, rotated} {
			if bytes.Contains(raw, []byte(secretPart(k))) {
				t.Errorf("%s holds a key's secret", p)
			}
		}
		return nil
	})
}

// key test: the key from a file or the environment, never from the command line; the service's
// answer, over TLS with an extra CA.
func TestKeyTestCommand(t *testing.T) {
	home, _, _ := daemonHome(t)
	const key = "rbk_0123456789abcdef_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	var got string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		if r.URL.Path != "/v1/auth" || got != "Bearer "+key {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"ok":false,"error":{"code":"UNAUTHORIZED","message":"a valid bearer token is required"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"data":{"credential":"key","remote":true,"tls":true,"key":{"id":"0123456789abcdef","name":"ci","role":"agent","status":"active","created":"2026-01-01T00:00:00Z","restrict":{}}}}`)
	}))
	defer srv.Close()
	ca := filepath.Join(home, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	kf := filepath.Join(home, "k")
	if err := os.WriteFile(kf, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.KeyEnv, "")
	t.Setenv(config.KeyFileEnv, "")
	t.Setenv(config.URLEnv, "")
	t.Setenv(config.CAFileEnv, "")
	code, out, errs := runOut("key", "test", "--url", srv.URL, "--key-file", kf, "--ca", ca)
	if code != 0 || !strings.Contains(out, "key 0123456789abcdef (ci) is valid") {
		t.Fatalf("key test: %d %s %s", code, out, errs)
	}
	// Without the CA the certificate is not trusted.
	if code, _, errs := runOut("key", "test", "--url", srv.URL, "--key-file", kf); code == 0 || !strings.Contains(errs, "did not answer") {
		t.Fatalf("untrusted certificate: %d %s", code, errs)
	}
	// From the environment.
	t.Setenv(config.KeyEnv, key)
	t.Setenv(config.URLEnv, srv.URL)
	t.Setenv(config.CAFileEnv, ca)
	if code, _, errs := runOut("key", "test"); code != 0 {
		t.Fatalf("from the environment: %s", errs)
	}
	// A refusal is reported, without the key.
	t.Setenv(config.KeyEnv, "rbk_wrong")
	code, out, errs = runOut("key", "test")
	if code != 1 || !strings.Contains(errs, "UNAUTHORIZED") || strings.Contains(out+errs, key) {
		t.Fatalf("refused: %d %s %s", code, out, errs)
	}
	// No --key flag; a key file others can read is refused.
	if code, _, _ := runOut("key", "test", "--key", key); code != 2 {
		t.Fatal("--key accepted")
	}
	_ = permtest.Chmod(kf, 0o644)
	t.Setenv(config.KeyEnv, "")
	if code, _, errs := runOut("key", "test", "--key-file", kf); code != 2 {
		t.Fatalf("readable key file: %s", errs)
	}
}

// The daemon's listener: plain HTTP beyond this machine needs insecure_remote; with a certificate
// it speaks HTTPS only.
func TestRemoteListener(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile, pool := selfSigned(t, dir)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dirs := config.Dirs{Data: dir}

	cfg := config.Default(dirs)
	cfg.Server.Bind = "0.0.0.0"
	rs, err := remoteSetup(cfg, dirs, log)
	if err != nil {
		t.Fatal(err)
	}
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	if _, err := rs.wrap(l, cfg.Server); err == nil || !strings.Contains(err.Error(), "insecure_remote") {
		t.Fatalf("plain remote listener: %v", err)
	}
	cfg.Server.InsecureRemote = true
	l, _ = net.Listen("tcp", "127.0.0.1:0")
	if wl, err := rs.wrap(l, cfg.Server); err != nil || wl != l {
		t.Fatalf("insecure_remote: %v", err)
	} else {
		wl.Close()
	}

	cfg.Server.InsecureRemote = false
	cfg.Server.TLSCert, cfg.Server.TLSKey = certFile, keyFile
	rs, err = remoteSetup(cfg, dirs, log)
	if err != nil {
		t.Fatal(err)
	}
	l, _ = net.Listen("tcp", "127.0.0.1:0")
	wl, err := rs.wrap(l, cfg.Server)
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "hi") })}
	go func() { _ = hs.Serve(wl) }()
	defer hs.Close()
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	res, err := hc.Get("https://" + wl.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.TLS == nil || res.TLS.Version < tls.VersionTLS12 {
		t.Fatalf("not TLS 1.2+: %+v", res.TLS)
	}
	// Plain HTTP to the TLS port is not served.
	if res, err := http.Get("http://" + wl.Addr().String()); err == nil && res.StatusCode == 200 {
		t.Fatal("plain HTTP answered on the TLS listener")
	}
	// A broken certificate stops the start.
	cfg.Server.TLSKey = certFile
	if _, err := remoteSetup(cfg, dirs, log); err == nil {
		t.Fatal("a certificate without its key was accepted")
	}
}

func selfSigned(t *testing.T, dir string) (string, string, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "reya test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(priv)
	cf, kf := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	_ = os.WriteFile(cf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(kf, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	c, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(c)
	return cf, kf, pool
}

// doctor's remote check: silent on the default setup, loud about plain HTTP and remote tokens,
// and never shows a key.
func TestDoctorRemote(t *testing.T) {
	dir := t.TempDir()
	_ = permtest.Chmod(dir, 0o700)
	dirs := config.Dirs{Data: dir}
	cfg := config.Default(dirs)
	if _, ok := doctorRemote(cfg, dirs); ok {
		t.Fatal("reported on the default setup")
	}
	cfg.Server.Bind = "0.0.0.0"
	c, ok := doctorRemote(cfg, dirs)
	if !ok || c.Status != checkFail || !strings.Contains(c.Summary, "plain HTTP") {
		t.Fatalf("plain remote bind: %+v", c)
	}
	cfg.Server.InsecureRemote, cfg.Server.AgentTokenRemote = true, true
	c, _ = doctorRemote(cfg, dirs)
	if c.Status != checkWarn || !strings.Contains(c.Summary, "unencrypted") || !strings.Contains(c.Summary, "agent token") {
		t.Fatalf("insecure remote: %+v", c)
	}
	certFile, keyFile, _ := selfSigned(t, dir)
	cfg.Server.InsecureRemote, cfg.Server.AgentTokenRemote = false, false
	cfg.Server.TLSCert, cfg.Server.TLSKey = certFile, keyFile
	c, _ = doctorRemote(cfg, dirs)
	if c.Status != checkWarn || !strings.Contains(c.Summary, "certificate expires") || !strings.Contains(c.Summary, "no API key") {
		t.Fatalf("tls, short certificate, no keys: %+v", c)
	}
	st := apikey.Open(filepath.Join(dir, apikey.FileName))
	_, whole, err := st.Create(apikey.Spec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	c, _ = doctorRemote(cfg, dirs)
	b, _ := json.Marshal(c)
	if strings.Contains(string(b), whole[len(apikey.Prefix)+17:]) || strings.Contains(c.Summary, "no API key") {
		t.Fatalf("with a key: %s", b)
	}
	// A key file others can read stops every key.
	_ = permtest.Chmod(filepath.Join(dir, apikey.FileName), 0o644)
	if c, _ = doctorRemote(cfg, dirs); c.Status != checkFail {
		t.Fatalf("unsafe key file: %+v", c)
	}
	// Only the key file present (loopback bind) is enough to report.
	if _, ok := doctorRemote(config.Default(dirs), dirs); !ok {
		t.Fatal("a key file alone is not reported")
	}
}
