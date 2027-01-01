package protocol

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

var testSecret = []byte("test-only-shared-secret")

func signTestPass(t *testing.T, exp int64, version int) string {
	t.Helper()
	p := PassPayload{
		V:        version,
		Person:   "member-001",
		Printers: []string{"harbour-front"},
		Exp:      exp,
		JTI:      "dGVzdC1qdGktMTIzNDU2Nzg",
	}
	s, err := SignPass(testSecret, p)
	if err != nil {
		t.Fatalf("SignPass() error = %v", err)
	}
	return s
}

func signRaw(secret, payload []byte) string {
	part := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(part))
	return part + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func TestSignAndVerifyPass(t *testing.T) {
	now := time.Unix(1800000000, 0)
	p := PassPayload{
		V:        1,
		Person:   "member-001",
		Printers: []string{"harbour-front"},
		Exp:      now.Add(5 * time.Minute).Unix(),
		JTI:      "dGVzdC1qdGktMTIzNDU2Nzg",
	}
	s, err := SignPass(testSecret, p)
	if err != nil {
		t.Fatalf("SignPass() error = %v", err)
	}
	parts := strings.Split(s, ".")
	if len(parts) != 2 {
		t.Fatalf("pass has %d parts, want 2", len(parts))
	}
	if strings.ContainsAny(s, "+/=") {
		t.Errorf("pass is not unpadded base64url: %q", s)
	}
	got, err := VerifyPass(testSecret, s, now)
	if err != nil {
		t.Fatalf("VerifyPass() error = %v", err)
	}
	if got.V != p.V || got.Person != p.Person || got.Exp != p.Exp || got.JTI != p.JTI {
		t.Errorf("VerifyPass() = %+v, want %+v", got, p)
	}
	if len(got.Printers) != 1 || got.Printers[0] != "harbour-front" {
		t.Errorf("VerifyPass() printers = %v, want [harbour-front]", got.Printers)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("payload is not base64url: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	if len(m) != 5 {
		t.Errorf("payload has %d keys, want 5: %v", len(m), m)
	}
	for _, key := range []string{"v", "person", "printers", "exp", "jti"} {
		if _, ok := m[key]; !ok {
			t.Errorf("payload missing key %q", key)
		}
	}
	// Exactly five minutes left is still valid when exp is after now.
	if _, err := VerifyPass(testSecret, s, now.Add(5*time.Minute)); err == nil {
		t.Error("VerifyPass accepted a pass at exp == now")
	}
	if _, err := VerifyPass(testSecret, s, now.Add(5*time.Minute-time.Second)); err != nil {
		t.Errorf("VerifyPass rejected a pass one second before exp: %v", err)
	}
}

func TestVerifyPassRejectsWrongSecret(t *testing.T) {
	now := time.Unix(1800000000, 0)
	s := signTestPass(t, now.Add(time.Minute).Unix(), 1)
	if _, err := VerifyPass([]byte("another-secret"), s, now); !errors.Is(err, ErrInvalidPass) {
		t.Errorf("VerifyPass(wrong secret) error = %v, want ErrInvalidPass", err)
	}
}

func TestVerifyPassRejectsTampered(t *testing.T) {
	now := time.Unix(1800000000, 0)
	s := signTestPass(t, now.Add(time.Minute).Unix(), 1)
	parts := strings.Split(s, ".")
	if len(parts) != 2 {
		t.Fatalf("pass has %d parts, want 2", len(parts))
	}

	// Changed payload, old signature.
	other := PassPayload{
		V:        1,
		Person:   "member-002",
		Printers: []string{"harbour-front"},
		Exp:      now.Add(time.Minute).Unix(),
		JTI:      "dGVzdC1qdGktMTIzNDU2Nzg",
	}
	raw, err := json.Marshal(other)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	changedPayload := base64.RawURLEncoding.EncodeToString(raw) + "." + parts[1]
	if _, err := VerifyPass(testSecret, changedPayload, now); !errors.Is(err, ErrInvalidPass) {
		t.Errorf("VerifyPass(changed payload) error = %v, want ErrInvalidPass", err)
	}

	// Changed signature, old payload.
	badSig := parts[0] + "." + base64.RawURLEncoding.EncodeToString(bytes32(7))
	if _, err := VerifyPass(testSecret, badSig, now); !errors.Is(err, ErrInvalidPass) {
		t.Errorf("VerifyPass(changed signature) error = %v, want ErrInvalidPass", err)
	}
}

func bytes32(fill byte) []byte {
	b := make([]byte, sha256.Size)
	for i := range b {
		b[i] = fill
	}
	return b
}

func TestVerifyPassRejectsExpired(t *testing.T) {
	now := time.Unix(1800000000, 0)
	for _, exp := range []int64{now.Unix(), now.Unix() - 1, 0} {
		s := signTestPass(t, exp, 1)
		if _, err := VerifyPass(testSecret, s, now); !errors.Is(err, ErrInvalidPass) {
			t.Errorf("VerifyPass(exp=%d, now=%d) error = %v, want ErrInvalidPass", exp, now.Unix(), err)
		}
	}
}

func TestVerifyPassRejectsBadVersion(t *testing.T) {
	now := time.Unix(1800000000, 0)
	for _, version := range []int{0, 2, -1} {
		s := signTestPass(t, now.Add(time.Minute).Unix(), version)
		if _, err := VerifyPass(testSecret, s, now); !errors.Is(err, ErrInvalidPass) {
			t.Errorf("VerifyPass(version=%d) error = %v, want ErrInvalidPass", version, err)
		}
	}
}

func TestVerifyPassRejectsBadShapeAndBase64(t *testing.T) {
	now := time.Unix(1800000000, 0)
	valid := signTestPass(t, now.Add(time.Minute).Unix(), 1)
	parts := strings.Split(valid, ".")

	bad := []string{
		"",
		"abc",
		"a.b.c",
		".",
		"abc.",
		".abc",
		"!!!.!!!",
		parts[0] + "." + "!!!",
		parts[0] + "." + parts[1] + "=",
		parts[0] + "=." + parts[1],
		"notbase64." + parts[1],
		parts[0] + ".AAAA",
	}
	for _, s := range bad {
		if _, err := VerifyPass(testSecret, s, now); !errors.Is(err, ErrInvalidPass) {
			t.Errorf("VerifyPass(%q) error = %v, want ErrInvalidPass", s, err)
		}
	}
}

func TestVerifyPassRejectsBadPayloadJSON(t *testing.T) {
	now := time.Unix(1800000000, 0)
	good := map[string]any{
		"v":        1,
		"person":   "member-001",
		"printers": []string{"harbour-front"},
		"exp":      now.Add(time.Minute).Unix(),
		"jti":      "dGVzdC1qdGk",
	}
	goodJSON, err := json.Marshal(good)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	// Not JSON.
	if _, err := VerifyPass(testSecret, signRaw(testSecret, []byte("not json")), now); !errors.Is(err, ErrInvalidPass) {
		t.Errorf("VerifyPass(not JSON) error = %v, want ErrInvalidPass", err)
	}
	// Trailing data after the JSON object.
	trailing := append(append([]byte{}, goodJSON...), []byte("x")...)
	if _, err := VerifyPass(testSecret, signRaw(testSecret, trailing), now); !errors.Is(err, ErrInvalidPass) {
		t.Errorf("VerifyPass(trailing data) error = %v, want ErrInvalidPass", err)
	}
	// Unknown key.
	withExtra := append(append([]byte{}, goodJSON[:len(goodJSON)-1]...), []byte(`,"name":"x"}`)...)
	if _, err := VerifyPass(testSecret, signRaw(testSecret, withExtra), now); !errors.Is(err, ErrInvalidPass) {
		t.Errorf("VerifyPass(unknown key) error = %v, want ErrInvalidPass", err)
	}
	// Missing fields.
	missing := []string{
		`{"v":1,"person":"member-001","exp":1800000060,"jti":"abc"}`,
		`{"v":1,"person":"member-001","printers":[],"exp":1800000060,"jti":"abc"}`,
		`{"v":1,"person":"","printers":["harbour-front"],"exp":1800000060,"jti":"abc"}`,
		`{"v":1,"person":"member-001","printers":["harbour-front"],"exp":1800000060,"jti":""}`,
		`{"v":1,"person":"member-001","printers":[""],"exp":1800000060,"jti":"abc"}`,
	}
	for _, raw := range missing {
		if _, err := VerifyPass(testSecret, signRaw(testSecret, []byte(raw)), now); !errors.Is(err, ErrInvalidPass) {
			t.Errorf("VerifyPass(%s) error = %v, want ErrInvalidPass", raw, err)
		}
	}
}

func TestPassEmptySecret(t *testing.T) {
	now := time.Unix(1800000000, 0)
	p := PassPayload{V: 1, Person: "member-001", Printers: []string{"harbour-front"}, Exp: now.Add(time.Minute).Unix(), JTI: "abc"}
	if _, err := SignPass(nil, p); err == nil {
		t.Error("SignPass(nil) = nil error, want error")
	}
	s := signTestPass(t, now.Add(time.Minute).Unix(), 1)
	if _, err := VerifyPass(nil, s, now); !errors.Is(err, ErrInvalidPass) {
		t.Errorf("VerifyPass(nil secret) error = %v, want ErrInvalidPass", err)
	}
}

func TestNewTokenAndHash(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 8; i++ {
		tok, err := NewToken()
		if err != nil {
			t.Fatalf("NewToken() error = %v", err)
		}
		if strings.ContainsAny(tok, "+/=") {
			t.Errorf("token is not unpadded base64url: %q", tok)
		}
		raw, err := base64.RawURLEncoding.DecodeString(tok)
		if err != nil {
			t.Fatalf("token is not base64url: %v", err)
		}
		if len(raw) < 32 {
			t.Errorf("token has %d random bytes, want at least 32", len(raw))
		}
		if seen[tok] {
			t.Errorf("NewToken() repeated a token")
		}
		seen[tok] = true
		h := HashToken(tok)
		if len(h) != 64 {
			t.Errorf("HashToken() length = %d, want 64", len(h))
		}
		if strings.ToLower(h) != h {
			t.Errorf("HashToken() is not lowercase hex: %q", h)
		}
		sum := sha256.Sum256([]byte(tok))
		if h != hex.EncodeToString(sum[:]) {
			t.Errorf("HashToken() = %q, want SHA-256 hex", h)
		}
	}
	if HashToken("") != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Errorf("HashToken(\"\") is not the SHA-256 of the empty string")
	}
}

func TestTokensEqual(t *testing.T) {
	if !TokensEqual("abc", "abc") {
		t.Error("TokensEqual(abc, abc) = false, want true")
	}
	if !TokensEqual("", "") {
		t.Error("TokensEqual(\"\", \"\") = false, want true")
	}
	if TokensEqual("abc", "abd") {
		t.Error("TokensEqual(abc, abd) = true, want false")
	}
	if TokensEqual("abc", "abcd") {
		t.Error("TokensEqual(abc, abcd) = true, want false")
	}
	if TokensEqual("", "a") {
		t.Error("TokensEqual(\"\", a) = true, want false")
	}
}
