package main

import (
	"html"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func (s *Service) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.adminLoginPage(w, r)
	case http.MethodPost:
		s.adminLoginSubmit(w, r)
	default:
		writePlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
	}
}

func (s *Service) adminLoginPage(w http.ResponseWriter, r *http.Request) {
	nonce := ""
	if c, err := r.Cookie(cookieAdminLogin); err == nil && c.Value != "" && len(c.Value) <= 128 {
		nonce = c.Value
	}
	if nonce == "" {
		n, err := randomHex(16)
		if err != nil {
			writePlain(w, http.StatusInternalServerError, "Something went wrong.")
			return
		}
		nonce = n
		setSessionCookie(w, cookieAdminLogin, nonce, loginCookieTTL, s.now())
	}
	csrf := s.loginCSRF(nonce)
	page := `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Open Print Room admin</title></head>
<body>
<h1>Admin sign-in</h1>
<form method="post" action="/admin/login">
<input type="hidden" name="csrf" value="` + html.EscapeString(csrf) + `">
<p><label>Password <input type="password" name="password" autocomplete="current-password"></label></p>
<p><button type="submit">Sign in</button></p>
</form>
</body>
</html>
`
	writeHTML(w, http.StatusOK, page)
}

func (s *Service) adminLoginSubmit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
	if err := r.ParseForm(); err != nil {
		writePlain(w, http.StatusForbidden, "That sign-in was not accepted.")
		return
	}
	pending, err := r.Cookie(cookieAdminLogin)
	if err != nil || pending.Value == "" || !constantTimeEqual(r.PostForm.Get("csrf"), s.loginCSRF(pending.Value)) {
		writePlain(w, http.StatusForbidden, "That sign-in was not accepted.")
		return
	}
	now := s.now()
	s.mu.Lock()
	if s.adminFailCount > 0 && now.Sub(s.adminFailStart) >= adminFailureWindow {
		s.adminFailCount = 0
		s.adminFailStart = time.Time{}
	}
	// Reserve a place before the slow password check so concurrent attempts
	// all count against the whole-service limit.
	if s.adminFailCount+s.adminInFlight >= adminMaxFailures {
		s.mu.Unlock()
		writePlain(w, http.StatusForbidden, "That sign-in was not accepted.")
		return
	}
	s.adminInFlight++
	verify := s.verifyAdminPassword
	s.mu.Unlock()
	ok := verify(s.adminHash, r.PostForm.Get("password"))
	s.mu.Lock()
	s.adminInFlight--
	if !ok {
		now = s.now()
		if s.adminFailCount > 0 && now.Sub(s.adminFailStart) >= adminFailureWindow {
			s.adminFailCount = 0
			s.adminFailStart = time.Time{}
		}
		if s.adminFailCount == 0 {
			s.adminFailStart = now
		}
		s.adminFailCount++
		s.mu.Unlock()
		writePlain(w, http.StatusForbidden, "That sign-in was not accepted.")
		return
	}
	s.adminFailCount = 0
	s.adminFailStart = time.Time{}
	s.mu.Unlock()
	_, value, err := s.newAdminSession()
	if err != nil {
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	clearCookie(w, cookieAdminLogin, s.now())
	setSessionCookie(w, cookieAdmin, value, s.sessionTTL, s.now())
	w.Header().Set("Location", "/admin")
	w.WriteHeader(http.StatusSeeOther)
}

