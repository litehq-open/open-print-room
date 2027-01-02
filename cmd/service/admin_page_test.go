package main

import (
	"html"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func adminJobsSection(t *testing.T, body []byte) string {
	t.Helper()
	page := string(body)
	start := strings.Index(page, "<h2>Jobs</h2>")
	end := strings.Index(page, "<h2>Page counts</h2>")
	if start < 0 || end < 0 || end < start {
		t.Fatalf("admin page has no jobs section: %s", body)
	}
	return page[start:end]
}

func adminPageCountsSection(t *testing.T, body []byte) string {
	t.Helper()
	page := string(body)
	const heading = "<h2>Page counts</h2>"
	start := strings.Index(page, heading)
	if start < 0 {
		t.Fatalf("admin page has no page counts section: %s", body)
	}
	rest := page[start+len(heading):]
	if end := strings.Index(rest, "<h2>"); end >= 0 {
		return page[start : start+len(heading)+end]
	}
	return page[start:]
}

func TestAdminPageAuth(t *testing.T) {
	env := newTestEnv(t, nil)
	memberCookie := env.memberCookie("member-001", "harbour-front")

	// No cookie at all: 401, plain message, no data.
	resp, body := env.do(http.MethodGet, "/admin", "", nil, nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /admin without a session status = %d, want 401 (body %s)", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("GET /admin without a session Content-Type = %q, want text/plain", ct)
	}
	if strings.TrimSpace(string(body)) == "" {
		t.Error("GET /admin without a session has no plain message")
	}
	for _, leaked := range []string{"<h2>Jobs</h2>", "<h2>Page counts</h2>", "member-001"} {
		if strings.Contains(string(body), leaked) {
			t.Errorf("GET /admin without a session leaks admin data: %q", leaked)
		}
	}

	// A member session cookie is not an admin session.
	resp, body = env.do(http.MethodGet, "/admin", memberCookie, nil, nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /admin with member cookie status = %d, want 401 (body %s)", resp.StatusCode, body)
	}
	for _, leaked := range []string{"<h2>Jobs</h2>", "<h2>Page counts</h2>", "member-001"} {
		if strings.Contains(string(body), leaked) {
			t.Errorf("GET /admin with member cookie returns admin data: %q", leaked)
		}
	}
	if strings.Contains(string(body), memberCookie) {
		t.Error("GET /admin with member cookie echoed the cookie")
	}

	// A member session value under the admin cookie name is still refused.
	parts := strings.SplitN(memberCookie, "=", 2)
	if len(parts) != 2 {
		t.Fatalf("member cookie = %q, want name=value", memberCookie)
	}
	resp, body = env.do(http.MethodGet, "/admin", cookieAdmin+"="+parts[1], nil, nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /admin with a member value in the admin cookie status = %d, want 401 (body %s)", resp.StatusCode, body)
	}

	// An admin session gets both sections.
	adminCookie, _ := env.adminLogin()
	resp, body = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin with admin cookie status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	for _, want := range []string{"<h2>Jobs</h2>", "<h2>Page counts</h2>"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("admin page is missing %q", want)
		}
	}

	// Invalid dates still require admin auth first.
	resp, _ = env.do(http.MethodGet, "/admin?from=bad&to=bad", "", nil, nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /admin with bad dates and no session status = %d, want 401", resp.StatusCode)
	}
}

