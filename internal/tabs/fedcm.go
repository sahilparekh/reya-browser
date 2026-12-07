package tabs

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fedcm"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// FedCMAccount is one account a sign-in dialog offers.
type FedCMAccount struct {
	Index      int    `json:"index"`
	AccountID  string `json:"account_id"`
	Email      string `json:"email"`
	Name       string `json:"name"`
	LoginState string `json:"login_state"`
	IdP        string `json:"idp"`
}

// onFedCMShown holds a sign-in dialog for the agent, or answers it by the
// person's auto-select rule for this site and provider.
func (t *Tracker) onFedCMShown(s *cdp.Session, id target.ID, p fedcm.EventDialogShown) {
	accounts := make([]FedCMAccount, 0, len(p.Accounts))
	idp := ""
	for i, a := range p.Accounts {
		if a == nil {
			continue
		}
		accounts = append(accounts, FedCMAccount{Index: i, AccountID: a.AccountID, Email: a.Email, Name: a.Name,
			LoginState: string(a.LoginState), IdP: a.IdpConfigURL})
		if idp == "" {
			idp = hostOf(a.IdpConfigURL)
		}
	}
	var tab, site string
	var d *pendingDialog
	auto := -1
	st := t.o.Known.Now() // the dialog's stamp (Options.Known)
	t.locked(func() {
		if t.closed {
			return
		}
		if r := t.byTarget[id]; r != nil {
			tab, site = r.id, originOf(t.urlLocked(r))
		}
		d = &pendingDialog{
			Dialog: Dialog{ID: t.newDialogIDLocked(DialogFedCM), Kind: DialogFedCM, Tab: tab, DialogType: string(p.DialogType),
				Title: p.Title, Subtitle: p.Subtitle, Accounts: accounts, OpenedAt: time.Now(), stamp: st},
			opened: time.Now(), session: s, dialogID: p.DialogID,
		}
		d.Private = t.privateNow()
		t.pending[d.ID] = d
		t.notifyLocked()
		if p.DialogType == fedcm.DialogTypeAccountChooser {
			auto = autoAccount(t.o.FedCM.AutoSelect, site, accounts)
		}
	})
	if d == nil {
		return // closed
	}
	data := map[string]any{"id": d.ID, "dialog_type": d.DialogType, "title": d.Title, "accounts": accounts, "idp": idp}
	if auto >= 0 {
		acc := accounts[auto]
		t.do(func() {
			ctx, cancel := t.callCtx()
			defer cancel()
			if !lockedGet(t, func() bool { return t.takeLocked(d) }) {
				return
			}
			if _, err := cdproto.Call(ctx, s, fedcm.SelectAccount, fedcm.SelectAccountParams{DialogID: p.DialogID, AccountIndex: int64(acc.Index)}); err != nil {
				t.log.Warn("tabs: choosing a sign-in account automatically failed", "err", err)
				if s.Err() != nil {
					return
				}
				// The agent has to answer it.
				t.locked(func() { t.restoreLocked(d) })
				data["auto_failed"] = acc.Email
				t.emit(Notice{Type: EventFedCMShown, Tab: tab, Text: "choosing an account automatically failed; " +
					textFedCMShown(d.ID, tab, d.DialogType, idp, accounts), Data: data, stamp: st})
				return
			}
			data["auto_selected"] = acc.Email
			t.emit(Notice{Type: EventFedCMShown, Tab: tab,
				Text: fmt.Sprintf("Sign-in dialog %s (FedCM, %s) on %s: chose %s automatically for %s (set by the user)", d.ID, hostOf(acc.IdP), tab, acc.Email, site),
				Data: data, stamp: st})
		})
		return
	}
	t.emit(Notice{Type: EventFedCMShown, Tab: tab, Text: textFedCMShown(d.ID, tab, d.DialogType, idp, accounts), Data: data, stamp: st})
}

// parseAutoRule splits an AutoSelect key into the site's origin and the
// provider's host.
func parseAutoRule(key string) (site, provider string, ok bool) {
	f := strings.Fields(key)
	if len(f) != 2 {
		return "", "", false
	}
	site = f[0]
	if !strings.Contains(site, "://") {
		site = "https://" + site
	}
	site = originOf(site)
	provider = strings.ToLower(strings.TrimSuffix(f[1], "."))
	if site == "null" || provider == "" || strings.ContainsAny(provider, "/:") {
		return "", "", false
	}
	return site, provider, true
}

// autoAccount returns the position in accounts of the account a rule
// chooses for site, or -1. A rule applies only to its own site, and only
// accounts of its own provider are matched; if rules disagree nothing is
// chosen.
func autoAccount(rules map[string]string, site string, accounts []FedCMAccount) int {
	if site == "" || site == "null" {
		return -1
	}
	found := -1
	for key, want := range rules {
		rs, provider, ok := parseAutoRule(key)
		if !ok || rs != site {
			continue
		}
		want = strings.TrimSpace(want)
		for i, a := range accounts {
			if !strings.EqualFold(hostOf(a.IdP), provider) {
				continue
			}
			if strings.EqualFold(a.Email, want) || strings.EqualFold(a.AccountID, want) {
				if found >= 0 && found != i {
					return -1
				}
				found = i
			}
		}
	}
	return found
}

