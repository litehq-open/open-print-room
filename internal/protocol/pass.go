package protocol

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
)

// PassPayload is the signed member pass payload from section 2.1 of the
// protocol guide. The JSON keys are exactly v, person, printers, exp, jti.
type PassPayload struct {
	V        int      `json:"v"`
	Person   string   `json:"person"`
	Printers []string `json:"printers"`
	Exp      int64    `json:"exp"`
	JTI      string   `json:"jti"`
}

// ErrInvalidPass is returned for any pass that is not valid. The error does
// not say which check failed.
var ErrInvalidPass = errors.New("pass is not valid")

// SignPass signs a pass payload with the shared secret. It does not check
// the payload fields; VerifyPass does that.
func SignPass(secret []byte, p PassPayload) (string, error) {
	if len(secret) == 0 {
		return "", errors.New("signing secret is empty")
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig, nil
}

// VerifyPass checks the shape, JSON, version, signature (in constant time)
// and expiry of a pass string. The payload's exp must be after now.
func VerifyPass(secret []byte, s string, now time.Time) (PassPayload, error) {
	var zero PassPayload
	if len(secret) == 0 {
		return zero, ErrInvalidPass
	}
	parts := strings.Split(s, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return zero, ErrInvalidPass
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return zero, ErrInvalidPass
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(sig) != sha256.Size {
		return zero, ErrInvalidPass
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p PassPayload
	if err := dec.Decode(&p); err != nil {
		return zero, ErrInvalidPass
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return zero, ErrInvalidPass
	}
	if p.V != PassVersion {
		return zero, ErrInvalidPass
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(parts[0]))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return zero, ErrInvalidPass
	}
	if p.Exp <= now.Unix() {
		return zero, ErrInvalidPass
	}
	if p.Person == "" || p.JTI == "" || len(p.Printers) == 0 {
		return zero, ErrInvalidPass
	}
	for _, printer := range p.Printers {
		if printer == "" {
			return zero, ErrInvalidPass
		}
	}
	return p, nil
}

// NewToken returns a random bearer or link token: at least 32 random bytes,
// base64url without padding.
func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// HashToken returns the lowercase SHA-256 hex digest of a token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// TokensEqual compares two bearer tokens in constant time.
func TokensEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
