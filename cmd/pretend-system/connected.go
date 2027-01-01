package main

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

var connectedPeople = []protocol.Person{
	{Person: "member-001"},
	{Person: "member-002"},
	{Person: "member-003"},
}

var connectedPrinters = []protocol.Printer{
	{
		ID:        "harbour-front",
		Name:      "Front office",
		Paper:     []string{"A4", "A3"},
		Color:     true,
		Duplex:    true,
		PDFDirect: true,
	},
	{
		ID:        "harbour-copy",
		Name:      "Copy room",
		Paper:     []string{"A4"},
		Color:     false,
		Duplex:    false,
		PDFDirect: true,
	},
	{
		ID:        "harbour-legacy",
		Name:      "Back office",
		Paper:     []string{"A4"},
		Color:     false,
		Duplex:    false,
		PDFDirect: false,
	},
}

type connectedSystem struct {
	secret []byte
	token  string
	now    func() time.Time
}

func newConnectedSystem(secret, token string) (*connectedSystem, error) {
	if secret == "" {
		return nil, errors.New("connected mode needs -secret")
	}
	if token == "" {
		return nil, errors.New("connected mode needs -token")
	}
	return &connectedSystem{secret: []byte(secret), token: token, now: time.Now}, nil
}

func (c *connectedSystem) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *connectedSystem) handler() http.Handler {
	return http.HandlerFunc(c.serveHTTP)
}

func (c *connectedSystem) authorized(r *http.Request) bool {
	header := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	token := strings.TrimPrefix(header, prefix)
	if token == "" {
		return false
	}
	return protocol.TokensEqual(token, c.token)
}

func (c *connectedSystem) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !c.authorized(r) {
		writeError(w, http.StatusUnauthorized, protocol.CodeUnauthorized, "Missing or wrong bearer token.")
		return
	}
	switch r.URL.Path {
	case "/connected/v1/people":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		writeJSON(w, http.StatusOK, connectedPeople)
	case "/connected/v1/printers":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		writeJSON(w, http.StatusOK, connectedPrinters)
	case "/connected/v1/page-counts":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		c.handlePageCounts(w, r)
	case "/connected/v1/passes":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		c.handlePass(w, r)
	default:
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown path.")
	}
}

// parseISODate accepts only YYYY-MM-DD, as the guide requires.
func parseISODate(s string) (time.Time, error) {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return time.Time{}, errors.New("not an ISO date")
	}
	for i := 0; i < len(s); i++ {
		if i == 4 || i == 7 {
			continue
		}
		if s[i] < '0' || s[i] > '9' {
			return time.Time{}, errors.New("not an ISO date")
		}
	}
	return time.Parse("2006-01-02", s)
}

func (c *connectedSystem) handlePageCounts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	fromStr := q.Get("from")
	toStr := q.Get("to")
	if fromStr == "" || toStr == "" {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "Both from and to dates are required.")
		return
	}
	from, err := parseISODate(fromStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The from date is not a valid date.")
		return
	}
	to, err := parseISODate(toStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The to date is not a valid date.")
		return
	}
	if from.After(to) {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The from date must not be after the to date.")
		return
	}
	writeJSON(w, http.StatusOK, []protocol.PageCount{})
}

type passRequest struct {
	Person     string   `json:"person"`
	Printers   []string `json:"printers"`
	TTLSeconds int      `json:"ttl_seconds"`
}

type passResponse struct {
	Pass string `json:"pass"`
	Exp  int64  `json:"exp"`
}

func knownPerson(person string) bool {
	for _, p := range connectedPeople {
		if p.Person == person {
			return true
		}
	}
	return false
}

func knownPrinter(id string) bool {
	for _, p := range connectedPrinters {
		if p.ID == id {
			return true
		}
	}
	return false
}

func (c *connectedSystem) handlePass(w http.ResponseWriter, r *http.Request) {
	var req passRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The request could not be understood.")
		return
	}
	if !knownPerson(req.Person) {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "Unknown person.")
		return
	}
	if len(req.Printers) == 0 {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "At least one printer is required.")
		return
	}
	for _, id := range req.Printers {
		if !knownPrinter(id) {
			writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "Unknown printer.")
			return
		}
	}
	ttl := req.TTLSeconds
	if ttl == 0 {
		ttl = 300
	}
	if ttl < 1 || ttl > 3600 {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "ttl_seconds must be between 1 and 3600.")
		return
	}
	jti, err := protocol.NewToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, protocol.CodeInternalError, "Something went wrong.")
		return
	}
	exp := c.currentTime().Add(time.Duration(ttl) * time.Second).Unix()
	pass, err := protocol.SignPass(c.secret, protocol.PassPayload{
		V:        protocol.PassVersion,
		Person:   req.Person,
		Printers: req.Printers,
		Exp:      exp,
		JTI:      jti,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, protocol.CodeInternalError, "Something went wrong.")
		return
	}
	writeJSON(w, http.StatusOK, passResponse{Pass: pass, Exp: exp})
}
