package main

import (
	"bytes"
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
	case path == "/admin/settings/timezone":
		s.handleAdminSettings(w, r)
	case path == "/admin/print-pcs/pair":
		s.handleAdminPair(w, r)
	case strings.HasPrefix(path, "/admin/print-pcs/"):
		s.handleAdminWithdrawPC(w, r)
	case strings.HasPrefix(path, "/admin/people/"):
		if isAdminAddressShowPath(path, r.Method) {
			s.serveAdminAddressPage(w, r)
		} else {
			s.handleAdminPeoplePath(w, r)
		}
	case strings.HasPrefix(path, "/print/"):
		if strings.HasSuffix(path, windowsScriptSuffix) || strings.HasSuffix(path, appleProfileSuffix) {
			if r.Method != http.MethodGet {
				writePlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
				return
			}
			s.handlePrintDownload(w, r)
			return
		}
		if r.Method == http.MethodGet {
			s.handlePrintAddressPage(w, r)
		} else {
			s.handleIPP(w, r)
		}
	case strings.HasPrefix(path, "/print-pc/"):
		if path == "/print-pc/v1/pair" {
			s.handlePair(w, r)
			return
		}
		s.handlePrintPC(w, r)
	case strings.HasPrefix(path, "/connected/"):
		s.handleConnected(w, r)
	default:
		writePlain(w, http.StatusNotFound, "Not found.")
	}
}

// isAdminAddressShowPath reports whether the request is the admin form post
// that shows a newly made personal printer address: creating an address or
// replacing one. That page is shown once and needs a way back to /admin.
func isAdminAddressShowPath(path, method string) bool {
	if method != http.MethodPost || !strings.HasPrefix(path, "/admin/people/") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(path, "/admin/people/"), "/")
	create := len(parts) == 2 && parts[0] != "" && parts[1] == "addresses"
	replace := len(parts) == 4 && parts[0] != "" && parts[1] == "addresses" && parts[2] != "" && parts[3] == "replace"
	return create || replace
}

// bufferedResponseWriter holds a small HTML page so a link can be added
// before it is sent. Headers are passed straight to the real ResponseWriter.
type bufferedResponseWriter struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (w *bufferedResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *bufferedResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(p)
}

// serveAdminAddressPage runs the address create/replace handler and adds a
// link back to the admin page to the one-time address page. The page is
// always sent with Cache-Control: no-store.
func (s *Service) serveAdminAddressPage(w http.ResponseWriter, r *http.Request) {
	bw := &bufferedResponseWriter{ResponseWriter: w}
	s.handleAdminPeoplePath(bw, r)
	status := bw.status
	if status == 0 {
		status = http.StatusOK
	}
	body := bw.body.Bytes()
	if status == http.StatusCreated && strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
		const back = "<p><a href=\"/admin\">Back to admin</a></p>\n"
		if i := bytes.LastIndex(body, []byte("</body>")); i >= 0 {
			merged := make([]byte, 0, len(body)+len(back))
			merged = append(merged, body[:i]...)
			merged = append(merged, back...)
			merged = append(merged, body[i:]...)
			body = merged
		}
	}
	if strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
