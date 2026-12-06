package agent

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

const sec2Seed = "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"

// sec2Codes returns the codes the seed gives around now (the period is an hour, so a test never
// straddles more than one change).
func sec2Codes() []string {
	key, _ := base32.StdEncoding.DecodeString(sec2Seed)
	var out []string
	for _, d := range []int64{-1, 0, 1} {
		m := hmac.New(sha1.New, key)
		var msg [8]byte
		binary.BigEndian.PutUint64(msg[:], uint64(time.Now().Unix()/3600+d))
		m.Write(msg[:])
		sum := m.Sum(nil)
		off := sum[len(sum)-1] & 0x0f
		out = append(out, fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[off:off+4])&0x7fffffff)%1000000))
	}
	return out
}

// A one-time code typed with <totp> is a secret value: the field shows bullets and the masker
// hides the code. Many sign-in pages draw the code they receive one digit per box (a hidden or
// transparent input and a row of slots, as the common OTP-input components do). Each slot holds one
// digit, which no masker can tie to the code, so the snapshot shows the code digit by digit. (The
// screenshot is checked too; there the input lies over the slots and its mask covers them.)
// Snapshots join runs of short text nodes and mask the join, so the code is hidden there too.
func TestReviewTOTPCodeShownInSlots(t *testing.T) {
	v := recVault(t)
	domains := []string{"app.test"}
	if _, err := v.Put(vault.PutRequest{Name: "VOTP", Kind: vault.KindTOTPSeed,
		Value: []byte("otpauth://totp/App:ana?secret=" + sec2Seed + "&period=3600"),
		Scope: vault.ScopeUpdate{Domains: &domains}, Actor: vault.ActorCLI}); err != nil {
		t.Fatal(err)
	}
	r := startRigWith(t, func(o *runtime.Options) {
		o.Vault, o.NoVault = v, false
		o.Config.Secrets.Source = runtime.SourceVaultHost
	})
	r.svcSite.HandleFunc("app.test", "GET /sec2/otp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Verify</title>
<style>body{margin:20px;font:28px sans-serif;background:#fff}#slots span{display:inline-block;width:40px;color:#0096ff}</style>
<input id="otp" inputmode="numeric" autocomplete="one-time-code" aria-label="Code" style="position:absolute;left:20px;top:20px;width:240px;height:40px;font-size:28px;border:0;color:transparent;background:transparent;caret-color:transparent">
<div id="slots"><span></span><span></span><span></span><span></span><span></span><span></span></div>
<script>const otp = document.getElementById('otp');
otp.addEventListener('input', () => document.querySelectorAll('#slots span').forEach((s, i) => s.textContent = otp.value[i] || ''));</script>`)
	})
	r.must("open", `{"url":"https://app.test/sec2/otp"}`)
	r.must("fill", `{"target":"#otp","value":"<totp>VOTP</totp>"}`)
	snap := r.must("snapshot", `{"mode":"full"}`)
	flat := regexp.MustCompile(`\D`).ReplaceAllString(snap, "")
	for _, c := range sec2Codes() {
		if strings.Contains(flat, c) {
			t.Errorf("the snapshot shows the typed one-time code %s digit by digit:\n%s", c, snap)
		}
	}
	img, _ := r.pixelsOf(`{"format":"png"}`)
	if n := countNear(img, textBlue, 24); n > 0 {
		t.Errorf("the screenshot shows the digits of the typed one-time code (%d pixels of their colour)", n)
	}
}

// Network logs are masked, encodings of a value included. A response body in UTF-16 (a
// text/plain; charset=utf-16le answer) is shown as its raw bytes, each character followed by a
// NUL, which the masker would not recognise: bodies are decoded by their charset (or byte order
// mark) before they are masked, so the network tool must not show a typed secret such an answer
// echoes.
func TestReviewNetworkShowsUTF16Secret(t *testing.T) {
	r := startRig(t)
	r.svcSite.HandleFunc("app.test", "GET /sec2/login", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Sign in</title>
<form onsubmit="event.preventDefault()"><input id="pw" type="password" aria-label="Password"></form>
<button id="go" type="button">Go</button><p id="out"></p>
<script>document.getElementById('go').onclick = async () => {
  await fetch('/sec2/u16?k=' + encodeURIComponent(document.getElementById('pw').value)).then(r => r.text());
  document.getElementById('out').textContent = 'done'; };</script>`)
	})
	r.svcSite.HandleFunc("app.test", "GET /sec2/u16", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-16le")
		for _, c := range utf16.Encode([]rune("welcome " + req.URL.Query().Get("k"))) {
			_ = binary.Write(w, binary.LittleEndian, c)
		}
	})
	r.must("open", `{"url":"https://app.test/sec2/login"}`)
	r.must("fill", `{"target":"#pw","value":"<secret>APP_PASS</secret>"}`)
	afterTyping()
	r.must("click", `{"target":"#go"}`)
	r.must("wait", `{"for":"text","value":"done"}`)
	list := r.must("network", `{"action":"list","filter":{"scope":"session"}}`)
	m := regexp.MustCompile(`(?m)^(r\d+) .*sec2/u16`).FindStringSubmatch(list)
	if m == nil {
		t.Fatalf("the echo request is not listed:\n%s", list)
	}
	out := r.must("network", `{"action":"get","id":"`+m[1]+`","body":true}`)
	if strings.Contains(strings.ReplaceAll(out, "\x00", ""), reviewPass) {
		t.Errorf("network get shows the typed secret, one NUL between characters: %q", out[max(0, strings.Index(out, "resp body")):])
	}
}