func (t *Tracker) onFedCMClosed(dialogID string) {
	d := lockedGet(t, func() *pendingDialog {
		var d *pendingDialog
		for _, x := range t.pending {
			if x.Kind == DialogFedCM && x.dialogID == dialogID {
				d = x
			}
		}
		if d != nil {
			delete(t.pending, d.ID)
			t.notifyLocked()
		}
		return d
	})
	if d == nil {
		return
	}
	t.emit(Notice{Type: EventFedCMClosed, Tab: d.Tab, Text: fmt.Sprintf("sign-in dialog %s on %s closed", d.ID, d.Tab),
		Data: map[string]any{"id": d.ID, "dialog_type": d.DialogType}})
}

// matchAccount finds an account by index, email or account id (case does
// not matter).
func matchAccount(accounts []FedCMAccount, want string) (int, bool) {
	want = strings.TrimSpace(want)
	if i, err := strconv.Atoi(want); err == nil {
		return i, i >= 0 && i < len(accounts)
	}
	for i, a := range accounts {
		if strings.EqualFold(a.Email, want) || strings.EqualFold(a.AccountID, want) {
			return i, true
		}
	}
	return 0, false
}

func accountList(accounts []FedCMAccount) string {
	parts := make([]string, len(accounts))
	for i, a := range accounts {
		parts[i] = fmt.Sprintf("[%d] %s", a.Index, a.Email)
	}
	return strings.Join(parts, ", ")
}

func (t *Tracker) answerFedCM(ctx context.Context, d *pendingDialog, req DialogRequest) (DialogResult, error) {
	if req.Text != nil || len(req.Paths) > 0 {
		return DialogResult{}, action.New(CodeDialogKindMismatch, d.ID+" is a sign-in dialog; it takes no text or files",
			fmt.Sprintf("dialog(action=choose, id=%s, account=…)", d.ID))
	}
	var call func() error
	res := DialogResult{Action: req.Action}
	switch req.Action {
	case DialogDismiss:
		call = func() error {
			no := false
			_, err := cdproto.Call(ctx, d.session, fedcm.DismissDialog, fedcm.DismissDialogParams{DialogID: d.dialogID, TriggerCooldown: &no})
			return err
		}
	case DialogChoose, DialogAccept:
		switch fedcm.DialogType(d.DialogType) {
		case fedcm.DialogTypeAccountChooser:
			idx := 0
			if req.Action == DialogChoose || req.Account != "" {
				if req.Account == "" {
					return DialogResult{}, action.New(CodeInvalidArgs, "choose needs an account",
						fmt.Sprintf("Pass account: %s", accountList(d.Accounts)))
				}
				i, ok := matchAccount(d.Accounts, req.Account)
				if !ok {
					return DialogResult{}, action.New(CodeFedCMAccountNotFound,
						fmt.Sprintf("%s offers no account %q", d.ID, req.Account),
						fmt.Sprintf("Accounts: %s; pass an index, email or account id.", accountList(d.Accounts)))
				}
				idx = i
			} else if len(d.Accounts) != 1 {
				return DialogResult{}, action.New(CodeFedCMChooseAccount,
					fmt.Sprintf("%s offers %d accounts", d.ID, len(d.Accounts)),
					fmt.Sprintf("dialog(action=choose, id=%s, account=…) with one of: %s", d.ID, accountList(d.Accounts)))
			}
			acc := d.Accounts[idx]
			res.Account = &acc
			res.Action = DialogChoose
			call = func() error {
				_, err := cdproto.Call(ctx, d.session, fedcm.SelectAccount, fedcm.SelectAccountParams{DialogID: d.dialogID, AccountIndex: int64(acc.Index)})
				return err
			}
		case fedcm.DialogTypeConfirmIdpLogin:
			if req.Action == DialogChoose {
				return DialogResult{}, action.New(CodeDialogKindMismatch, d.ID+" asks to sign in to the provider first; it has no accounts yet",
					fmt.Sprintf("dialog(action=accept, id=%s) opens the provider's login window.", d.ID))
			}
			call = func() error {
				t.locked(func() { t.fedcmLogin[d.Tab] = time.Now() })
				_, err := cdproto.Call(ctx, d.session, fedcm.ClickDialogButton, fedcm.ClickDialogButtonParams{DialogID: d.dialogID, DialogButton: fedcm.DialogButtonConfirmIdpLoginContinue})
				return err
			}
		case fedcm.DialogTypeError:
			if req.Action == DialogChoose {
				return DialogResult{}, action.New(CodeDialogKindMismatch, d.ID+" shows a sign-in error; there is nothing to choose",
					fmt.Sprintf("dialog(action=accept, id=%s) closes it.", d.ID))
			}
			call = func() error {
				_, err := cdproto.Call(ctx, d.session, fedcm.ClickDialogButton, fedcm.ClickDialogButtonParams{DialogID: d.dialogID, DialogButton: fedcm.DialogButtonErrorGotIt})
				return err
			}
		default: // AutoReauthn: the browser finishes it by itself.
			return DialogResult{Action: "none"}, nil
		}
	}
	if !lockedGet(t, func() bool { return t.takeLocked(d) }) {
		return DialogResult{}, action.New(CodeNoDialog, d.ID+" was already answered or closed", "dialog(action=list) shows what is pending.")
	}
	if err := call(); err != nil {
		if d.session.Err() == nil {
			t.locked(func() { t.restoreLocked(d) })
		}
		return DialogResult{}, agentErr(err, CodeNoDialog, "answering "+d.ID+" failed", "dialog(action=list) shows whether it is still pending.")
	}
	return res, nil
}
