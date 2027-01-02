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
	// Times on the admin page are shown in the building time zone when it is
	// set, and in UTC for display only when it is not. Page counts never use
	// this fallback.
	displayLoc := displayLocation(loc)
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
	// shift the first or last day. With no zone set, pageCountsForPeriod
	// returns the shared not-set message and the rest of the page still
	// renders.
	q := r.URL.Query()
	fromStr := q.Get("from")
	toStr := q.Get("to")
	if fromStr == "" && toStr == "" && loc != nil {
		now := s.now().In(loc)
		first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		last := first.AddDate(0, 1, -1)
		fromStr = first.Format("2006-01-02")
		toStr = last.Format("2006-01-02")
	}
	counts, countsZone, message := s.pageCountsForPeriod(fromStr, toStr)
	zoneNotSet := message == buildingTimeZoneNotSetMessage
	if message != "" && !zoneNotSet {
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
			lastSeen = formatAdminTime(pc.LastSeen, displayLoc)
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
`)
	if zoneName == "" {
		b.WriteString("<p>" + html.EscapeString(buildingTimeZoneNotSetMessage) + "</p>\n")
	} else {
		b.WriteString("<p>Current time zone: " + html.EscapeString(zoneName) + "</p>\n")
	}
	b.WriteString(`<form method="post" action="/admin/settings/timezone">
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
		b.WriteString("<p>Created: " + html.EscapeString(formatAdminTime(j.CreatedAt, displayLoc)) + "</p>\n")
		if j.PrintedAt != nil {
			b.WriteString("<p>Printed: " + html.EscapeString(formatAdminTime(*j.PrintedAt, displayLoc)) + "</p>\n")
		}
		b.WriteString("</div>\n")
	}
	b.WriteString(`<h2>Page counts</h2>
`)
	if zoneNotSet {
		b.WriteString("<p>" + html.EscapeString(message) + "</p>\n")
	} else {
		b.WriteString(`<form method="get" action="/admin">
<p><label>From <input type="date" name="from" value="` + html.EscapeString(fromStr) + `"></label></p>
<p><label>To <input type="date" name="to" value="` + html.EscapeString(toStr) + `"></label></p>
<p><button type="submit">Show page counts</button></p>
</form>
<p>Local dates in ` + html.EscapeString(countsZone) + `, both inclusive. People with no printed jobs in the period are not shown.</p>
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
	}
	b.WriteString("<h2>Personal printer addresses</h2>\n")
	if len(addresses) == 0 {
		b.WriteString("<p>No addresses yet.</p>\n")
	}
	b.WriteString("<ul>\n")
	for _, a := range addresses {
		kind := addressKind(a.Kind)
		b.WriteString("<li>" + html.EscapeString(a.ID) + " for " + html.EscapeString(a.Person) +
			", " + html.EscapeString(addressDisplayName(a.Name)) +
			", " + html.EscapeString(addressKindLabel(kind)) +
			", printer " + html.EscapeString(a.Printer))
		if p, ok := printerByID[a.Printer]; ok {
			b.WriteString(" (" + html.EscapeString(p.Name) + ")")
		}
		b.WriteString(", created " + html.EscapeString(a.CreatedAt.In(displayLoc).Format("2006-01-02")))
		if a.LastUsedAt != nil && !a.LastUsedAt.IsZero() {
			b.WriteString(", last used " + html.EscapeString(formatAdminTime(*a.LastUsedAt, displayLoc)))
		} else {
			b.WriteString(", last used never")
		}
		b.WriteString(", ")
		if a.Withdrawn {
			b.WriteString("withdrawn</li>\n")
			continue
		}
		b.WriteString("active\n")
		b.WriteString("<form method=\"post\" action=\"/admin/people/" + html.EscapeString(a.Person) +
			"/addresses/" + html.EscapeString(a.ID) + "/replace\">")
		b.WriteString("<input type=\"hidden\" name=\"csrf\" value=\"" + csrf + "\">")
		b.WriteString("<button type=\"submit\">Replace</button></form>")
		b.WriteString("<form method=\"post\" action=\"/admin/people/" + html.EscapeString(a.Person) +
			"/addresses/" + html.EscapeString(a.ID) +
			"/withdraw\" onsubmit=\"return confirm('Withdraw this address? It will stop working at once.')\">")
		b.WriteString("<input type=\"hidden\" name=\"csrf\" value=\"" + csrf + "\">")
		b.WriteString("<button type=\"submit\">Withdraw</button></form></li>\n")
	}
	b.WriteString("</ul>\n")
	b.WriteString("<p>Each address has its own name. A person may have several active addresses for the same printer and kind, one per computer. Withdrawing one leaves the others working.</p>\n")
	for _, person := range s.peopleOrder {
		for _, p := range printers {
			kinds := []string{"monochrome"}
			if p.Color {
				kinds = append(kinds, "color")
			}
			for _, kind := range kinds {
				b.WriteString("<form method=\"post\" action=\"/admin/people/" + html.EscapeString(person) + "/addresses\">")
				b.WriteString("<input type=\"hidden\" name=\"csrf\" value=\"" + csrf + "\">")
				b.WriteString("<input type=\"hidden\" name=\"printer\" value=\"" + html.EscapeString(p.ID) +
					"\"><input type=\"hidden\" name=\"kind\" value=\"" + kind + "\">")
				b.WriteString("<p>Make new " + html.EscapeString(addressKindLabel(kind)) + " address for " +
					html.EscapeString(person) + " on " + html.EscapeString(p.ID) +
					" (" + html.EscapeString(p.Name) + ") " +
					"<label>Name <input name=\"name\" maxlength=\"60\" required></label> ")
				b.WriteString("<button type=\"submit\">Make new address</button></p></form>\n")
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

// displayLocation returns the location for showing times on the admin page.
// When no building time zone is set it returns UTC for display only; page
// counts never use this fallback.
func displayLocation(loc *time.Location) *time.Location {
	if loc == nil {
		return time.UTC
	}
	return loc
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
	// Jobs printed before any zone was set get their local date fixed once,
	// in this first zone, and never move after a later change. Jobs that
	// already have a local date keep it.
	s.fixPrintedLocalDatesLocked(location)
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
	loc, _ := s.buildingLocation()
	page := `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>Pair print computer</title></head>
<body>
<h1>Pair print computer</h1>
<p>Enter this code in print-pc within 15 minutes. It works once.</p>
<p><strong>` + html.EscapeString(displayPairCode(code)) + `</strong></p>
<p>Service: ` + html.EscapeString(s.publicURL) + `</p>
<p>Expires: ` + html.EscapeString(formatAdminTime(expires, displayLocation(loc))) + `</p>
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

// addPrinterPageData is what the one-time address page and the GET
// /print/<token> "Add the printer" page show.
type addPrinterPageData struct {
	Title       string
	ShownOnce   bool
	PrinterID   string
	PrinterName string
	AddressName string
	KindLabel   string
	Address     string
}

// renderAddPrinterPage builds the add-printer page shared by the one-time
// address page and GET /print/<token>. Every value is HTML-escaped, and the
// Add-Printer command shown for the Windows script is quoted with the same
// powerShellSingleQuoted function as the script before HTML escaping. The page
// has no external resource, and the inline copy script reads the address from
// the page text so the token never appears in a script, a request or a
// referrer.
func renderAddPrinterPage(d addPrinterPageData) string {
	title := html.EscapeString(d.Title)
	address := html.EscapeString(d.Address)
	windowsScriptURL := html.EscapeString(d.Address + windowsScriptSuffix)
	appleProfileURL := html.EscapeString(d.Address + appleProfileSuffix)
	printerName := html.EscapeString(d.PrinterName)
	scriptCommand := html.EscapeString("Add-Printer -IppURL " + powerShellSingleQuoted(d.Address) + " -Name " + powerShellSingleQuoted(cleanXMLText(d.PrinterName)))
	addressName := html.EscapeString(d.AddressName)
	kindLabel := html.EscapeString(d.KindLabel)
	var b strings.Builder
	b.WriteString(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>` + title + `</title></head>
<body>
<h1>` + title + `</h1>
`)
	if d.ShownOnce {
		b.WriteString("<p>This address is shown once. Copy it now.</p>\n")
	}
	b.WriteString("<p>Printer: " + printerName + " (" + kindLabel + ")</p>\n")
	b.WriteString("<p>Address name: " + addressName + "</p>\n")
	if d.PrinterID != "" {
		b.WriteString("<p>Printer id: " + html.EscapeString(d.PrinterID) + "</p>\n")
	}
	b.WriteString(`<p>Personal printer address:<br><code id="printer-address">` + address + `</code></p>
<p><button type="button" id="copy-address">Copy address</button> <span id="copy-status" role="status" aria-live="polite"></span></p>
<h2>Add it for you</h2>
<p><a href="` + windowsScriptURL + `" download>Download Windows script</a><br>
<a href="` + appleProfileURL + `" download>Download Apple profile (Mac, iPhone, iPad)</a></p>
<p>These files contain your private personal printer address. Treat it like a password and do not share it. If a computer is lost, ask the admin to withdraw that address; the file then stops working.</p>
<p>Treat this address like a password. Do not share it. If a computer is lost, ask the admin to withdraw that address; your other addresses keep working.</p>
`)
	if d.ShownOnce {
		b.WriteString(`<p><a href="` + address + `">Open the Add the printer page</a></p>
`)
	}
	b.WriteString(addPrinterDiagramSVG())
	b.WriteString(addPrinterStepsHTML(printerName, address, kindLabel, scriptCommand))
	b.WriteString(addPrinterCopyScript())
	b.WriteString("</body>\n</html>\n")
	return b.String()
}

// addPrinterDiagramSVG is our own simple diagram of the flow: copy the
// address, add the printer on the computer, print. It is not a screenshot.
func addPrinterDiagramSVG() string {
	return `<svg viewBox="0 0 640 120" role="img" aria-labelledby="flow-title" width="640" height="120">
<title id="flow-title">Copy the personal address, add the printer on the computer, then print from any program</title>
<defs><marker id="arrow" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="6" markerHeight="6" orient="auto-start-reverse"><path d="M0 0 L10 5 L0 10 z" fill="currentColor"/></marker></defs>
<rect x="4" y="28" width="150" height="64" rx="8" fill="none" stroke="currentColor"/>
<text x="79" y="56" text-anchor="middle" font-size="14">1. Copy address</text>
<text x="79" y="76" text-anchor="middle" font-size="12">Copy address button</text>
<path d="M154 60 H194" fill="none" stroke="currentColor" stroke-width="2" marker-end="url(#arrow)"/>
<rect x="198" y="28" width="150" height="64" rx="8" fill="none" stroke="currentColor"/>
<text x="273" y="56" text-anchor="middle" font-size="14">2. Add printer</text>
<text x="273" y="76" text-anchor="middle" font-size="12">Windows or Mac</text>
<path d="M348 60 H388" fill="none" stroke="currentColor" stroke-width="2" marker-end="url(#arrow)"/>
<rect x="392" y="28" width="150" height="64" rx="8" fill="none" stroke="currentColor"/>
<text x="467" y="56" text-anchor="middle" font-size="14">3. Print</text>
<text x="467" y="76" text-anchor="middle" font-size="12">File &gt; Print</text>
<path d="M542 60 H582" fill="none" stroke="currentColor" stroke-width="2" marker-end="url(#arrow)"/>
<rect x="586" y="34" width="50" height="52" rx="6" fill="none" stroke="currentColor"/>
<text x="611" y="66" text-anchor="middle" font-size="12">Page</text>
</svg>
`
}

// addPrinterStepsHTML holds the numbered steps for Windows 10/11, Mac and
// iPhone/iPad. The Windows Add-Printer -IppURL line and the Mac route follow
// the CTO device test notes. The iPhone and iPad profile install and removal
// steps follow Apple's iPhone User Guide page "Install or remove configuration
// profiles on iPhone" and the printing steps follow Apple's support page "Use
// AirPrint to print from your iPhone or iPad". The Windows script and the
// Apple profile are the one-click downloads offered on the page.
func addPrinterStepsHTML(printerName, address, kindLabel, scriptCommand string) string {
	return `<h2>Windows 10 and 11</h2>
<ol>
<li>Click Download Windows script above, right-click the downloaded <code>open-print-room-printer.ps1</code> file and choose Run with PowerShell. The script runs <code>` + scriptCommand + `</code> for your own account. A non-admin account can add the printer where Windows policy allows it; if policy refuses the script, use the steps below.</li>
<li>Or open PowerShell and run <code>Add-Printer -IppURL "` + address + `"</code>. The printer appears under the name ` + printerName + ` with the built-in Microsoft IPP Class Driver. Nothing is downloaded.</li>
<li>Or open Settings &gt; Bluetooth &amp; devices &gt; Printers &amp; scanners (Windows 11) or Settings &gt; Devices &gt; Printers &amp; scanners (Windows 10), choose Add device (or Add a printer or scanner), then Add manually and enter this address with device type IPP.</li>
<li>To print from Word or another program, choose File &gt; Print (Ctrl+P) and pick ` + printerName + `.</li>
<li>Choose copies, color or black and white, paper size and one-sided or two-sided printing in the print dialog. This is a ` + kindLabel + ` address: a B&amp;W address prints black and white only, and a color address also offers black and white. Two-sided choices are long edge or short edge when the printer supports two-sided printing.</li>
<li>If the address stops working, the admin withdrew or replaced it. Ask the admin for a new address, remove the old printer in Settings &gt; Printers &amp; scanners, and add the new address with the steps above.</li>
</ol>
<h2>Mac</h2>
<ol>
<li>If an older profile for this printer is installed, remove it first in System Settings &gt; General &gt; Device Management: select the old profile and click Remove.</li>
<li>Click Download Apple profile (Mac, iPhone, iPad) above, open the downloaded file, and install it in System Settings &gt; General &gt; Device Management. The profile adds the printer named ` + printerName + ` for this personal address.</li>
<li>Or open System Settings &gt; Printers &amp; Scanners and click Add Printer, Scanner, or Fax.</li>
<li>Choose IPP/AirPrint in the Add Printer window and enter this personal address where the window asks for the printer address. Use the built-in driver; nothing is downloaded.</li>
<li>Click Add. The printer appears with the name ` + printerName + `.</li>
<li>To print, press Command+P in any app and choose ` + printerName + `. Copies, color or black and white, paper size and one-sided or two-sided printing come from the print dialog.</li>
<li>If the address stops working, ask the admin for a new address, remove the old printer in Printers &amp; Scanners, and add the new address with the steps above or download a new Apple profile.</li>
</ol>
<h2>iPhone and iPad</h2>
<p>iPhone and iPad use AirPrint. iOS and iPadOS do not have a field for typing an IPP address, so add this personal address with the Apple profile.</p>
<ol>
<li>If an older profile for this printer is installed, remove it first in Settings &gt; General &gt; VPN &amp; Device Management: select the old profile and tap Remove Profile.</li>
<li>Click Download Apple profile (Mac, iPhone, iPad) above on the iPhone or iPad and open the downloaded profile.</li>
<li>Open Settings &gt; Profile Downloaded and tap Install.</li>
<li>Open the app you want to print from, tap the Share or Actions button, scroll down and tap Print.</li>
<li>Choose ` + printerName + ` and tap Print.</li>
</ol>
<p>If the address stops working, ask the admin for a new address and download a new Apple profile.</p>
<p>Profile install and removal steps follow Apple's iPhone User Guide page <a href="https://support.apple.com/guide/iphone/install-or-remove-configuration-profiles-iph6c493b19/ios" rel="noopener noreferrer">Install or remove configuration profiles on iPhone</a>. Printing steps follow Apple's support page <a href="https://support.apple.com/en-us/109349" rel="noopener noreferrer">Use AirPrint to print from your iPhone or iPad</a>.</p>
`
}

// addPrinterCopyScript copies the address shown in #printer-address. The
// script holds no token: it reads the page text, so the address never reaches
// a log, a request or a referrer.
func addPrinterCopyScript() string {
	return `<script>
(function () {
  var button = document.getElementById("copy-address");
  var code = document.getElementById("printer-address");
  var status = document.getElementById("copy-status");
  if (!button || !code || !status) {
    return;
  }
  function fallback(text) {
    var area = document.createElement("textarea");
    area.value = text;
    area.setAttribute("readonly", "");
    area.style.position = "fixed";
    area.style.top = "-1000px";
    document.body.appendChild(area);
    area.select();
    var ok = false;
    try {
      ok = document.execCommand("copy");
    } catch (err) {
      ok = false;
    }
    document.body.removeChild(area);
    return ok;
  }
  function show(ok) {
    status.textContent = ok ? "Copied." : "Could not copy. Select the address and copy it.";
  }
  button.addEventListener("click", function () {
    var text = code.textContent || "";
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(function () {
        show(true);
      }, function () {
        show(fallback(text));
      });
    } else {
      show(fallback(text));
    }
  });
})();
</script>
`
}

func (s *Service) showPrintAddress(w http.ResponseWriter, person string, rec *PrintAddressRecord, token string) {
	printerName := ""
	printers := s.printersSnapshot()
	if p, ok := printerIn(printers, rec.Printer); ok {
		printerName = p.Name
	}
	kind := addressKind(rec.Kind)
	address := s.publicURL + "/print/" + token
	page := renderAddPrinterPage(addPrinterPageData{
		Title:       "Personal printer address for " + person,
		ShownOnce:   true,
		PrinterID:   rec.Printer,
		PrinterName: addressPrinterName(printerName, kind),
		AddressName: addressDisplayName(rec.Name),
		KindLabel:   addressKindLabel(kind),
		Address:     address,
	})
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
	name, ok := normalizeAddressName(r.PostForm.Get("name"))
	if !ok {
		writePlain(w, http.StatusBadRequest, "The address name is too long or has characters that are not allowed.")
		return
	}
	if name == "" {
		writePlain(w, http.StatusBadRequest, "Enter a name for the address.")
		return
	}
	token, err := randomHex(16)
	if err != nil {
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	s.mu.Lock()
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
		Name:      name,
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
		Name:      old.Name,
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
