package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const (
	defaultSessionLifetime = 8 * time.Hour
	defaultRetention       = 24 * time.Hour
	defaultSweepInterval   = time.Minute
	defaultPublicURL       = "https://prints.harbour-house.example"

	passwordHashScheme  = "pbkdf2-sha256"
	passwordIterations  = 600000
	passwordSaltBytes   = 16
	passwordKeyBytes    = 32
	minPassSecretLength = 32
)

// Values that were once published in this public repository's example
// settings. They are public, so a service must never start with one of them.
var samplePassSecrets = map[string]bool{
	"replace-with-the-shared-pass-signing-secret": true,
}

var sampleTokenHashes = map[string]bool{
	"9dcd971cea69d952e9d2eb31f8faaab76d535fe12099d4db409682f001aabd13": true,
}

var sampleAdminHashes = map[string]bool{
	"pbkdf2-sha256$100000$c2FtcGxlLXNhbHQtMTZieQ$dBvEFxZdee6Of3KPKm/SSqzO6t5ivhwyoiOqTcnSZS4": true,
}

// isPlaceholderValue reports whether s is a clear placeholder left in an
// example settings file rather than a real generated value.
func isPlaceholderValue(s string) bool {
	upper := strings.ToUpper(strings.TrimSpace(s))
	return strings.HasPrefix(upper, "REPLACE-WITH") || strings.HasPrefix(upper, "CHANGE-ME")
}

// generateSecret returns a fresh random pass secret: 32 random bytes in
// unpadded base64url (43 characters).
func generateSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", errors.New("a secret could not be made")
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Config is the JSON settings file for the service. Tokens are stored hashed
// (lowercase SHA-256 hex); the raw bearer tokens never appear in the file.
type Config struct {
	Listen                     string             `json:"listen"`
	Cert                       string             `json:"cert"`
	Key                        string             `json:"key"`
	DataDir                    string             `json:"data_dir"`
	PublicURL                  string             `json:"public_url"`
	ConnectedSystemTokenSHA256 string             `json:"connected_system_token_sha256"`
	PassSecret                 string             `json:"pass_secret"`
	AdminPasswordHash          string             `json:"admin_password_hash"`
	SessionLifetime            string             `json:"session_lifetime"`
	Retention                  string             `json:"retention"`
	SweepInterval              string             `json:"sweep_interval"`
	StuckAfterMinutes          int                `json:"stuck_after_minutes"`
	BuildingTimeZone           string             `json:"building_time_zone"`
	PrintPCs                   []PrintPCConfig    `json:"print_pcs"`
	People                     []string           `json:"people"`
	Companies                  map[string]string  `json:"-"`
	Printers                   []protocol.Printer `json:"printers"`
}

// UnmarshalJSON accepts both the original person-number strings and the
// current object form without changing callers that construct Config values.
func (c *Config) UnmarshalJSON(data []byte) error {
	type plain Config
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	peopleRaw := fields["people"]
	delete(fields, "people")
	rest, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	var decoded plain
	if err := json.Unmarshal(rest, &decoded); err != nil {
		return err
	}
	*c = Config(decoded)
	c.Companies = make(map[string]string)
	var items []json.RawMessage
	if len(peopleRaw) != 0 {
		if err := json.Unmarshal(peopleRaw, &items); err != nil {
			return err
		}
	}
	for _, item := range items {
		var person string
		if err := json.Unmarshal(item, &person); err == nil {
			c.People = append(c.People, person)
			continue
		}
		var entry struct {
			Person  string `json:"person"`
			Company string `json:"company"`
		}
		if err := json.Unmarshal(item, &entry); err != nil {
			return err
		}
		c.People = append(c.People, entry.Person)
		c.Companies[entry.Person] = entry.Company
	}
	return nil
}

func validCompany(value string) bool {
	if len(value) > 200 {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// PrintPCConfig is one print PC machine: its id, the one printer it serves
// and the SHA-256 hex hash of its bearer token.
type PrintPCConfig struct {
	ID             string    `json:"id"`
	Printer        string    `json:"printer"`
	TokenSHA256    string    `json:"token_sha256"`
	Paired         bool      `json:"paired,omitempty"`
	CreatedPrinter bool      `json:"created_printer,omitempty"`
	PrinterName    string    `json:"printer_name,omitempty"`
	Label          string    `json:"label,omitempty"`
	PrinterColor   bool      `json:"printer_color,omitempty"`
	Version        string    `json:"version,omitempty"`
	LastSeen       time.Time `json:"last_seen,omitempty"`
}

func loadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, errors.New("the config file could not be read")
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, errors.New("the config file is not valid JSON")
	}
	return cfg, nil
}

func parseDurationSetting(name, value string, fallback time.Duration) (time.Duration, error) {
	if value == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration", name)
	}
	return d, nil
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			continue
		}
		return false
	}
	return true
}

// hashPassword makes a salted PBKDF2-HMAC-SHA256 hash in the form
// pbkdf2-sha256$<iterations>$<salt>$<key>, with base64 without padding.
func hashPassword(password string) (string, error) {
	if password == "" {
		return "", errors.New("password is empty")
	}
	salt := make([]byte, passwordSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := pbkdf2SHA256([]byte(password), salt, passwordIterations, passwordKeyBytes)
	return fmt.Sprintf("%s$%d$%s$%s",
		passwordHashScheme,
		passwordIterations,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

func parsePasswordHash(hash string) (int, []byte, []byte, error) {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != passwordHashScheme {
		return 0, nil, nil, errors.New("the admin password hash is not valid")
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1 || iter > 10000000 {
		return 0, nil, nil, errors.New("the admin password hash is not valid")
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) < 8 {
		return 0, nil, nil, errors.New("the admin password hash is not valid")
	}
	key, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(key) < 16 {
		return 0, nil, nil, errors.New("the admin password hash is not valid")
	}
	return iter, salt, key, nil
}

func verifyPassword(hash, password string) bool {
	iter, salt, want, err := parsePasswordHash(hash)
	if err != nil || password == "" {
		return false
	}
	got := pbkdf2SHA256([]byte(password), salt, iter, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1
}

func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hLen := prf.Size()
	blocks := (keyLen + hLen - 1) / hLen
	out := make([]byte, 0, blocks*hLen)
	var counter [4]byte
	for block := 1; block <= blocks; block++ {
		binary.BigEndian.PutUint32(counter[:], uint32(block))
		prf.Reset()
		prf.Write(salt)
		prf.Write(counter[:])
		u := prf.Sum(nil)
		t := append([]byte(nil), u...)
		for i := 1; i < iter; i++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}
