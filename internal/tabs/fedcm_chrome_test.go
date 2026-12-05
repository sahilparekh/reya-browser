package tabs_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/tabs"
	"github.com/sahilparekh/reya-browser/internal/testsite"
)

// idpState is the fixture identity provider's switches.
type idpState struct {
	fail     atomic.Bool
	accounts atomic.Int32 // how many accounts the provider lists (1 or 2)
	asserted atomic.Value // last account id asserted
}

// fedcmIdP serves a minimal FedCM identity provider on idp.test.
func fedcmIdP(st *idpState) func(*testsite.Site) {
	st.accounts.Store(2)
	jsonOut := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	return func(s *testsite.Site) {
		s.HandleFunc("idp.test", "/.well-known/web-identity", func(w http.ResponseWriter, r *http.Request) {
			jsonOut(w, map[string]any{"provider_urls": []string{"https://idp.test/tabs/fedcm/config.json"}})
		})
		s.HandleFunc("idp.test", "/tabs/fedcm/config.json", func(w http.ResponseWriter, r *http.Request) {
			jsonOut(w, map[string]any{
				"accounts_endpoint":        "/tabs/fedcm/accounts",
				"client_metadata_endpoint": "/tabs/fedcm/client_metadata",
				"id_assertion_endpoint":    "/tabs/fedcm/assert",
				"login_url":                "/tabs/fedcm/login",
			})
		})
		s.HandleFunc("idp.test", "/tabs/fedcm/login", func(w http.ResponseWriter, r *http.Request) {
			http.SetCookie(w, &http.Cookie{Name: "idp_sid", Value: "s1", Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteNoneMode})
			w.Header().Set("Set-Login", "logged-in")
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte(`<!doctype html><title>IdP login</title><p id="done">Signed in to IdP</p>` +
				`<button id="continue" onclick="IdentityProvider.close()">Continue</button>`))
		})
		s.HandleFunc("idp.test", "/tabs/fedcm/logout", func(w http.ResponseWriter, r *http.Request) {
			// Ends the provider session but leaves the browser's login status.
			http.SetCookie(w, &http.Cookie{Name: "idp_sid", Value: "", Path: "/", Secure: true, MaxAge: -1, SameSite: http.SameSiteNoneMode})
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte(`<!doctype html><title>IdP logout</title><p>Signed out</p>`))
		})
		s.HandleFunc("idp.test", "/tabs/fedcm/accounts", func(w http.ResponseWriter, r *http.Request) {
			if _, err := r.Cookie("idp_sid"); err != nil || r.Header.Get("Sec-Fetch-Dest") != "webidentity" {
				jsonOut(w, map[string]any{"accounts": []any{}})
				return
			}
			accts := []any{map[string]any{"id": "u1", "name": "Ana Test", "given_name": "Ana", "email": "ana@idp.test",
				"picture": "https://idp.test/tabs/a.png", "approved_clients": []string{"app-client"}}}
			if st.accounts.Load() > 1 {
				accts = append(accts, map[string]any{"id": "u2", "name": "Bob Test", "given_name": "Bob", "email": "bob@idp.test",
					"picture": "https://idp.test/tabs/b.png"})
			}
			jsonOut(w, map[string]any{"accounts": accts})
		})
		s.HandleFunc("idp.test", "/tabs/fedcm/client_metadata", func(w http.ResponseWriter, r *http.Request) {
			jsonOut(w, map[string]any{"privacy_policy_url": "https://app.test/privacy", "terms_of_service_url": "https://app.test/tos"})
		})
		s.HandleFunc("idp.test", "/tabs/fedcm/assert", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", "https://app.test")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			if r.Method != http.MethodPost || r.Header.Get("Origin") != "https://app.test" {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			r.ParseForm()
			if st.fail.Load() {
				jsonOut(w, map[string]any{"error": map[string]any{"code": "access_denied"}})
				return
			}
			st.asserted.Store(r.PostForm.Get("account_id"))
			jsonOut(w, map[string]any{"token": "tok-" + r.PostForm.Get("account_id")})
		})
	}
}

