package tabs

import (
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
)

// Event types published on the bus and carried by notices.
const (
	EventTabOpened       = "tab.opened"
	EventTabClosed       = "tab.closed"
	EventTabCrashed      = "tab.crashed"
	EventPopupBlocked    = "popup.blocked"
	EventDialogOpened    = "dialog.opened"
	EventDialogAuto      = "dialog.auto"
	EventDialogClosed    = "dialog.closed"
	EventFedCMShown      = "fedcm.shown"
	EventFedCMClosed     = "fedcm.closed"
	EventChooserOpened   = "filechooser.opened"
	EventDownloadStarted = "download.started"
	EventDownloadDone    = "download.done"
	EventDownloadFailed  = "download.failed"
	EventDialogTimedOut  = "dialog.timeout"
	// EventInternalError is published (on the bus only) when the tracker
	// recovered from an internal failure.
	EventInternalError = "tabs.internal_error"
)

// Notice is one thing the agent should hear about, in one line, with the
// event's data.
type Notice struct {
	// Seq orders the tracker's notices (it is not the bus sequence).
	Seq  uint64         `json:"seq"`
	Type string         `json:"type"`
	Tab  string         `json:"tab,omitempty"`
	Text string         `json:"text"`
	Data map[string]any `json:"data,omitempty"`

	busOnly bool // published, not kept for the agent
	// stamp is the clock's count read before the notice's text was judged (Options.Known);
	// zero is filled in when the notice is recorded or published.
	stamp uint64
}

// clip shortens s to n runes, marking the cut.
func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

// shortURL clips a URL for a notice; empty and about:blank read as such. Callers pass the URL
// masked (Options.Mask), since the mask knows whole values only.
func shortURL(u string) string {
	if u == "" {
		return "about:blank"
	}
	return clip(u, 100)
}

func hostOf(u string) string {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" {
		return u
	}
	return p.Host
}

func quote(s string) string { return "'" + s + "'" }

// textTabOpened describes a new tab.
func textTabOpened(tab, opener, kind, origin, u string, followed bool) string {
	var b strings.Builder
	b.WriteString(tab)
	b.WriteString(" ")
	b.WriteString(kind)
	switch {
	case origin == "agent":
		b.WriteString(" opened: ")
	case opener != "":
		fmt.Fprintf(&b, " opened by %s: ", opener)
	default:
		b.WriteString(" opened outside the agent: ")
	}
	b.WriteString(shortURL(u))
	if followed {
		fmt.Fprintf(&b, " — you are now on %s", tab)
	} else if origin != "agent" {
		fmt.Fprintf(&b, " — not followed; tabs(action=switch, tab=%s) to use it", tab)
	}
	return b.String()
}

// textTabClosed describes a closed tab and where the agent is now.
func textTabClosed(tab, by, returnedTo, returnedURL string) string {
	var b strings.Builder
	b.WriteString(tab)
	switch by {
	case "page":
		b.WriteString(" closed itself")
	case "agent":
		b.WriteString(" closed")
	case "crash":
		b.WriteString(" crashed and closed")
	default:
		b.WriteString(" closed")
	}
	if returnedTo != "" {
		fmt.Fprintf(&b, "; back on %s, now at %s", returnedTo, shortURL(returnedURL))
	}
	return b.String()
}

// textTabOpenedClosed compacts an open and a close of the same tab.
func textTabOpenedClosed(tab, opener, u, returnedTo, returnedURL string, downloads []string) string {
	var b strings.Builder
	b.WriteString(tab)
	if opener != "" {
		fmt.Fprintf(&b, " (opened by %s at %s)", opener, shortURL(u))
	}
	b.WriteString(" opened and closed by itself")
	if len(downloads) > 0 {
		fmt.Fprintf(&b, "; it started download %s", strings.Join(downloads, ", "))
	}
	if returnedTo != "" {
		fmt.Fprintf(&b, "; you are on %s, now at %s", returnedTo, shortURL(returnedURL))
	}
	return b.String()
}

// burstTab is one tab of a burst notice.
type burstTab struct{ id, url string }

