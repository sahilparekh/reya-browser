package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Headers of a delivery.
const (
	// HeaderSignature carries "t=<unix seconds>,v1=<hex HMAC-SHA256(secret, t + "." + body)>".
	HeaderSignature = "Reya-Signature"
	// HeaderEventType is the event's type.
	HeaderEventType = "Reya-Event-Type"
	// HeaderEventID identifies the event: "<run>-<seq>", unique across restarts of the service.
	HeaderEventID = "Reya-Event-Id"
	// HeaderDelivery is a random id of this delivery; retries of it keep it.
	HeaderDelivery = "Reya-Delivery"
	// HeaderAttempt is the attempt number, from 1.
	HeaderAttempt = "Reya-Attempt"
	// HeaderEndpoint is the endpoint's id (see EndpointID).
	HeaderEndpoint = "Reya-Webhook-Id"
)

// DefaultTolerance is how far a receiver should let a signature's time be from its clock.
const DefaultTolerance = 5 * time.Minute

// Sign returns the signature header value for body sent at t.
func Sign(secret []byte, t time.Time, body []byte) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac(secret, ts, body))
}

func mac(secret []byte, ts string, body []byte) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(ts))
	m.Write([]byte{'.'})
	m.Write(body)
	return m.Sum(nil)
}

// Errors of Verify.
var (
	ErrBadSignatureHeader = errors.New("webhook: malformed signature header")
	ErrSignatureMismatch  = errors.New("webhook: signature does not match")
	ErrSignatureExpired   = errors.New("webhook: signature time is outside the tolerance")
)

// Verify is the reference check a receiver makes: the header must hold a time within tolerance
// of now and a v1 signature of that time and the exact body bytes. Several v1 values are
// accepted (any one may match), so a sender may sign with an old and a new key while it rotates.
func Verify(secret []byte, header string, body []byte, now time.Time, tolerance time.Duration) error {
	var ts string
	var sigs [][]byte
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return ErrBadSignatureHeader
		}
		switch k {
		case "t":
			ts = v
		case "v1":
			b, err := hex.DecodeString(v)
			if err != nil {
				return ErrBadSignatureHeader
			}
			sigs = append(sigs, b)
		}
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || len(sigs) == 0 {
		return ErrBadSignatureHeader
	}
	if tolerance <= 0 {
		tolerance = DefaultTolerance
	}
	if d := now.Sub(time.Unix(sec, 0)); d > tolerance || d < -tolerance {
		return ErrSignatureExpired
	}
	want := mac(secret, ts, body)
	for _, s := range sigs {
		if hmac.Equal(s, want) {
			return nil
		}
	}
	return ErrSignatureMismatch
}
