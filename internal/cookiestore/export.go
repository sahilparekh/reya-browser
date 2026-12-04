package cookiestore

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ErrValuesHidden means an export that needs cookie values got cookies read
// without Options.Values.
var ErrValuesHidden = errors.New("cookiestore: cookie values were not read; read with Values to export them")

// ExportReport says what an export left out.
type ExportReport struct {
	Written int `json:"written"`
	// Partitioned counts partitioned cookies, which the Netscape format
	// cannot express (skipped there).
	Partitioned int `json:"skipped_partitioned,omitempty"`
	// Unreadable counts cookies whose value could not be read (skipped).
	Unreadable int `json:"skipped_unreadable,omitempty"`
	// Unrepresentable counts cookies with a tab or line break in a field,
	// or a host that is not a plain host name or IP address (skipped from
	// the Netscape format).
	Unrepresentable int `json:"skipped_unrepresentable,omitempty"`
}

// WriteNetscape writes cookies in the Netscape cookies.txt format read by
// curl, wget and yt-dlp: one line per cookie with tab-separated domain,
// include-subdomains flag, path, secure flag, expiry (Unix seconds, 0 for
// a session cookie), name and value. HttpOnly cookies get the "#HttpOnly_"
// domain prefix. It needs revealed values: a cookie without one fails the
// whole export with ErrValuesHidden unless its value was undecryptable
// (then it is skipped and counted).
func WriteNetscape(w io.Writer, cookies []Cookie) (ExportReport, error) {
	var rep ExportReport
	bw := bufio.NewWriter(w)
	bw.WriteString("# Netscape HTTP Cookie File\n# This file holds cookie values: keep it private.\n\n")
	for i := range cookies {
		c := &cookies[i]
		if c.Partitioned() {
			rep.Partitioned++
			continue
		}
		v, ok := c.Value.Reveal()
		if !ok {
			if c.State == ValueUndecryptable {
				rep.Unreadable++
				continue
			}
			return rep, ErrValuesHidden
		}
		if strings.ContainsAny(c.Host+c.Path+c.Name+v, "\t\r\n") || !netscapeHost(c.Host) {
			rep.Unrepresentable++
			continue
		}
		dom := c.Host
		if c.HTTPOnly {
			dom = "#HttpOnly_" + dom
		}
		var exp int64
		if !c.Expires.IsZero() {
			exp = c.Expires.Unix()
		}
		path := c.Path
		if path == "" {
			path = "/"
		}
		fmt.Fprintf(bw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n", dom, upperBool(!c.HostOnly()), path, upperBool(c.Secure), exp, c.Name, v)
		rep.Written++
	}
	return rep, bw.Flush()
}

// netscapeHost reports whether h can start a cookies.txt line safely: a
// host name or IP (with an optional leading dot), never something a reader
// takes for a comment ("#…", including a forged "#HttpOnly_" prefix), a
// directive or another field.
func netscapeHost(h string) bool {
	if h == "" || h[0] == '#' || h[0] == '$' {
		return false
	}
	if parseIP(h) != nil {
		return true
	}
	return validHostName(strings.ToLower(strings.TrimPrefix(h, ".")))
}

func upperBool(b bool) string {
	if b {
		return "TRUE"
	}
	return "FALSE"
}

// JSONCookie is the JSON export form. Its fields follow the cookie objects
// of the DevTools protocol (Network.CookieParam / Storage.setCookies), so
// the output can be loaded into a browser again: expires is Unix seconds
// (-1 for a session cookie), sameSite is Strict, Lax or None (left out when
// unspecified), domain keeps the leading dot of a domain cookie.
type JSONCookie struct {
	Name         string        `json:"name"`
	Value        *string       `json:"value,omitempty"`
	ValueState   ValueState    `json:"valueState,omitempty"`
	Domain       string        `json:"domain"`
	Path         string        `json:"path"`
	Expires      float64       `json:"expires"`
	HTTPOnly     bool          `json:"httpOnly"`
	Secure       bool          `json:"secure"`
	Session      bool          `json:"session"`
	SameSite     string        `json:"sameSite,omitempty"`
	Priority     string        `json:"priority,omitempty"`
	SourceScheme string        `json:"sourceScheme,omitempty"`
	SourcePort   *int          `json:"sourcePort,omitempty"`
	PartitionKey *PartitionKey `json:"partitionKey,omitempty"`
}

// PartitionKey is a partitioned cookie's key, as the DevTools protocol has it.
type PartitionKey struct {
	TopLevelSite         string `json:"topLevelSite"`
	HasCrossSiteAncestor bool   `json:"hasCrossSiteAncestor"`
}

// JSONCookies converts cookies to the JSON export form. Values are included
// only when withValues is set and the cookie's value was revealed;
// otherwise the value is left out and valueState says why.
func JSONCookies(cookies []Cookie, withValues bool) []JSONCookie {
	out := make([]JSONCookie, 0, len(cookies))
	for i := range cookies {
		c := &cookies[i]
		j := JSONCookie{Name: c.Name, Domain: c.Host, Path: c.Path, HTTPOnly: c.HTTPOnly, Secure: c.Secure,
			Session: c.Session, Expires: -1, ValueState: c.State}
		if !c.Expires.IsZero() {
			j.Expires = float64(c.Expires.UnixMicro()) / 1e6
		}
		if withValues {
			if v, ok := c.Value.Reveal(); ok {
				j.Value = &v
			}
		}
		switch c.SameSite {
		case SameSiteStrict:
			j.SameSite = "Strict"
		case SameSiteLax:
			j.SameSite = "Lax"
		case SameSiteNone:
			j.SameSite = "None"
		}
		switch c.Priority {
		case "low":
			j.Priority = "Low"
		case "medium":
			j.Priority = "Medium"
		case "high":
			j.Priority = "High"
		}
		switch c.SourceScheme {
		case "unset":
			j.SourceScheme = "Unset"
		case "non-secure":
			j.SourceScheme = "NonSecure"
		case "secure":
			j.SourceScheme = "Secure"
		}
		if c.SourcePort >= 0 && c.SourceScheme != "" {
			p := c.SourcePort
			j.SourcePort = &p
		}
		if c.Partitioned() {
			j.PartitionKey = &PartitionKey{TopLevelSite: c.PartitionKey, HasCrossSiteAncestor: c.CrossSiteAncestor}
		}
		out = append(out, j)
	}
	return out
}

// WriteJSON writes cookies as an indented JSON array of JSONCookie.
func WriteJSON(w io.Writer, cookies []Cookie, withValues bool) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(JSONCookies(cookies, withValues))
}
