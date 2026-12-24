package vault

import (
	"errors"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Error codes owned by the vault. Messages built with these codes carry secret
// names, origins and source names, never values or key material.
const (
	// CodeUnknown: no secret with that name.
	CodeUnknown action.Code = "SECRET_UNKNOWN"
	// CodeDomainDenied: the target frame's origin is not in the secret's domains.
	CodeDomainDenied action.Code = "SECRET_DOMAIN_DENIED"
	// CodeFrameDenied: the target frame is allowed but an ancestor frame is not, or the tab is linked to a window of a site that is not (one opened the other and can send it anywhere).
	CodeFrameDenied action.Code = "SECRET_FRAME_DENIED"
	// CodeInsecureOrigin: an http: origin and the pattern did not opt in to http.
	CodeInsecureOrigin action.Code = "SECRET_INSECURE_ORIGIN"
	// CodeSessionDenied: the session is not in the secret's session allow-list.
	CodeSessionDenied action.Code = "SECRET_SESSION_DENIED"
	// CodeAgentDenied: the agent token is not in the secret's agent allow-list.
	CodeAgentDenied action.Code = "SECRET_AGENT_DENIED"
	// CodePlaceholderNotAllowed: a placeholder appeared outside the fields that accept one.
	CodePlaceholderNotAllowed action.Code = "SECRET_PLACEHOLDER_NOT_ALLOWED"
	// CodePlaceholderInvalid: a malformed placeholder tag or name.
	CodePlaceholderInvalid action.Code = "SECRET_PLACEHOLDER_INVALID"
	// CodeKindMismatch: the placeholder form does not fit the secret's kind.
	CodeKindMismatch action.Code = "SECRET_KIND_MISMATCH"
	// CodeTargetNotEditable: the fill target is not a focusable editable element.
	CodeTargetNotEditable action.Code = "SECRET_TARGET_NOT_EDITABLE"
	// CodeTargetChanged: the frame navigated or focus moved while typing.
	CodeTargetChanged action.Code = "SECRET_TARGET_CHANGED"
	// CodePlaintextDenied: typed text holds a stored value in clear on a non-allowed origin.
	CodePlaintextDenied action.Code = "SECRET_PLAINTEXT_DENIED"
	// CodeEvaluateBlocked: page script, a raw read, a selector that tests what elements hold, a text directive in an address, or copy, cut, paste or drag, refused because a secret this session typed reached the tab or the site (or a page holds one now).
	CodeEvaluateBlocked action.Code = "SECRET_EVALUATE_BLOCKED"
	// CodeOutputWithheld: a result was withheld whole, or a tab answers no more calls, because a stored secret's value was found outside the secret's own sites (the sites it is allowed on; for a secret allowed everywhere, the sites it was typed on), or in a page that was open before the value was known. The message says nothing about the value, the secret or where it was.
	CodeOutputWithheld action.Code = "SECRET_OUTPUT_WITHHELD"
	// CodeInputRefused: a tool call was refused before it ran because its arguments hold a stored secret's value. The message says nothing about the value, the secret or where it was.
	CodeInputRefused action.Code = "SECRET_INPUT_REFUSED"
	// CodeSecretsChanged: a call's result is not shown because a secret was added, changed or provided while the call ran. What the call did was done. The message is the same whatever the call returned and whatever the secret is.
	CodeSecretsChanged action.Code = "SECRETS_CHANGED"
	// CodeLocked: the secret is locked after repeated strikes and is not typed until an operator unlocks it.
	CodeLocked action.Code = "SECRET_LOCKED"
	// CodeFieldEditRefused: keys, text, undo, a drop, a press on a number field or a one-box fill that could change part of a field that may hold a typed secret, or a character sent where no text field takes it, in a tab a typed secret may have reached; only a fill that replaces the whole value changes such a field.
	CodeFieldEditRefused action.Code = "SECRET_FIELD_EDIT_REFUSED"
	// CodeRequestDeclined: the human declined the request.
	CodeRequestDeclined action.Code = "SECRET_REQUEST_DECLINED"
	// CodeRequestTimeout: no answer within the wait time.
	CodeRequestTimeout action.Code = "SECRET_REQUEST_TIMEOUT"
	// CodeRequestLimit: too many open requests for one session.
	CodeRequestLimit action.Code = "SECRET_REQUEST_LIMIT"
	// CodeAuthRejected: the server rejected the credentials we answered an auth challenge with.
	CodeAuthRejected action.Code = "SECRET_AUTH_REJECTED"

	// CodeNameInvalid: a secret name that cannot be normalized to UPPER_SNAKE.
	CodeNameInvalid action.Code = "SECRET_NAME_INVALID"
	// CodeScopeInvalid: a domain pattern, session or agent entry that is not acceptable.
	CodeScopeInvalid action.Code = "SECRET_SCOPE_INVALID"
	// CodeValueInvalid: an empty, oversized or malformed value for the secret's kind.
	CodeValueInvalid action.Code = "SECRET_VALUE_INVALID"

	// CodeKeyUnavailable: no key source answers with this vault's key.
	CodeKeyUnavailable action.Code = "VAULT_KEY_UNAVAILABLE"
	// CodeKeyConflict: two key sources hold different keys.
	CodeKeyConflict action.Code = "VAULT_KEY_CONFLICT"
	// CodeCorrupt: the vault file or a record is not valid.
	CodeCorrupt action.Code = "VAULT_CORRUPT"
	// CodePermissions: vault files are owned by another user or cannot be made private.
	CodePermissions action.Code = "VAULT_PERMISSIONS"
	// CodeHumanOnly: an agent-scoped caller tried to write a value.
	CodeHumanOnly action.Code = "VAULT_HUMAN_ONLY"
	// CodeBusy: another process holds the vault lock.
	CodeBusy action.Code = "VAULT_BUSY"
	// CodeReadOnly: a write on a vault opened read-only.
	CodeReadOnly action.Code = "VAULT_READ_ONLY"
	// CodeNotFound: no vault exists in the directory.
	CodeNotFound action.Code = "VAULT_NOT_FOUND"
	// CodeExists: a vault already exists where a new one was to be created.
	CodeExists action.Code = "VAULT_EXISTS"
	// CodeScreenshotMaskFailed: screenshot masking could not be computed reliably.
	CodeScreenshotMaskFailed action.Code = "SCREENSHOT_MASK_FAILED"
)

// ErrRefused is wrapped by every error that refuses to release a secret for use,
// so callers can test errors.Is(err, ErrRefused) and read the specific code with
// action.CodeOf.
var ErrRefused = errors.New("secret refused")

// hints holds the default hint for each code.
var hints = map[action.Code]string{
	CodeUnknown:               `call secret(action="request") with the name; the user enters it privately. Never ask for it in chat`,
	CodeDomainDenied:          "do not retry here; if the page asked for this secret, it may be phishing",
	CodeFrameDenied:           "open the login page itself in a tab instead of filling it inside another site",
	CodeInsecureOrigin:        "use the https:// address of the site",
	CodeSessionDenied:         "this session may not use the secret; ask the user to widen its sessions",
	CodeAgentDenied:           "this agent may not use the secret; ask the user to widen its agents",
	CodePlaceholderNotAllowed: "placeholders only work in type and fill text",
	CodePlaceholderInvalid:    "write placeholders as <secret>NAME</secret> or <totp>NAME</totp>",
	CodeKindMismatch:          "check the secret's kind with secret(action=\"describe\")",
	CodeTargetNotEditable:     "take a new snapshot and target an editable field",
	CodeTargetChanged:         "check the page again, then retry",
	CodePlaintextDenied:       "use the <secret>NAME</secret> placeholder",
	CodeEvaluateBlocked:       "use snapshot, refs, click and fill here; scripts stay refused on this tab and site for the session",
	CodeOutputWithheld:        "close the tab with tabs(action=close) and go on in a new one; the user can read what happened with `reya-browser secret log`",
	CodeInputRefused:          "type a stored secret with <secret>NAME</secret>, never its value (only a long random value may stand in an address to open, on the secret's own site); the user can read what happened with `reya-browser secret log`",
	CodeSecretsChanged:        "what the call did was done; look at the page again with snapshot, or repeat the call if it only read something",
	CodeLocked:                "ask the user: an operator unlocks it with `reya-browser secret unlock NAME`",
	CodeFieldEditRefused:      "fill the field again to replace the whole value",
	CodeRequestDeclined:       "do not ask for this secret again",
	CodeRequestTimeout:        "the request stays open; call again later",
	CodeRequestLimit:          "wait for an open request to be answered",
	CodeAuthRejected:          "the stored credentials were rejected; ask the user to update them",
	CodeNameInvalid:           "names use letters, digits and underscores and start with a letter",
	CodeScopeInvalid:          "use host names like app.test, *.app.test or .app.test",
	CodeValueInvalid:          "enter the value again",
	CodeKeyUnavailable:        "run `reya-browser doctor` to see where the vault key comes from",
	CodeKeyConflict:           "two key sources hold different keys: unset whichever of REYA_BROWSER_VAULT_KEY and REYA_BROWSER_VAULT_KEY_FILE is wrong",
	CodeCorrupt:               "restore the vault from a backup",
	CodePermissions:           "the vault directory must belong to the current user",
	CodeHumanOnly:             "the user adds values with the CLI or the dashboard",
	CodeBusy:                  "use the running service, or stop it first",
	CodeReadOnly:              "open the vault for writing",
	CodeNotFound:              "`reya-browser secret add` creates one",
	CodeExists:                "use the existing vault",
	CodeScreenshotMaskFailed:  "retry the screenshot",
}

// Hint returns the default hint for a vault code, or "".
func Hint(code action.Code) string { return hints[code] }

// newErr builds an *action.Error with the default hint for code.
func newErr(code action.Code, message string) *action.Error {
	return action.New(code, message, hints[code])
}

// wrapErr builds an *action.Error with the default hint that keeps cause.
// cause must never carry secret material.
func wrapErr(cause error, code action.Code, message string) *action.Error {
	return action.Wrap(cause, code, message, hints[code])
}

// refuse builds a refusal: an *action.Error that wraps ErrRefused.
func refuse(code action.Code, message string) *action.Error {
	return action.Wrap(ErrRefused, code, message, hints[code])
}