func TestAdminQueueView(t *testing.T) {
	hostileName := `<script>alert("printer")</script>`
	// Person numbers may not contain spaces or slashes, so the hostile value
	// has neither while still looking like a tag.
	hostilePerson := `<script>alert(1)<script>`
	env := newTestEnv(t, func(cfg *Config) {
		cfg.People = []string{hostilePerson, "member-002"}
		cfg.Printers = append(cfg.Printers, protocol.Printer{
			ID: "harbour-hostile", Name: hostileName, Paper: []string{"A4"}, Color: true, Duplex: false, PDFDirect: true,
		})
	})
	base := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return base }

	// One queued job for the hostile printer and person, then held as offered.
	// The admin queue shows an offered job as printing.
	hostileCookie := env.memberCookieAt(hostilePerson, base, "harbour-hostile")
	env.uploadOK(hostileCookie, uploadOpts{
		printer: "harbour-hostile", copies: "2", color: "true", paper: "A4", pdf: makeTestPDF(3),
	})
	offeredID := ""
	env.svc.mu.Lock()
	for _, j := range env.svc.jobs {
		if j.Printer == "harbour-hostile" {
			j.State = protocol.StateOffered
			offeredID = j.ID
		}
	}
	env.svc.mu.Unlock()
	if offeredID == "" {
		t.Fatal("the hostile printer job was not stored")
	}

	// One printed job for member-002 on harbour-front.
	env.printAt(t, "member-002", base, 2, 3, "false", "A3")

	adminCookie, _ := env.adminLogin()
	resp, body := env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	page := string(body)

	// Hostile values are escaped everywhere and never appear raw.
	if strings.Contains(page, hostileName) {
		t.Error("admin page contains the raw hostile printer name")
	}
	if strings.Contains(page, hostilePerson) {
		t.Error("admin page contains the raw hostile person number")
	}
	if !strings.Contains(page, "&lt;script&gt;alert(&#34;printer&#34;)&lt;/script&gt;") {
		t.Errorf("admin page does not contain the escaped hostile printer name: %s", page)
	}
	if !strings.Contains(page, "&lt;script&gt;alert(1)&lt;script&gt;") {
		t.Errorf("admin page does not contain the escaped hostile person number: %s", page)
	}

	jobsSection := adminJobsSection(t, body)
	if !strings.Contains(jobsSection, "<p>Job: "+offeredID+"</p>") {
		t.Errorf("jobs section does not list the offered job %s: %s", offeredID, jobsSection)
	}
	if strings.Contains(jobsSection, "State: offered") {
		t.Errorf("jobs section shows the raw state offered: %s", jobsSection)
	}
	if !strings.Contains(jobsSection, "<p>State: printing</p>") {
		t.Errorf("jobs section does not show the offered job as printing: %s", jobsSection)
	}
	for _, want := range []string{
		"<p>Person: &lt;script&gt;alert(1)&lt;script&gt;</p>",
		"<p>Printer: harbour-hostile (&lt;script&gt;alert(&#34;printer&#34;)&lt;/script&gt;)</p>",
		"<p>Options: color true, paper A4, copies 2</p>",
		"<p>Pages: 3</p>",
		"<p>Total pages: 6</p>",
		"<p>Created: 2027-01-15 12:00:00 UTC</p>",
	} {
		if !strings.Contains(jobsSection, want) {
			t.Errorf("jobs section is missing %q: %s", want, jobsSection)
		}
	}
	// The printed job shows its state, options and printed time.
	for _, want := range []string{
		"<p>Person: member-002</p>",
		"<p>Options: color false, paper A3, copies 3</p>",
		"<p>Pages: 2</p>",
		"<p>State: printed</p>",
		"<p>Printed: 2027-01-15 12:00:00 UTC</p>",
	} {
		if !strings.Contains(jobsSection, want) {
			t.Errorf("jobs section is missing %q: %s", want, jobsSection)
		}
	}

	// The queue order is deterministic: newest first, ties by job id.
	env.svc.mu.Lock()
	ids := make([]string, 0, len(env.svc.jobs))
	for id := range env.svc.jobs {
		ids = append(ids, id)
	}
	env.svc.mu.Unlock()
	sort.Strings(ids)
	last := -1
	for _, id := range ids {
		pos := strings.Index(jobsSection, "<p>Job: "+id+"</p>")
		if pos < 0 {
			t.Fatalf("jobs section does not list job %s", id)
		}
		if pos <= last {
			t.Errorf("jobs section order is not deterministic: job %s at %d after %d", id, pos, last)
		}
		last = pos
	}
	resp, body2 := env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second GET /admin status = %d, want 200", resp.StatusCode)
	}
	if adminJobsSection(t, body2) != jobsSection {
		t.Error("the jobs section changed between two requests")
	}
}

