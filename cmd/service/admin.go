package main

import (
	"errors"
	"html"
	"net/http"
	"sort"
	"strconv"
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
	s.sweepLocked(s.now())
	links := make([]LinkRecord, 0, len(s.links))
	for _, l := range s.links {
		links = append(links, *l)
	}
	jobs := make([]JobRecord, 0, len(s.jobs))
	for _, j := range s.jobs {
		jobs = append(jobs, *j)
	}
	addresses := make([]PrintAddressRecord, 0, len(s.printAddresses))
	for _, a := range s.printAddresses {
		addresses = append(addresses, *a)
	}
	zoneName := s.timeZoneName
	loc := s.location
	companies := make(map[string]string, len(s.peopleOrder))
	for _, person := range s.peopleOrder {
		companies[person] = s.companyFor(person)
	}
	printPCs := append([]PrintPCConfig(nil), s.printPCs...)
	printers := s.printersSnapshotLocked()
	s.mu.Unlock()
	printerByID := make(map[string]protocol.Printer, len(printers))
	for _, p := range printers {
		printerByID[p.ID] = p
	}
	printerLabel := func(id string) string {
		if p, ok := printerByID[id]; ok && p.Name != "" {
			return id + " (" + p.Name + ")"
		}
		return id
	}
	if loc == nil {
		loc = time.UTC
	}
	sort.Slice(links, func(i, j int) bool {
		if links[i].CreatedAt.Equal(links[j].CreatedAt) {
			return links[i].ID < links[j].ID
		}
		return links[i].CreatedAt.Before(links[j].CreatedAt)
	})
	// The queue is newest first, ties broken by job id so the order is always
	// the same.
	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].CreatedAt.Equal(jobs[j].CreatedAt) {
			return jobs[i].ID < jobs[j].ID
		}
		return jobs[i].CreatedAt.After(jobs[j].CreatedAt)
	})

	// Page counts for the period: both dates absent means the current month in
	// the building time zone. The month arithmetic is done on plain calendar
	// dates in UTC so a zone with a clock change at local midnight cannot
	// shift the first or last day.
	q := r.URL.Query()
	fromStr := q.Get("from")
	toStr := q.Get("to")
	if fromStr == "" && toStr == "" {
		now := s.now().In(loc)
		first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		last := first.AddDate(0, 1, -1)
		fromStr = first.Format("2006-01-02")
		toStr = last.Format("2006-01-02")
	}
	counts, message := s.pageCountsForPeriod(fromStr, toStr, loc)
	if message != "" {
		writePlain(w, http.StatusBadRequest, message)
		return
	}
	sort.Slice(addresses, func(i, j int) bool {
		if addresses[i].CreatedAt.Equal(addresses[j].CreatedAt) {
			return addresses[i].ID < addresses[j].ID
		}
		return addresses[i].CreatedAt.Before(addresses[j].CreatedAt)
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
		company := companies[person]
		b.WriteString("<li>" + html.EscapeString(person) + " (company: " + html.EscapeString(company) + ")" +
			"<form method=\"post\" action=\"/admin/people/" + html.EscapeString(person) + "/company\">" +
			"<input type=\"hidden\" name=\"csrf\" value=\"" + csrf + "\">" +
			"<label>Company <input name=\"company\" value=\"" + html.EscapeString(company) + "\"></label>" +
			"<button type=\"submit\">Save company</button></form></li>\n")
	}
	b.WriteString(`</ul>
<h2>Printers</h2>
<ul>
`)
	for _, p := range printers {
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
	for _, pc := range printPCs {
		status := "never seen"
		if !pc.LastSeen.IsZero() {
			status = "up to date"
			if numericVersionLess(pc.Version, latestPrintPCVersion) {
				status = "behind"
			}
		}
		name := pc.PrinterName
		if p, ok := printerByID[pc.Printer]; ok && p.Name != "" {
			name = p.Name
		}
		if name == "" {
			name = printerLabel(pc.Printer)
		}
		lastSeen := "never"
		if !pc.LastSeen.IsZero() {
			lastSeen = formatAdminTime(pc.LastSeen, loc)
		}
		b.WriteString("<li>" + html.EscapeString(pc.ID) + " for " + html.EscapeString(name))
		if pc.Label != "" {
			b.WriteString(", label " + html.EscapeString(pc.Label))
		}
		b.WriteString(", version " + html.EscapeString(pc.Version) +
			", last seen " + html.EscapeString(lastSeen) +
			", " + status)
		if pc.Paired {
			b.WriteString("<form method=\"post\" action=\"/admin/print-pcs/" + html.EscapeString(pc.ID) +
				"/withdraw\"><input type=\"hidden\" name=\"csrf\" value=\"" + csrf +
				"\"><button type=\"submit\">Withdraw</button></form> Waiting print jobs of this printer are cancelled.")
		} else {
			b.WriteString(" (set in the config file)")
		}
		b.WriteString("</li>\n")
	}
	b.WriteString(`</ul>
<h2>Add a print computer</h2>
<form method="post" action="/admin/print-pcs/pair">
<input type="hidden" name="csrf" value="` + csrf + `">
<p><label>Printer <select name="printer"><option value="">A new printer from the computer</option>`)
	for _, p := range printers {
		b.WriteString("<option value=\"" + html.EscapeString(p.ID) + "\">" + html.EscapeString(p.Name) + "</option>")
	}
	b.WriteString(`</select></label></p><p><label>Computer label <input name="label" maxlength="120"></label></p><button type="submit">Make pairing code</button></form>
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
		for _, p := range printers {
			b.WriteString("<label><input type=\"checkbox\" name=\"printers\" value=\"" + html.EscapeString(p.ID) + "\"> " +
				html.EscapeString(p.ID) + "</label> ")
		}
		b.WriteString("<button type=\"submit\">Make link</button></p></form>\n")
	}
	b.WriteString("<h2>Jobs</h2>\n")
	if len(jobs) == 0 {
		b.WriteString("<p>No jobs.</p>\n")
	}
	for _, j := range jobs {
		state := j.State
		if state == protocol.StateOffered {
			state = protocol.StatePrinting
		}
		b.WriteString("<div class=\"job\">\n")
		b.WriteString("<p>Job: " + html.EscapeString(j.ID) + "</p>\n")
		b.WriteString("<p>Person: " + html.EscapeString(j.Person) + "</p>\n")
		b.WriteString("<p>Printer: " + html.EscapeString(printerLabel(j.Printer)) + "</p>\n")
		b.WriteString("<p>Options: color " + strconv.FormatBool(j.Options.Color) +
			", paper " + html.EscapeString(j.Options.Paper) +
			", copies " + strconv.Itoa(j.Options.Copies) + "</p>\n")
		b.WriteString("<p>Pages: " + strconv.Itoa(j.Pages) + "</p>\n")
		b.WriteString("<p>Total pages: " + strconv.Itoa(j.Pages*j.Options.Copies) + "</p>\n")
		b.WriteString("<p>State: " + html.EscapeString(string(state)) + "</p>\n")
		if j.Detail != "" {
			b.WriteString("<p>Detail: " + html.EscapeString(j.Detail) + "</p>\n")
		}
		b.WriteString("<p>Created: " + html.EscapeString(formatAdminTime(j.CreatedAt, loc)) + "</p>\n")
		if j.PrintedAt != nil {
			b.WriteString("<p>Printed: " + html.EscapeString(formatAdminTime(*j.PrintedAt, loc)) + "</p>\n")
		}
		b.WriteString("</div>\n")
	}
	b.WriteString(`<h2>Page counts</h2>
<form method="get" action="/admin">
<p><label>From <input type="date" name="from" value="` + html.EscapeString(fromStr) + `"></label></p>
<p><label>To <input type="date" name="to" value="` + html.EscapeString(toStr) + `"></label></p>
<p><button type="submit">Show page counts</button></p>
</form>
<p>Local dates in ` + html.EscapeString(zoneName) + `, both inclusive. People with no printed jobs in the period are not shown.</p>
`)
	if len(counts) == 0 {
		b.WriteString("<p>No printed jobs in this period.</p>\n")
	}
	for _, c := range counts {
		b.WriteString("<h3>" + html.EscapeString(c.Person) + "</h3>\n")
		b.WriteString("<p>Pages: " + strconv.Itoa(c.Pages) +
			", jobs: " + strconv.Itoa(c.Jobs) +
			", two-sided sheets: " + strconv.Itoa(c.TwoSidedSheets) +
			", one-sided sheets: " + strconv.Itoa(c.OneSidedSheets) + "</p>\n")
		b.WriteString("<ul>\n")
		for _, sp := range c.Split {
			b.WriteString("<li>company " + html.EscapeString(sp.Company) +
				", printer " + html.EscapeString(sp.Printer) +
				", color " + strconv.FormatBool(sp.Color) +
				", paper " + html.EscapeString(sp.Paper) +
				", sides " + html.EscapeString(sp.Sides) +
				": " + strconv.Itoa(sp.Pages) + " pages" +
				", " + strconv.Itoa(sp.Jobs) + " jobs" +
				", " + strconv.Itoa(sp.TwoSidedSheets) + " two-sided sheets" +
				", " + strconv.Itoa(sp.OneSidedSheets) + " one-sided sheets</li>\n")
		}
		b.WriteString("</ul>\n")
		for _, d := range c.Days {
			b.WriteString("<h4>" + html.EscapeString(d.Date) + "</h4>\n")
			writeAdminCountBucket(&b, d.countBucket)
		}
		for _, w := range c.Weeks {
			b.WriteString("<h4>Week " + html.EscapeString(w.WeekStart) + " to " + html.EscapeString(w.WeekEnd) + "</h4>\n")
			writeAdminCountBucket(&b, w.countBucket)
		}
	}
	b.WriteString("<h2>Personal printer addresses</h2>\n<ul>\n")
	activeAddress := make(map[string]bool)
	for _, a := range addresses {
		if !a.Withdrawn {
			activeAddress[a.Person+"\x00"+a.Printer+"\x00"+addressKind(a.Kind)] = true
		}
	}
	if len(addresses) == 0 {
		b.WriteString("<li>No addresses yet.</li>\n")
	}
	for _, a := range addresses {
		b.WriteString("<li>" + html.EscapeString(a.ID) + " for " + html.EscapeString(a.Person) +
			", " + html.EscapeString(addressKind(a.Kind)) + ", printer " + html.EscapeString(a.Printer))
		if p, ok := printerByID[a.Printer]; ok {
			b.WriteString(" (" + html.EscapeString(p.Name) + ")")
		}
		b.WriteString(", created " + html.EscapeString(a.CreatedAt.UTC().Format(time.RFC3339)) + ", ")
		if a.Withdrawn {
			b.WriteString("withdrawn</li>\n")
			continue
		}
		b.WriteString("active\n")
		b.WriteString("<form method=\"post\" action=\"/admin/people/" + html.EscapeString(a.Person) +
			"/addresses/" + html.EscapeString(a.ID) + "/withdraw\">")
		b.WriteString("<input type=\"hidden\" name=\"csrf\" value=\"" + csrf + "\">")
		b.WriteString("<button type=\"submit\">Withdraw</button></form>")
		b.WriteString("<form method=\"post\" action=\"/admin/people/" + html.EscapeString(a.Person) +
			"/addresses/" + html.EscapeString(a.ID) + "/replace\">")
		b.WriteString("<input type=\"hidden\" name=\"csrf\" value=\"" + csrf + "\">")
		b.WriteString("<button type=\"submit\">Replace</button></form></li>\n")
	}
	b.WriteString("</ul>\n")
	for _, person := range s.peopleOrder {
		for _, p := range printers {
			kinds := []string{"monochrome"}
			if p.Color {
				kinds = append(kinds, "color")
			}
			for _, kind := range kinds {
				if activeAddress[person+"\x00"+p.ID+"\x00"+kind] {
					continue
				}
				b.WriteString("<form method=\"post\" action=\"/admin/people/" + html.EscapeString(person) + "/addresses\">")
				b.WriteString("<input type=\"hidden\" name=\"csrf\" value=\"" + csrf + "\">")
				b.WriteString("<input type=\"hidden\" name=\"printer\" value=\"" + html.EscapeString(p.ID) + "\">")
				b.WriteString("<input type=\"hidden\" name=\"kind\" value=\"" + kind + "\">")
				b.WriteString("<p>Make " + kind + " address for " + html.EscapeString(person) + " on " + html.EscapeString(p.ID) +
					" (" + html.EscapeString(p.Name) + ") ")
				b.WriteString("<button type=\"submit\">Make " + kind + " address</button></p></form>\n")
			}
		}
	}
	b.WriteString("</body>\n</html>\n")
	writeHTML(w, http.StatusOK, b.String())
}

func writeAdminCountBucket(b *strings.Builder, c countBucket) {
	b.WriteString("<p>Pages: " + strconv.Itoa(c.Pages) +
		", jobs: " + strconv.Itoa(c.Jobs) +
		", two-sided sheets: " + strconv.Itoa(c.TwoSidedSheets) +
		", one-sided sheets: " + strconv.Itoa(c.OneSidedSheets) + "</p><ul>\n")
	for _, sp := range c.Split {
		b.WriteString("<li>company " + html.EscapeString(sp.Company) +
			", printer " + html.EscapeString(sp.Printer) +
			", paper " + html.EscapeString(sp.Paper) +
			", color " + strconv.FormatBool(sp.Color) +
			", sides " + html.EscapeString(sp.Sides) +
			": " + strconv.Itoa(sp.Pages) + " pages" +
			", " + strconv.Itoa(sp.Jobs) + " jobs" +
			", " + strconv.Itoa(sp.TwoSidedSheets) + " two-sided sheets" +
			", " + strconv.Itoa(sp.OneSidedSheets) + " one-sided sheets</li>\n")
	}
	b.WriteString("</ul>\n")
}

func formatAdminTime(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("2006-01-02 15:04:05 MST")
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
	// Only the documented form field time_zone is read (guide 6.3).
	zone := r.PostForm.Get("time_zone")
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

func (s *Service) handleAdminPair(w http.ResponseWriter, r *http.Request) {
	as, ok := s.readAdminFormSession(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writePlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	printer := r.PostForm.Get("printer")
	label := strings.TrimSpace(r.PostForm.Get("label"))
	if len(label) > 120 {
		writePlain(w, http.StatusBadRequest, "The label is too long.")
		return
	}
	if printer != "" {
		printers := s.printersSnapshot()
		if _, known := printerIn(printers, printer); !known {
			writePlain(w, http.StatusBadRequest, "Choose a known printer.")
			return
		}
	}
	code, expires, err := s.issuePairing(printer, label)
	if err != nil {
		if errors.Is(err, errTooManyPairingCodes) {
			writePlain(w, http.StatusTooManyRequests, "Too many pairing codes are waiting. Try again after one expires.")
			return
		}
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	s.mu.Lock()
	loc := s.location
	s.mu.Unlock()
	if loc == nil {
		loc = time.UTC
	}
	page := `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>Pair print computer</title></head>
<body>
<h1>Pair print computer</h1>
<p>Enter this code in print-pc within 15 minutes. It works once.</p>
<p><strong>` + html.EscapeString(displayPairCode(code)) + `</strong></p>
<p>Service: ` + html.EscapeString(s.publicURL) + `</p>
<p>Expires: ` + html.EscapeString(formatAdminTime(expires, loc)) + `</p>
<p>Return to the print computer and run its pairing command.</p>
<a href="/admin">Back to admin</a>
</body>
</html>
`
	_ = as
	writeHTML(w, http.StatusCreated, page)
}

func (s *Service) readAdminFormSession(w http.ResponseWriter, r *http.Request) (adminSession, bool) {
	var zero adminSession
	as, ok := s.readAdminSession(r)
	if !ok {
		writePlain(w, http.StatusUnauthorized, "Please sign in as admin.")
		return zero, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
	if r.ParseForm() != nil || !constantTimeEqual(r.PostForm.Get("csrf"), s.csrfForSession(as.Sid)) {
		writePlain(w, http.StatusForbidden, "That form could not be accepted.")
		return zero, false
	}
	return as, true
}

func (s *Service) handleAdminWithdrawPC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writePlain(w, 405, "That method is not allowed here.")
		return
	}
	if _, ok := s.readAdminFormSession(w, r); !ok {
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/print-pcs/"), "/withdraw")
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, pc := range s.printPCs {
		if pc.ID != id || !pc.Paired {
			continue
		}
		newPCs := append(append([]PrintPCConfig(nil), s.printPCs[:i]...), s.printPCs[i+1:]...)
		newWithdrawals := append(append([]printerWithdrawal(nil), s.withdrawals...), printerWithdrawal{Printer: pc.Printer, PrintPC: pc.ID, At: s.now()})
		stillBound := false
		for _, other := range newPCs {
			if other.Paired && other.Printer == pc.Printer {
				stillBound = true
				break
			}
		}
		removePrinter := !stillBound && s.pairedPrinterIDs[pc.Printer]
		newPairedPrinters := s.pairedPrinters
		if removePrinter {
			kept := make([]pairedPrinterRecord, 0, len(s.pairedPrinters))
			for _, p := range s.pairedPrinters {
				if p.ID != pc.Printer {
					kept = append(kept, p)
				}
			}
			newPairedPrinters = kept
		}
		// The revocation and withdrawal record are one atomic commit. The
		// token is dead as soon as this returns.
		store := printPCStore{
			PrintPCs:       newPCs,
			PairedPrinters: newPairedPrinters,
			UsedCodes:      s.usedPairingCodes,
			Withdrawals:    newWithdrawals,
		}
		if err := s.writePrintPCStoreLocked(store); err != nil {
			writePlain(w, 500, "Something went wrong.")
			return
		}
		s.printPCs = newPCs
		s.withdrawals = newWithdrawals
		s.pairedPrinters = newPairedPrinters
		if removePrinter {
			delete(s.pairedPrinterIDs, pc.Printer)
			s.removePrinterLocked(pc.Printer)
		}
		// Waiting jobs are failed after revocation and retried on every sweep.
		s.sweepLocked(s.now())
		w.Header().Set("Location", "/admin")
		w.WriteHeader(http.StatusSeeOther)
		return
	}
	writePlain(w, 404, "Print computer not found.")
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
	if len(parts) == 2 && parts[0] != "" && parts[1] == "company" {
		s.handleAdminCompany(w, r)
		return
	}
	createLink := len(parts) == 2 && parts[0] != "" && parts[1] == "links"
	withdrawLink := len(parts) == 4 && parts[0] != "" && parts[1] == "links" && parts[2] != "" && parts[3] == "withdraw"
	createAddr := len(parts) == 2 && parts[0] != "" && parts[1] == "addresses"
	withdrawAddr := len(parts) == 4 && parts[0] != "" && parts[1] == "addresses" && parts[2] != "" && parts[3] == "withdraw"
	replaceAddr := len(parts) == 4 && parts[0] != "" && parts[1] == "addresses" && parts[2] != "" && parts[3] == "replace"
	if !createLink && !withdrawLink && !createAddr && !withdrawAddr && !replaceAddr {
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
	if createAddr {
		s.handleCreateAddress(w, r, person)
		return
	}
	if withdrawAddr {
		s.handleWithdrawAddress(w, person, parts[2])
		return
	}
	if replaceAddr {
		s.handleReplaceAddress(w, person, parts[2])
		return
	}
	if createLink {
		printers := s.printersSnapshot()
		chosen := make([]string, 0, len(r.PostForm["printers"]))
		seen := make(map[string]bool)
		for _, id := range r.PostForm["printers"] {
			if _, ok := printerIn(printers, id); !ok {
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

func (s *Service) handleAdminCompany(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writePlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	if _, ok := s.adminPostOK(w, r); !ok {
		return
	}
	person := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/people/"), "/company")
	if person == "" || strings.Contains(person, "/") || !s.peopleSet[person] {
		writePlain(w, http.StatusNotFound, "That person was not found.")
		return
	}
	company := r.PostForm.Get("company")
	if !validCompany(company) {
		writePlain(w, http.StatusBadRequest, "That company is not valid.")
		return
	}
	s.mu.Lock()
	old, had := s.companyOverrides[person]
	// Keep an explicit empty value so it overrides a company from config
	// after restart.
	s.companyOverrides[person] = company
	if err := s.saveSettingsLocked(); err != nil {
		if had {
			s.companyOverrides[person] = old
		} else {
			delete(s.companyOverrides, person)
		}
		s.mu.Unlock()
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	s.mu.Unlock()
	w.Header().Set("Location", "/admin")
	w.WriteHeader(http.StatusSeeOther)
}

func (s *Service) showPrintAddress(w http.ResponseWriter, person string, rec *PrintAddressRecord, token string) {
	printerName := ""
	printers := s.printersSnapshot()
	if p, ok := printerIn(printers, rec.Printer); ok {
		printerName = p.Name
	}
	address := s.publicURL + "/print/" + token
	page := `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Personal printer address</title></head>
<body>
<h1>Personal printer address for ` + html.EscapeString(person) + `</h1>
<p>This address is shown once. Copy it now.</p>
<p>` + html.EscapeString(address) + `</p>
<p>Printer: ` + html.EscapeString(rec.Printer) + ` (` + html.EscapeString(printerName) + `)</p>
</body>
</html>
`
	writeHTML(w, http.StatusCreated, page)
}

func (s *Service) handleCreateAddress(w http.ResponseWriter, r *http.Request, person string) {
	printerID := r.PostForm.Get("printer")
	rawKind := r.PostForm.Get("kind")
	kind := addressKind(rawKind)
	printers := s.printersSnapshot()
	printer, ok := printerIn(printers, printerID)
	if !ok {
		writePlain(w, http.StatusBadRequest, "Choose a known printer.")
		return
	}
	if (rawKind != "" && rawKind != "monochrome" && rawKind != "color") ||
		(kind == "color" && !printer.Color) {
		writePlain(w, http.StatusBadRequest, "Choose a supported address kind.")
		return
	}
	token, err := randomHex(16)
	if err != nil {
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	s.mu.Lock()
	for _, a := range s.printAddresses {
		if a.Person == person && a.Printer == printerID && addressKind(a.Kind) == kind && !a.Withdrawn {
			s.mu.Unlock()
			writePlain(w, http.StatusBadRequest, "That person already has an active address for that printer.")
			return
		}
	}
	id, err := s.makeAddressIDLocked()
	if err != nil {
		s.mu.Unlock()
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	rec := &PrintAddressRecord{
		ID:        id,
		Person:    person,
		Printer:   printerID,
		Kind:      kind,
		TokenHash: protocol.HashToken(token),
		CreatedAt: s.now(),
	}
	s.printAddresses[id] = rec
	s.addrByHash[rec.TokenHash] = rec
	if err := s.savePrintAddressesLocked(); err != nil {
		delete(s.printAddresses, id)
		delete(s.addrByHash, rec.TokenHash)
		s.mu.Unlock()
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	saved := *rec
	s.mu.Unlock()
	s.showPrintAddress(w, person, &saved, token)
}

func (s *Service) handleWithdrawAddress(w http.ResponseWriter, person, addrID string) {
	s.mu.Lock()
	rec := s.printAddresses[addrID]
	if rec == nil || rec.Person != person {
		s.mu.Unlock()
		writePlain(w, http.StatusNotFound, "That address was not found.")
		return
	}
	if !rec.Withdrawn {
		rec.Withdrawn = true
		if err := s.savePrintAddressesLocked(); err != nil {
			rec.Withdrawn = false
			s.mu.Unlock()
			writePlain(w, http.StatusInternalServerError, "Something went wrong.")
			return
		}
	}
	s.mu.Unlock()
	w.Header().Set("Location", "/admin")
	w.WriteHeader(http.StatusSeeOther)
}

func (s *Service) handleReplaceAddress(w http.ResponseWriter, person, addrID string) {
	token, err := randomHex(16)
	if err != nil {
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	s.mu.Lock()
	old := s.printAddresses[addrID]
	if old == nil || old.Person != person {
		s.mu.Unlock()
		writePlain(w, http.StatusNotFound, "That address was not found.")
		return
	}
	for _, a := range s.printAddresses {
		sameKind := addressKind(a.Kind) == addressKind(old.Kind)
		if a.ID != old.ID && a.Person == old.Person && a.Printer == old.Printer &&
			sameKind && !a.Withdrawn {
			s.mu.Unlock()
			writePlain(w, http.StatusBadRequest, "That person already has an active address for that printer.")
			return
		}
	}
	id, err := s.makeAddressIDLocked()
	if err != nil {
		s.mu.Unlock()
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	rec := &PrintAddressRecord{
		ID:        id,
		Person:    old.Person,
		Printer:   old.Printer,
		Kind:      addressKind(old.Kind),
		TokenHash: protocol.HashToken(token),
		CreatedAt: s.now(),
	}
	wasWithdrawn := old.Withdrawn
	old.Withdrawn = true
	s.printAddresses[id] = rec
	s.addrByHash[rec.TokenHash] = rec
	if err := s.savePrintAddressesLocked(); err != nil {
		delete(s.printAddresses, id)
		delete(s.addrByHash, rec.TokenHash)
		old.Withdrawn = wasWithdrawn
		s.mu.Unlock()
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	saved := *rec
	s.mu.Unlock()
	s.showPrintAddress(w, person, &saved, token)
}