func (s *Service) adminPostOK(w http.ResponseWriter, r *http.Request) (adminSession, bool) {
	var zero adminSession
	as, ok := s.readAdminSession(r)
	if !ok {
		writePlain(w, http.StatusUnauthorized, "Please sign in as admin.")
		return zero, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
	if err := r.ParseForm(); err != nil {
		writePlain(w, http.StatusForbidden, "That form could not be accepted.")
		return zero, false
	}
	token := r.PostForm.Get("csrf")
	if !constantTimeEqual(token, s.csrfForSession(as.Sid)) {
		writePlain(w, http.StatusForbidden, "That form could not be accepted.")
		return zero, false
	}
	return as, true
}

func (s *Service) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	as, ok := s.readAdminSession(r)
	if !ok {
		writePlain(w, http.StatusUnauthorized, "Please sign in as admin.")
		return
	}
	csrf := html.EscapeString(s.csrfForSession(as.Sid))
	s.mu.Lock()
	links := make([]LinkRecord, 0, len(s.links))
	for _, l := range s.links {
		links = append(links, *l)
	}
	zoneName := s.timeZoneName
	s.mu.Unlock()
	sort.Slice(links, func(i, j int) bool {
		if links[i].CreatedAt.Equal(links[j].CreatedAt) {
			return links[i].ID < links[j].ID
		}
		return links[i].CreatedAt.Before(links[j].CreatedAt)
	})

	var b strings.Builder
	b.WriteString(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Open Print Room admin</title></head>
<body>
<h1>Admin settings</h1>
<form method="post" action="/admin/logout">
<input type="hidden" name="csrf" value="` + csrf + `">
<button type="submit">Sign out</button>
</form>
<h2>People</h2>
<ul>
`)
	for _, person := range s.peopleOrder {
		b.WriteString("<li>" + html.EscapeString(person) + "</li>\n")
	}
	b.WriteString(`</ul>
<h2>Printers</h2>
<ul>
`)
	for _, p := range s.printers {
		b.WriteString("<li>" + html.EscapeString(p.ID) + " (" + html.EscapeString(p.Name) + "): paper " +
			html.EscapeString(strings.Join(p.Paper, ", ")) +
			", color " + boolWord(p.Color) +
			", duplex " + boolWord(p.Duplex) +
			", pdf direct " + boolWord(p.PDFDirect) + "</li>\n")
	}
	b.WriteString(`</ul>
<h2>Print PCs</h2>
<ul>
`)
	for _, pc := range s.printPCs {
		b.WriteString("<li>" + html.EscapeString(pc.ID) + " for printer " + html.EscapeString(pc.Printer) + "</li>\n")
	}
	b.WriteString(`</ul>
<h2>Connected system</h2>
`)
	if s.connectedHash != "" {
		b.WriteString("<p>Connected system token is set.</p>\n")
	} else {
		b.WriteString("<p>No connected system token is set.</p>\n")
	}
	b.WriteString(`<h2>Building time zone</h2>
<p>Current time zone: ` + html.EscapeString(zoneName) + `</p>
<form method="post" action="/admin/settings/timezone">
<input type="hidden" name="csrf" value="` + csrf + `">
<p><label>Time zone <input type="text" name="time_zone" value="` + html.EscapeString(zoneName) + `"></label></p>
<p><button type="submit">Save time zone</button></p>
</form>
<h2>Personal links</h2>
<ul>
`)
	activeLinks := 0
	for _, l := range links {
		b.WriteString("<li>" + html.EscapeString(l.ID) + " for " + html.EscapeString(l.Person) +
			", printers " + html.EscapeString(strings.Join(l.Printers, ", ")) + ", ")
		if l.Withdrawn {
			b.WriteString("withdrawn</li>\n")
			continue
		}
		activeLinks++
		b.WriteString("active\n")
		b.WriteString("<form method=\"post\" action=\"/admin/people/" + html.EscapeString(l.Person) +
			"/links/" + html.EscapeString(l.ID) + "/withdraw\">")
		b.WriteString("<input type=\"hidden\" name=\"csrf\" value=\"" + csrf + "\">")
		b.WriteString("<button type=\"submit\">Withdraw</button></form></li>\n")
	}
	if activeLinks == 0 && len(links) == 0 {
		b.WriteString("<li>No links yet.</li>\n")
	}
	b.WriteString("</ul>\n<h2>Make a personal link</h2>\n")
	for _, person := range s.peopleOrder {
		b.WriteString("<form method=\"post\" action=\"/admin/people/" + html.EscapeString(person) + "/links\">")
		b.WriteString("<input type=\"hidden\" name=\"csrf\" value=\"" + csrf + "\">")
		b.WriteString("<p>For " + html.EscapeString(person) + ": ")
		for _, p := range s.printers {
			b.WriteString("<label><input type=\"checkbox\" name=\"printers\" value=\"" + html.EscapeString(p.ID) + "\"> " +
				html.EscapeString(p.ID) + "</label> ")
		}
		b.WriteString("<button type=\"submit\">Make link</button></p></form>\n")
	}
	b.WriteString("</body>\n</html>\n")
	writeHTML(w, http.StatusOK, b.String())
}

func boolWord(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func (s *Service) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writePlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	if _, ok := s.adminPostOK(w, r); !ok {
		return
	}
	zone := r.PostForm.Get("time_zone")
	if zone == "" {
		zone = r.PostForm.Get("timezone")
	}
	if zone == "" {
		zone = r.PostForm.Get("building_time_zone")
	}
	location, zoneName, err := validateTimeZoneName(zone)
	if err != nil {
		writePlain(w, http.StatusBadRequest, "That is not a known time zone.")
		return
	}
	s.mu.Lock()
	oldName := s.timeZoneName
	oldLocation := s.location
	s.timeZoneName = zoneName
	s.location = location
	if err := s.saveSettingsLocked(); err != nil {
		s.timeZoneName = oldName
		s.location = oldLocation
		s.mu.Unlock()
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	s.mu.Unlock()
	w.Header().Set("Location", "/admin")
	w.WriteHeader(http.StatusSeeOther)
}

func (s *Service) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	as, ok := s.adminPostOK(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	delete(s.adminSessions, as.Sid)
	s.mu.Unlock()
	clearCookie(w, cookieAdmin, s.now())
	w.Header().Set("Location", "/admin/login")
	w.WriteHeader(http.StatusSeeOther)
}

func (s *Service) handleAdminPeoplePath(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/admin/people/")
	parts := strings.Split(rest, "/")
	create := len(parts) == 2 && parts[0] != "" && parts[1] == "links"
	withdraw := len(parts) == 4 && parts[0] != "" && parts[1] == "links" && parts[2] != "" && parts[3] == "withdraw"
	if !create && !withdraw {
		writePlain(w, http.StatusNotFound, "Not found.")
		return
	}
	if r.Method != http.MethodPost {
		writePlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	if _, ok := s.adminPostOK(w, r); !ok {
		return
	}
	person := parts[0]
	if !s.peopleSet[person] {
		writePlain(w, http.StatusNotFound, "That person was not found.")
		return
	}
	if create {
		chosen := make([]string, 0, len(r.PostForm["printers"]))
		seen := make(map[string]bool)
		for _, id := range r.PostForm["printers"] {
			if _, ok := s.printersByID[id]; !ok {
				writePlain(w, http.StatusBadRequest, "Choose one or more known printers.")
				return
			}
			if !seen[id] {
				seen[id] = true
				chosen = append(chosen, id)
			}
		}
		if len(chosen) == 0 {
			writePlain(w, http.StatusBadRequest, "Choose one or more known printers.")
			return
		}
		token, err := protocol.NewToken()
		if err != nil {
			writePlain(w, http.StatusInternalServerError, "Something went wrong.")
			return
		}
		s.mu.Lock()
		var link *LinkRecord
		for i := 0; i < 8; i++ {
			part, err := randomHex(8)
			if err != nil {
				break
			}
			id := "link-" + part
			if _, exists := s.links[id]; exists {
				continue
			}
			link = &LinkRecord{
				ID:        id,
				Person:    person,
				Printers:  chosen,
				TokenHash: protocol.HashToken(token),
				CreatedAt: s.now(),
			}
			break
		}
		if link == nil {
			s.mu.Unlock()
			writePlain(w, http.StatusInternalServerError, "Something went wrong.")
			return
		}
		s.links[link.ID] = link
		s.linksByHash[link.TokenHash] = link
		if err := s.saveLinksLocked(); err != nil {
			delete(s.links, link.ID)
			delete(s.linksByHash, link.TokenHash)
			s.mu.Unlock()
			writePlain(w, http.StatusInternalServerError, "Something went wrong.")
			return
		}
		s.mu.Unlock()
		linkURL := s.publicURL + "/link#" + token
		page := `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Personal link</title></head>
<body>
<h1>Personal link for ` + html.EscapeString(person) + `</h1>
<p>This link is shown once. Copy it now.</p>
<p>` + html.EscapeString(linkURL) + `</p>
<p>Allowed printers: ` + html.EscapeString(strings.Join(chosen, ", ")) + `</p>
</body>
</html>
`
		writeHTML(w, http.StatusCreated, page)
		return
	}

	linkID := parts[2]
	s.mu.Lock()
	link := s.links[linkID]
	if link == nil || link.Person != person {
		s.mu.Unlock()
		writePlain(w, http.StatusNotFound, "That link was not found.")
		return
	}
	wasWithdrawn := link.Withdrawn
	link.Withdrawn = true
	if err := s.saveLinksLocked(); err != nil {
		link.Withdrawn = wasWithdrawn
		s.mu.Unlock()
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	s.mu.Unlock()
	w.Header().Set("Location", "/admin")
	w.WriteHeader(http.StatusSeeOther)
}