func TestAdminPageCountsMatchConnected(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.People = []string{"member-001", "member-002", "member-003"}
	})
	base := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return base }

	// member-001 has printed jobs in several color/paper combinations.
	env.printAt(t, "member-001", base, 3, 2, "true", "A4")
	env.printAt(t, "member-001", base, 2, 1, "true", "A4")
	env.printAt(t, "member-001", base, 1, 1, "true", "A3")
	env.printAt(t, "member-001", base, 1, 3, "false", "A4")
	env.printAt(t, "member-001", base, 2, 2, "false", "A3")
	// member-002 printed only in February, so January omits them.
	feb := time.Date(2027, 2, 10, 12, 0, 0, 0, time.UTC)
	env.printAt(t, "member-002", feb, 1, 1, "false", "A4")
	// member-003 never printed anything.

	counts := env.pageCounts(t, "?from=2027-01-01&to=2027-01-31")
	if len(counts) != 1 || counts[0].Person != "member-001" {
		t.Fatalf("connected January counts = %+v, want only member-001", counts)
	}

	adminCookie, _ := env.adminLogin()
	resp, body := env.do(http.MethodGet, "/admin?from=2027-01-01&to=2027-01-31", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin page counts status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	section := adminPageCountsSection(t, body)
	for _, entry := range counts {
		wantPerson := "<h3>" + html.EscapeString(entry.Person) + "</h3>"
		if !strings.Contains(section, wantPerson) {
			t.Errorf("admin page counts missing person heading %q: %s", wantPerson, section)
		}
		wantTotals := "<p>Pages: " + strconv.Itoa(entry.Pages) +
			", jobs: " + strconv.Itoa(entry.Jobs) +
			", two-sided sheets: " + strconv.Itoa(entry.TwoSidedSheets) +
			", one-sided sheets: " + strconv.Itoa(entry.OneSidedSheets) + "</p>"
		if !strings.Contains(section, wantTotals) {
			t.Errorf("admin page counts missing %q: %s", wantTotals, section)
		}
		splitPages, splitJobs := 0, 0
		for _, sp := range entry.Split {
			splitPages += sp.Pages
			splitJobs += sp.Jobs
			wantSplit := "<li>company " + sp.Company + ", printer " + sp.Printer +
				", color " + strconv.FormatBool(sp.Color) + ", paper " + sp.Paper +
				", sides " + sp.Sides +
				": " + strconv.Itoa(sp.Pages) + " pages" +
				", " + strconv.Itoa(sp.Jobs) + " jobs" +
				", " + strconv.Itoa(sp.TwoSidedSheets) + " two-sided sheets" +
				", " + strconv.Itoa(sp.OneSidedSheets) + " one-sided sheets</li>"
			if !strings.Contains(section, wantSplit) {
				t.Errorf("admin page counts missing split %q: %s", wantSplit, section)
			}
		}
		if splitPages != entry.Pages || splitJobs != entry.Jobs {
			t.Errorf("connected split sums = %d pages %d jobs, want %d pages %d jobs",
				splitPages, splitJobs, entry.Pages, entry.Jobs)
		}
	}
	// The section 5.3 example numbers: 16 pages, 5 jobs for member-001.
	if !strings.Contains(section, "<p>Pages: 16, jobs: 5, two-sided sheets: 0, one-sided sheets: 16</p>") {
		t.Errorf("admin page counts does not show member-001 with 16 pages and 5 jobs: %s", section)
	}
	// People with no printed jobs in the period are omitted.
	for _, absent := range []string{"member-002", "member-003"} {
		if strings.Contains(section, absent) {
			t.Errorf("admin page counts shows %s, who has no printed jobs in the period", absent)
		}
	}
}