// textBurst describes several tabs opened by one action.
func textBurst(opener string, tabs []burstTab) string {
	parts := make([]string, len(tabs))
	for i, t := range tabs {
		parts[i] = fmt.Sprintf("%s (%s)", t.id, shortURL(t.url))
	}
	return fmt.Sprintf("the action on %s opened %d new tabs %s; still on %s — tabs(action=switch, tab=…) to the one you need",
		opener, len(tabs), strings.Join(parts, ", "), opener)
}

// textPopupBlocked describes a window.open that produced no tab.
func textPopupBlocked(tab, u string, gesture bool) string {
	s := fmt.Sprintf("a popup from %s to %s was blocked", tab, shortURL(u))
	if !gesture {
		s += " (it was not opened by a click)"
	}
	return s + " — click the control that opens it, or tabs(action=new, url=…)"
}

// textDialogOpened describes a JavaScript dialog that waits for the agent.
func textDialogOpened(id, typ, tab, msg string) string {
	return fmt.Sprintf("%s %s on %s: %s — dialog(action=accept|dismiss)", id, typ, tab, quote(clip(msg, 160)))
}

// textDialogAuto describes a dialog answered by policy.
func textDialogAuto(typ, tab, act, msg string) string {
	verb := "accepted"
	if act == PolicyDismiss {
		verb = "dismissed"
	}
	if msg == "" {
		return fmt.Sprintf("%s on %s was %s automatically", typ, tab, verb)
	}
	return fmt.Sprintf("%s on %s was %s automatically: %s", typ, tab, verb, quote(clip(msg, 160)))
}

// textDialogTimedOut describes a dialog dismissed because nobody answered.
func textDialogTimedOut(id, typ, tab string) string {
	return fmt.Sprintf("%s %s on %s got no answer and was dismissed", id, typ, tab)
}

// textFedCMShown describes a sign-in dialog.
func textFedCMShown(id, tab, dialogType, idp string, accounts []FedCMAccount) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Sign-in dialog %s (FedCM", id)
	if idp != "" {
		fmt.Fprintf(&b, ", %s", idp)
	}
	fmt.Fprintf(&b, ") on %s", tab)
	switch dialogType {
	case "AccountChooser":
		b.WriteString(":")
		for i, a := range accounts {
			if i == 5 {
				fmt.Fprintf(&b, " … %d more", len(accounts)-5)
				break
			}
			state := "returning"
			if a.LoginState == "SignUp" {
				state = "new"
			}
			fmt.Fprintf(&b, " [%d] %s (%s, %s)", a.Index, a.Email, a.Name, state)
		}
		b.WriteString(" — dialog(action=choose, account=…)")
	case "ConfirmIdpLogin":
		b.WriteString(" asks you to sign in to the identity provider first — dialog(action=accept) opens its login window")
	case "Error":
		b.WriteString(" shows a sign-in error — dialog(action=accept) closes it")
	case "AutoReauthn":
		b.WriteString(" is signing you in again by itself; nothing to do")
	default:
		fmt.Fprintf(&b, " (%s) — dialog(action=accept|dismiss)", dialogType)
	}
	return b.String()
}

// textChooser describes a file chooser nobody waited for.
func textChooser(id, tab, mode string) string {
	n := "one file"
	if mode == "selectMultiple" {
		n = "files"
	}
	return fmt.Sprintf("%s: the page on %s asks for %s — upload with paths, or dialog(action=accept, id=%s, paths=[…])", id, tab, n, id)
}

// humanBytes formats a size for a notice.
func humanBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	case n < 1024*1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(1024*1024*1024))
}

// textDownloadDone describes a finished download.
func textDownloadDone(id, name string, bytes int64, path string) string {
	return fmt.Sprintf("%s %s (%s) → %s", id, name, humanBytes(bytes), path)
}

// textDownloadStarted describes a download still running.
func textDownloadStarted(id, name, tab string) string {
	return fmt.Sprintf("%s %s started on %s — downloads(action=list) shows its progress", id, name, tab)
}

// textDownloadFailed describes a canceled or failed download.
func textDownloadFailed(id, name, state string) string {
	return fmt.Sprintf("%s %s %s", id, name, state)
}