// signInToIdP gives the browser a provider session.
func (env *browserEnv) signInToIdP() {
	env.t.Helper()
	env.goTo("https://idp.test/tabs/fedcm/login")
}

func TestChromeFedCMAccountChooser(t *testing.T) {
	st := &idpState{}
	env := startBrowser(t, fedcmIdP(st), func(o *tabs.Options) { o.FedCM.NoRejectionDelay = true })
	ctx := env.ctx(40 * time.Second)
	env.signInToIdP()
	t1 := env.goTo("https://app.test/tabs/fedcm.html")
	env.tr.TakeNotices()
	env.click(t1, "#signin")
	n := env.waitNotice(tabs.EventFedCMShown, nil)
	if n.Data["dialog_type"] != "AccountChooser" || n.Tab != t1 || !strings.Contains(n.Text, "ana@idp.test") || !strings.Contains(n.Text, "bob@idp.test") {
		t.Fatalf("shown notice %+v", n)
	}
	id := dialogID(n)
	// accept on two accounts asks which one.
	if _, err := env.tr.HandleDialog(ctx, tabs.DialogRequest{Action: tabs.DialogAccept, ID: id}); codeOf(err) != tabs.CodeFedCMChooseAccount {
		t.Errorf("accept on two accounts: %v", err)
	}
	if _, err := env.tr.HandleDialog(ctx, tabs.DialogRequest{Action: tabs.DialogChoose, ID: id, Account: "carol@idp.test"}); codeOf(err) != tabs.CodeFedCMAccountNotFound {
		t.Errorf("unknown account: %v", err)
	}
	// dismiss, and the dialog comes back on the next click (no cooldown).
	if _, err := env.tr.HandleDialog(ctx, tabs.DialogRequest{Action: tabs.DialogDismiss, ID: id}); err != nil {
		t.Fatal(err)
	}
	env.waitText(t1, "#status", "cancelled")
	env.click(t1, "#signin")
	env.waitFor("a second sign-in dialog", func() bool { return len(env.tr.Dialogs()) == 1 })
	res, err := env.tr.HandleDialog(ctx, tabs.DialogRequest{Action: tabs.DialogChoose, ID: env.tr.Dialogs()[0].ID, Account: "ANA@idp.test"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Account == nil || res.Account.Index != 0 {
		t.Errorf("chose %+v", res.Account)
	}
	env.waitText(t1, "#status", "Signed in with tok-u1")
	env.assertCleanAudit()
}

func TestChromeFedCMAutoSelectAndError(t *testing.T) {
	st := &idpState{}
	env := startBrowser(t, fedcmIdP(st), func(o *tabs.Options) {
		o.FedCM.NoRejectionDelay = true
		o.FedCM.AutoSelect = map[string]string{"https://app.test idp.test": "bob@idp.test"}
	})
	env.signInToIdP()
	t1 := env.goTo("https://app.test/tabs/fedcm.html")
	env.click(t1, "#signin")
	n := env.waitNotice(tabs.EventFedCMShown, nil)
	if n.Data["auto_selected"] != "bob@idp.test" {
		t.Errorf("notice %+v", n)
	}
	env.waitText(t1, "#status", "Signed in with tok-u2")

	// The provider refuses: an error dialog, closed with accept.
	st.fail.Store(true)
	env.tr.TakeNotices()
	env.click(t1, "#signin")
	n = env.waitNotice(tabs.EventFedCMShown, func(n tabs.Notice) bool { return n.Data["dialog_type"] == "Error" })
	if _, err := env.tr.HandleDialog(env.ctx(20*time.Second), tabs.DialogRequest{Action: tabs.DialogAccept, ID: dialogID(n)}); err != nil {
		t.Fatal(err)
	}
	env.waitText(t1, "#status", "cancelled")
}

func TestChromeFedCMInNewTab(t *testing.T) {
	st := &idpState{}
	env := startBrowser(t, fedcmIdP(st), func(o *tabs.Options) { o.FedCM.NoRejectionDelay = true })
	env.signInToIdP()
	t2 := env.newTab("https://app.test/tabs/fedcm.html")
	env.click(t2, "#signin")
	n := env.waitNotice(tabs.EventFedCMShown, nil)
	if n.Tab != t2 {
		t.Errorf("dialog on %s, want %s", n.Tab, t2)
	}
}

func TestChromeFedCMAutoReauthn(t *testing.T) {
	st := &idpState{}
	env := startBrowser(t, fedcmIdP(st), func(o *tabs.Options) { o.FedCM.NoRejectionDelay = true })
	env.signInToIdP()
	t1 := env.goTo("https://app.test/tabs/fedcm.html?mediation=optional")
	env.click(t1, "#signin")
	n := env.waitNotice(tabs.EventFedCMShown, nil)
	if n.Data["dialog_type"] != "AutoReauthn" || !strings.Contains(n.Text, "by itself") {
		t.Fatalf("notice %+v", n)
	}
	// Nothing to do: the browser signs the returning account in, and the
	// dialog is not left pending.
	env.waitText(t1, "#status", "Signed in with tok-u1")
	env.waitFor("no pending dialog", func() bool { return len(env.tr.Dialogs()) == 0 })
	if err := env.tr.Blocked(t1); err != nil {
		t.Errorf("blocked after reauthentication: %v", err)
	}
}

func TestChromeFedCMSignInToProviderFirst(t *testing.T) {
	st := &idpState{}
	env := startBrowser(t, fedcmIdP(st), func(o *tabs.Options) { o.FedCM.NoRejectionDelay = true })
	ctx := env.ctx(40 * time.Second)
	env.signInToIdP()
	env.goTo("https://idp.test/tabs/fedcm/logout")
	t1 := env.goTo("https://app.test/tabs/fedcm.html")
	env.click(t1, "#signin")
	n := env.waitNotice(tabs.EventFedCMShown, nil)
	if n.Data["dialog_type"] != "ConfirmIdpLogin" {
		t.Skipf("this Chrome shows %v instead of asking to sign in to the provider first", n.Data["dialog_type"])
	}
	if _, err := env.tr.HandleDialog(ctx, tabs.DialogRequest{Action: tabs.DialogChoose, ID: dialogID(n), Account: "0"}); codeOf(err) != tabs.CodeDialogKindMismatch {
		t.Errorf("choose before login: %v", err)
	}
	if _, err := env.tr.HandleDialog(ctx, tabs.DialogRequest{Action: tabs.DialogAccept, ID: dialogID(n)}); err != nil {
		t.Fatal(err)
	}
	// The provider's login page opens and is followed.
	env.waitFor("the login popup", func() bool { return env.tr.ActiveTab() != t1 })
	login := env.tr.ActiveTab()
	info, _ := env.tr.Tab(login)
	if info.Origin != tabs.OriginFedCM || info.Opener == nil || *info.Opener != t1 {
		t.Errorf("login popup %+v", info)
	}
	env.waitText(login, "#done", "Signed in to IdP")
	env.clickToClose(login, "#continue")
	env.waitFor("the return to t1", func() bool { return env.tr.ActiveTab() == t1 })
	n = env.waitNotice(tabs.EventFedCMShown, func(n tabs.Notice) bool { return n.Data["dialog_type"] == "AccountChooser" })
	if _, err := env.tr.HandleDialog(ctx, tabs.DialogRequest{Action: tabs.DialogChoose, ID: dialogID(n), Account: "u1"}); err != nil {
		t.Fatal(err)
	}
	env.waitText(t1, "#status", "Signed in with tok-u1")
}

// dialogID is the id a dialog notice carries.
func dialogID(n tabs.Notice) string {
	id, _ := n.Data["id"].(string)
	return id
}
