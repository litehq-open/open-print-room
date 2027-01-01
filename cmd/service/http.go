package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, protocol.NewError(code, message))
}

func writeMethodNotAllowedAPI(w http.ResponseWriter) {
	writeError(w, http.StatusMethodNotAllowed, protocol.CodeMethodNotAllowed, "That method is not allowed here.")
}

func writePlain(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, message+"\n")
}

func writeHTML(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func decodeJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, maxJSONBody))
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}

func bearerToken(r *http.Request) string {
	header := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return ""
	}
	token := strings.TrimPrefix(header, prefix)
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return ""
	}
	return token
}

// Handler returns the service HTTP handler.
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

func (s *Service) serveHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	path := r.URL.Path
	switch {
	case path == "/enter":
		s.handleEnter(w, r)
	case path == "/link":
		if r.Method != http.MethodGet {
			writePlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
			return
		}
		s.handleLinkPage(w, r)
	case path == "/":
		if r.Method != http.MethodGet {
			writePlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
			return
		}
		s.handleMemberPage(w, r)
	case path == "/jobs":
		if r.Method != http.MethodPost {
			writePlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
			return
		}
		s.handleUpload(w, r)
	case strings.HasPrefix(path, "/jobs/"):
		s.handleJobPath(w, r)
	case path == "/admin/login":
		s.handleAdminLogin(w, r)
	case path == "/admin":
		if r.Method != http.MethodGet {
			writePlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
			return
		}
		s.handleAdminPage(w, r)
	case path == "/admin/logout":
		if r.Method != http.MethodPost {
			writePlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
			return
		}
		s.handleAdminLogout(w, r)
	case path == "/admin/settings" || path == "/admin/settings/timezone":
		s.handleAdminSettings(w, r)
	case strings.HasPrefix(path, "/admin/people/"):
		s.handleAdminPeoplePath(w, r)
	case strings.HasPrefix(path, "/print-pc/"):
		s.handlePrintPC(w, r)
	case strings.HasPrefix(path, "/connected/"):
		s.handleConnected(w, r)
	default:
		writePlain(w, http.StatusNotFound, "Not found.")
	}
}