func TestAdminPageCountsPeriodBoundaries(t *testing.T) {
	cases := []struct {
		name     string
		zone     string
		dec31    time.Time
		janFirst time.Time
		janLast  time.Time
		febFirst time.Time
	}{
		{
			name:     "UTC",
			zone:     "UTC",
			dec31:    time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC),
			janFirst: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
			janLast:  time.Date(2027, 1, 31, 23, 59, 59, 0, time.UTC),
			febFirst: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			name:     "Pacific/Auckland",
			zone:     "Pacific/Auckland",
			dec31:    time.Date(2026, 12, 31, 10, 59, 59, 0, time.UTC),
			janFirst: time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC),
			janLast:  time.Date(2027, 1, 31, 10, 59, 59, 0, time.UTC),
			febFirst: time.Date(2027, 1, 31, 11, 0, 0, 0, time.UTC),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, func(cfg *Config) {
				cfg.BuildingTimeZone = tc.zone
			})
			env.printAt(t, "member-001", tc.dec31, 1, 1, "false", "A4")
			env.printAt(t, "member-001", tc.janFirst, 2, 1, "false", "A4")
			env.printAt(t, "member-001", tc.janLast, 4, 1, "false", "A4")
			env.printAt(t, "member-001", tc.febFirst, 8, 1, "false", "A4")

			adminCookie, _ := env.adminLogin()
			pageCounts := func(from, to string) string {
				t.Helper()
				resp, body := env.do(http.MethodGet, "/admin?from="+from+"&to="+to, adminCookie, nil, nil, "")
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("GET /admin?from=%s&to=%s status = %d, want 200 (body %s)", from, to, resp.StatusCode, body)
				}
				return adminPageCountsSection(t, body)
			}
			jan := pageCounts("2027-01-01", "2027-01-31")
			if !strings.Contains(jan, "<p>Pages: 6, jobs: 2, two-sided sheets: 0, one-sided sheets: 6</p>") {
				t.Errorf("January 2027 in %s does not show 6 pages 2 jobs: %s", tc.zone, jan)
			}
			dec := pageCounts("2026-12-31", "2026-12-31")
			if !strings.Contains(dec, "<p>Pages: 1, jobs: 1, two-sided sheets: 0, one-sided sheets: 1</p>") {
				t.Errorf("2026-12-31 in %s does not show 1 page 1 job: %s", tc.zone, dec)
			}
			feb := pageCounts("2027-02-01", "2027-02-01")
			if !strings.Contains(feb, "<p>Pages: 8, jobs: 1, two-sided sheets: 0, one-sided sheets: 8</p>") {
				t.Errorf("2027-02-01 in %s does not show 8 pages 1 job: %s", tc.zone, feb)
			}
		})
	}
}

func TestAdminPageCountsDefaultMonth(t *testing.T) {
	// 2026-12-31T20:00:00Z is 2027-01-01 09:00 in Pacific/Auckland and
	// 2026-12-31 20:00 in UTC, so the default month differs by zone.
	when := time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		zone     string
		wantFrom string
		wantTo   string
	}{
		{name: "UTC", zone: "UTC", wantFrom: "2026-12-01", wantTo: "2026-12-31"},
		{name: "Pacific/Auckland", zone: "Pacific/Auckland", wantFrom: "2027-01-01", wantTo: "2027-01-31"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, func(cfg *Config) {
				cfg.BuildingTimeZone = tc.zone
			})
			env.printAt(t, "member-001", when, 2, 1, "false", "A4")
			env.svc.now = func() time.Time { return when }

			adminCookie, _ := env.adminLogin()
			resp, body := env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /admin status = %d, want 200 (body %s)", resp.StatusCode, body)
			}
			section := adminPageCountsSection(t, body)
			for _, want := range []string{
				`name="from" value="` + tc.wantFrom + `"`,
				`name="to" value="` + tc.wantTo + `"`,
				"<p>Pages: 2, jobs: 1, two-sided sheets: 0, one-sided sheets: 2</p>",
			} {
				if !strings.Contains(section, want) {
					t.Errorf("default period in %s is missing %q: %s", tc.zone, want, section)
				}
			}
		})
	}
}

