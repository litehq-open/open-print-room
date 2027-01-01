package main

import (
	"net/http"
	"sort"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func (s *Service) authenticateConnected(r *http.Request) bool {
	if s.connectedHash == "" {
		return false
	}
	token := bearerToken(r)
	if token == "" {
		return false
	}
	return protocol.TokensEqual(protocol.HashToken(token), s.connectedHash)
}

func (s *Service) handleConnected(w http.ResponseWriter, r *http.Request) {
	if !s.authenticateConnected(r) {
		writeError(w, http.StatusUnauthorized, protocol.CodeUnauthorized, "Missing or wrong bearer token.")
		return
	}
	switch r.URL.Path {
	case "/connected/v1/people":
		if r.Method != http.MethodGet {
			writeMethodNotAllowedAPI(w)
			return
		}
		people := make([]protocol.Person, 0, len(s.peopleOrder))
		for _, person := range s.peopleOrder {
			people = append(people, protocol.Person{Person: person})
		}
		writeJSON(w, http.StatusOK, people)
	case "/connected/v1/printers":
		if r.Method != http.MethodGet {
			writeMethodNotAllowedAPI(w)
			return
		}
		printers := make([]protocol.Printer, 0, len(s.printers))
		for _, p := range s.printers {
			cp := p
			cp.Paper = append([]string(nil), p.Paper...)
			printers = append(printers, cp)
		}
		writeJSON(w, http.StatusOK, printers)
	case "/connected/v1/page-counts":
		if r.Method != http.MethodGet {
			writeMethodNotAllowedAPI(w)
			return
		}
		s.handlePageCounts(w, r)
	default:
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown path.")
	}
}

func (s *Service) handlePageCounts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	fromStr := q.Get("from")
	toStr := q.Get("to")
	if fromStr == "" || toStr == "" {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "Both from and to dates are required.")
		return
	}
	from, err := time.Parse("2006-01-02", fromStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The from date is not a valid date.")
		return
	}
	to, err := time.Parse("2006-01-02", toStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The to date is not a valid date.")
		return
	}
	if from.After(to) {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The from date must not be after the to date.")
		return
	}
	counts := make(map[string]*protocol.PageCount)
	s.mu.Lock()
	for _, j := range s.jobs {
		if j.State != protocol.StatePrinted || j.PrintedAt == nil {
			continue
		}
		utc := j.PrintedAt.UTC()
		day := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
		if day.Before(from) || day.After(to) {
			continue
		}
		c := counts[j.Person]
		if c == nil {
			c = &protocol.PageCount{Person: j.Person}
			counts[j.Person] = c
		}
		c.Pages += j.Pages * j.Options.Copies
		c.Jobs++
	}
	s.mu.Unlock()
	out := make([]protocol.PageCount, 0, len(counts))
	for _, c := range counts {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Person < out[j].Person })
	writeJSON(w, http.StatusOK, out)
}