func TestAdminPageCountsInvalidDates(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, _ := env.adminLogin()
	queries := []string{
		"?from=not-a-date&to=2027-01-31",
		"?from=2027-01-01&to=not-a-date",
		"?from=2027-13-01&to=2027-13-31",
		"?from=2027-02-01&to=2027-01-01",
		"?from=2027-01-01",
		"?to=2027-01-31",
	}
	for _, q := range queries {
		resp, body := env.do(http.MethodGet, "/admin"+q, adminCookie, nil, nil, "")
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("GET /admin%s status = %d, want 400 (body %s)", q, resp.StatusCode, body)
			continue
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
			t.Errorf("GET /admin%s Content-Type = %q, want text/plain", q, ct)
		}
		if strings.TrimSpace(string(body)) == "" {
			t.Errorf("GET /admin%s has no plain message", q)
		}
		for _, leaked := range []string{"<h2>Jobs</h2>", "<h2>Page counts</h2>"} {
			if strings.Contains(string(body), leaked) {
				t.Errorf("GET /admin%s returned admin page data: %q", q, leaked)
			}
		}
	}
}

func TestAdminPagesLogNoFileNameOrContent(t *testing.T) {
	env := newTestEnv(t, nil)
	filename := "private-admin-queue-name.pdf"
	marker := "PRIVATE-ADMIN-PAGE-CONTENT-MARKER-98765"
	pdf := append(makeTestPDF(2), []byte("% "+marker+"\n")...)
	memberCookie := env.memberCookie("member-001", "harbour-front")
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: pdf, filename: filename})
	job := env.claimOK(testPCFrontToken, "harbour-front-pc")
	resp, data := env.report(testPCFrontToken, job.JobID, protocol.Report{
		Result: protocol.ResultPrinted, PagesPrinted: 2, EventPages: intPtr(2),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("report status = %d, want 200 (body %s)", resp.StatusCode, data)
	}

	adminCookie, _ := env.adminLogin()
	for _, path := range []string{"/admin", "/admin?from=2027-01-01&to=2027-01-31"} {
		resp, body := env.do(http.MethodGet, path, adminCookie, nil, nil, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200 (body %s)", path, resp.StatusCode, body)
		}
		if strings.Contains(string(body), filename) {
			t.Errorf("GET %s shows the uploaded file name", path)
		}
		if strings.Contains(string(body), marker) {
			t.Errorf("GET %s shows the file content", path)
		}
	}
	logs := env.logs.String()
	if logs == "" {
		t.Fatal("the service logged nothing; the log capture test needs some log output")
	}
	for _, secret := range []string{filename, marker, adminCookie} {
		if strings.Contains(logs, secret) {
			t.Errorf("logs contain a private file detail or session cookie: %q", secret)
		}
	}
}

func TestMemberPageDoesNotShowOtherMemberData(t *testing.T) {
	env := newTestEnv(t, nil)
	base := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return base }

	env.printAt(t, "member-002", base, 4, 2, "false", "A4")
	otherJobs := env.jobsFor("member-002")
	if len(otherJobs) != 1 {
		t.Fatalf("member-002 job count = %d, want 1", len(otherJobs))
	}

	memberCookie := env.memberCookieAt("member-001", base, "harbour-front")
	resp, body := env.do(http.MethodGet, "/", memberCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	text := string(body)
	if !strings.Contains(text, "Your printed pages: 0") {
		t.Errorf("member-001 page total is not 0: %s", text)
	}
	if strings.Contains(text, otherJobs[0].ID) {
		t.Error("member-001 page shows member-002's job id")
	}
	if strings.Contains(text, "member-002") {
		t.Error("member-001 page shows member-002")
	}
}
