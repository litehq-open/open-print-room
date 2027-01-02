package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

// printAt uploads, claims and reports a job as printed at the given instant.
// The building time zone then decides which local date it belongs to.
func (e *testEnv) printAt(t *testing.T, person string, when time.Time, pages, copies int, color, paper string) {
	t.Helper()
	e.svc.now = func() time.Time { return when }
	cookie := e.memberCookieAt(person, when, "harbour-front")
	e.uploadOK(cookie, uploadOpts{
		printer: "harbour-front",
		copies:  strconv.Itoa(copies),
		color:   color,
		paper:   paper,
		pdf:     makeTestPDF(pages),
	})
	job := e.claimOK(testPCFrontToken, "harbour-front-pc")
	resp, data := e.report(testPCFrontToken, job.JobID, protocol.Report{
		Result:       protocol.ResultPrinted,
		PagesPrinted: pages * copies,
		EventPages:   intPtr(pages * copies),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("report printed status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
}

type pageCountsAnswer struct {
	TimeZone string           `json:"time_zone"`
	People   []pageCountEntry `json:"people"`
}

func (e *testEnv) pageCountsAnswer(t *testing.T, query string) pageCountsAnswer {
	t.Helper()
	auth := map[string]string{"Authorization": "Bearer " + testConnectedToken}
	resp, data := e.do(http.MethodGet, "/connected/v1/page-counts"+query, "", auth, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page-counts%s status = %d, want 200 (body %s)", query, resp.StatusCode, data)
	}
	var out pageCountsAnswer
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("page-counts%s body is not JSON: %v (body %s)", query, err, data)
	}
	if out.People == nil {
		t.Fatalf("page-counts%s people is null, want an array (body %s)", query, data)
	}
	return out
}

func (e *testEnv) pageCounts(t *testing.T, query string) []pageCountEntry {
	t.Helper()
	return e.pageCountsAnswer(t, query).People
}

func TestBuildingTimeZoneSetting(t *testing.T) {
	dir := t.TempDir()
	env := newTestEnvInDir(t, dir, func(cfg *Config) {
		cfg.BuildingTimeZone = ""
	})

	zoneState := func(e *testEnv) (string, *time.Location) {
		e.svc.mu.Lock()
		defer e.svc.mu.Unlock()
		return e.svc.timeZoneName, e.svc.location
	}
	if name, loc := zoneState(env); name != "" || loc != nil {
		t.Fatalf("building time zone with none set = %q, %v; want not set", name, loc)
	}

	adminCookie, csrf := env.adminLogin()
	resp, body := env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), `name="time_zone" value=""`) {
		t.Errorf("admin page without a zone does not have an empty time_zone field: %s", body)
	}
	if !strings.Contains(string(body), "/admin/settings/timezone") {
		t.Errorf("admin page has no time zone form action: %s", body)
	}
	if !strings.Contains(string(body), "Set the building time zone first") {
		t.Errorf("admin page without a zone does not ask for the building time zone first")
	}

	// Invalid and unknown names are refused with a plain message and change
	// nothing.
	for _, bad := range []string{"Not/AZone", "", "Local", "../../etc/passwd"} {
		resp, body = env.doForm(http.MethodPost, "/admin/settings/timezone", adminCookie, url.Values{
			"csrf": {csrf}, "time_zone": {bad},
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("time zone %q status = %d, want 400 (body %s)", bad, resp.StatusCode, body)
		}
		if strings.TrimSpace(string(body)) == "" {
			t.Errorf("time zone %q refusal has no plain message", bad)
		}
		if name, loc := zoneState(env); name != "" || loc != nil {
			t.Errorf("time zone after refusing %q = %q, %v; want still not set", bad, name, loc)
		}
	}

	// Missing or wrong CSRF is refused and changes nothing.
	resp, _ = env.doForm(http.MethodPost, "/admin/settings/timezone", adminCookie, url.Values{
		"csrf": {"wrong"}, "time_zone": {"Pacific/Auckland"},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("time zone with bad CSRF status = %d, want 403", resp.StatusCode)
	}
	if name, loc := zoneState(env); name != "" || loc != nil {
		t.Errorf("time zone after bad CSRF = %q, %v; want still not set", name, loc)
	}

	// A valid IANA zone is accepted and saved.
	resp, body = env.doForm(http.MethodPost, "/admin/settings/timezone", adminCookie, url.Values{
		"csrf": {csrf}, "time_zone": {"Pacific/Auckland"},
	})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin" {
		t.Fatalf("set time zone status = %d Location = %q, want 303 /admin (body %s)",
			resp.StatusCode, resp.Header.Get("Location"), body)
	}
	if name, loc := zoneState(env); name != "Pacific/Auckland" || loc == nil {
		t.Errorf("time zone = %q, %v; want Pacific/Auckland", name, loc)
	}
	resp, body = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Pacific/Auckland") {
		t.Errorf("admin page after set status = %d, want Pacific/Auckland shown", resp.StatusCode)
	}

	// The setting survives a restart.
	env.svc.Close()
	_ = env.srv.Close()
	_ = env.ln.Close()
	env2 := newTestEnvInDir(t, dir, func(cfg *Config) {
		cfg.BuildingTimeZone = ""
	})
	if name, loc := zoneState(env2); name != "Pacific/Auckland" || loc == nil {
		t.Errorf("time zone after restart = %q, %v; want Pacific/Auckland", name, loc)
	}

	// An unknown zone in the config file is refused at start.
	cfg := testConfig(t, t.TempDir())
	cfg.BuildingTimeZone = "Not/AZone"
	if _, err := NewService(cfg, nil); err == nil {
		t.Error("NewService() with an unknown building_time_zone = nil error, want refusal")
	}
}

func TestBuildingTimeZoneDST(t *testing.T) {
	// New Zealand daylight saving ends first Sunday of April at 03:00 local
	// (UTC+13 to UTC+12) and starts last Sunday of September at 02:00 local
	// (UTC+12 to UTC+13). Each case checks the local date assignment just
	// before and just after the change, including the local midnight after it.
	cases := []struct {
		name      string
		when      time.Time
		wantLocal string
		wantDate  string
	}{
		{"April before change at local midnight", time.Date(2027, 4, 3, 11, 30, 0, 0, time.UTC), "2027-04-04 00:30 +1300", "2027-04-04"},
		{"April just before change", time.Date(2027, 4, 3, 13, 30, 0, 0, time.UTC), "2027-04-04 02:30 +1300", "2027-04-04"},
		{"April just after change", time.Date(2027, 4, 3, 15, 30, 0, 0, time.UTC), "2027-04-04 03:30 +1200", "2027-04-04"},
		{"April after change at local midnight", time.Date(2027, 4, 4, 11, 30, 0, 0, time.UTC), "2027-04-04 23:30 +1200", "2027-04-04"},
		{"September before change at local midnight", time.Date(2026, 9, 26, 11, 30, 0, 0, time.UTC), "2026-09-26 23:30 +1200", "2026-09-26"},
		{"September just before change", time.Date(2026, 9, 26, 13, 30, 0, 0, time.UTC), "2026-09-27 01:30 +1200", "2026-09-27"},
		{"September just after change", time.Date(2026, 9, 26, 14, 30, 0, 0, time.UTC), "2026-09-27 03:30 +1300", "2026-09-27"},
		{"September after change at local midnight", time.Date(2026, 9, 27, 11, 30, 0, 0, time.UTC), "2026-09-28 00:30 +1300", "2026-09-28"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loc, err := time.LoadLocation("Pacific/Auckland")
			if err != nil {
				t.Fatalf("LoadLocation(Pacific/Auckland) error = %v; zone data is not carried", err)
			}
			if got := tc.when.In(loc).Format("2006-01-02 15:04 -0700"); got != tc.wantLocal {
				t.Fatalf("test vector local time = %q, want %q", got, tc.wantLocal)
			}
			env := newTestEnv(t, func(cfg *Config) {
				cfg.BuildingTimeZone = "Pacific/Auckland"
			})
			env.printAt(t, "member-001", tc.when, 1, 1, "false", "A4")
			counts := env.pageCounts(t, "?from="+tc.wantDate+"&to="+tc.wantDate)
			if len(counts) != 1 || counts[0].Person != "member-001" || counts[0].Pages != 1 || counts[0].Jobs != 1 {
				t.Errorf("page-counts on %s = %+v, want member-001 with 1 page 1 job", tc.wantDate, counts)
			}
		})
	}
}

func TestBuildingTimeZoneOnlyDocumentedFormField(t *testing.T) {
	env := newTestEnv(t, nil)
	zoneName := func() string {
		env.svc.mu.Lock()
		defer env.svc.mu.Unlock()
		return env.svc.timeZoneName
	}
	adminCookie, csrf := env.adminLogin()

	// Undocumented alias fields are not read: the request is refused with a
	// plain message and the setting is unchanged.
	for _, field := range []string{"timezone", "building_time_zone"} {
		resp, body := env.doForm(http.MethodPost, "/admin/settings/timezone", adminCookie, url.Values{
			"csrf": {csrf}, field: {"Pacific/Auckland"},
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("alias field %q status = %d, want 400 (body %s)", field, resp.StatusCode, body)
		}
		if strings.TrimSpace(string(body)) == "" {
			t.Errorf("alias field %q refusal has no plain message", field)
		}
		if got := zoneName(); got != "UTC" {
			t.Errorf("time zone after alias field %q = %q, want unchanged UTC", field, got)
		}
	}

	// The undocumented route /admin/settings is not served.
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		resp, body := env.doForm(method, "/admin/settings", adminCookie, url.Values{
			"csrf": {csrf}, "time_zone": {"Pacific/Auckland"},
		})
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s /admin/settings status = %d, want 404 (body %s)", method, resp.StatusCode, body)
		}
		if got := zoneName(); got != "UTC" {
			t.Errorf("time zone after %s /admin/settings = %q, want unchanged UTC", method, got)
		}
	}
}

func TestBuildingTimeZoneMidnightTransition(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatalf("LoadLocation(America/Santiago) error = %v; zone data is not carried", err)
	}
	cases := []struct {
		name string
		// before and after are just outside the local day; start and end are
		// the first and last instants of that day.
		before, start, end, after time.Time
		prev, day, next         string
	}{
		{
			name: "spring forward at midnight",
			// On 2027-09-05 the clock moves from 00:00 to 01:00, so local
			// midnight does not exist.
			before: time.Date(2027, 9, 5, 3, 59, 59, 0, time.UTC),
			start:  time.Date(2027, 9, 5, 4, 0, 0, 0, time.UTC),
			end:    time.Date(2027, 9, 6, 2, 59, 59, 0, time.UTC),
			after:  time.Date(2027, 9, 6, 3, 0, 0, 0, time.UTC),
			prev:   "2027-09-04",
			day:    "2027-09-05",
			next:   "2027-09-06",
		},
		{
			name: "fall back at midnight",
			// On 2027-04-04 the clock moves from 00:00 back to 23:00 on the
			// day before.
			before: time.Date(2027, 4, 4, 3, 59, 59, 0, time.UTC),
			start:  time.Date(2027, 4, 4, 4, 0, 0, 0, time.UTC),
			end:    time.Date(2027, 4, 5, 3, 59, 59, 0, time.UTC),
			after:  time.Date(2027, 4, 5, 4, 0, 0, 0, time.UTC),
			prev:   "2027-04-03",
			day:    "2027-04-04",
			next:   "2027-04-05",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checks := []struct {
				when     time.Time
				wantDate string
			}{
				{tc.before, tc.prev},
				{tc.start, tc.day},
				{tc.end, tc.day},
				{tc.after, tc.next},
			}
			for _, c := range checks {
				if got := c.when.In(loc).Format("2006-01-02"); got != c.wantDate {
					t.Fatalf("test vector %s local date = %q, want %q", c.when, got, c.wantDate)
				}
			}
			env := newTestEnv(t, func(cfg *Config) {
				cfg.BuildingTimeZone = "America/Santiago"
			})
			for _, c := range checks {
				env.printAt(t, "member-001", c.when, 1, 1, "false", "A4")
			}
			countJobs := func(from, to string) int {
				t.Helper()
				counts := env.pageCounts(t, "?from="+from+"&to="+to)
				if len(counts) == 0 {
					return 0
				}
				if len(counts) != 1 || counts[0].Person != "member-001" {
					t.Fatalf("page-counts %s..%s = %+v, want only member-001", from, to, counts)
				}
				return counts[0].Jobs
			}
			if got := countJobs(tc.day, tc.day); got != 2 {
				t.Errorf("jobs on %s = %d, want 2 (first instant through last instant)", tc.day, got)
			}
			if got := countJobs(tc.prev, tc.prev); got != 1 {
				t.Errorf("jobs on %s = %d, want 1", tc.prev, got)
			}
			if got := countJobs(tc.next, tc.next); got != 1 {
				t.Errorf("jobs on %s = %d, want 1", tc.next, got)
			}
			if got := countJobs(tc.prev, tc.next); got != 4 {
				t.Errorf("jobs from %s to %s = %d, want 4", tc.prev, tc.next, got)
			}
		})
	}
}

func TestPageCountsBuildingTimeZoneExample(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.BuildingTimeZone = "Pacific/Auckland"
	})
	// 2026-12-31T20:00:00Z is 2027-01-01 09:00 in Pacific/Auckland.
	env.printAt(t, "member-001", time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC), 2, 1, "false", "A4")

	jan := env.pageCounts(t, "?from=2027-01-01&to=2027-01-31")
	if len(jan) != 1 || jan[0].Person != "member-001" || jan[0].Pages != 2 || jan[0].Jobs != 1 {
		t.Errorf("January 2027 in Pacific/Auckland = %+v, want member-001 2 pages 1 job", jan)
	}
	dec := env.pageCounts(t, "?from=2026-12-01&to=2026-12-31")
	if len(dec) != 0 {
		t.Errorf("December 2026 in Pacific/Auckland = %+v, want no entries", dec)
	}

	// Changing the building time zone afterwards does not move a job that was
	// already printed: it stays on the local date it had when printed.
	adminCookie, csrf := env.adminLogin()
	resp, body := env.doForm(http.MethodPost, "/admin/settings/timezone", adminCookie, url.Values{
		"csrf": {csrf}, "time_zone": {"UTC"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("set time zone to UTC status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	jan = env.pageCounts(t, "?from=2027-01-01&to=2027-01-31")
	if len(jan) != 1 || jan[0].Person != "member-001" || jan[0].Pages != 2 || jan[0].Jobs != 1 {
		t.Errorf("January 2027 after changing the zone to UTC = %+v, want the printed job still in January", jan)
	}
	dec = env.pageCounts(t, "?from=2026-12-01&to=2026-12-31")
	if len(dec) != 0 {
		t.Errorf("December 2026 after changing the zone to UTC = %+v, want no entries", dec)
	}
	if answer := env.pageCountsAnswer(t, "?from=2027-01-01&to=2027-01-31"); answer.TimeZone != "UTC" {
		t.Errorf("time_zone after changing the zone = %q, want UTC", answer.TimeZone)
	}
}

func TestPageCountsBuildingTimeZoneBoundaries(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.BuildingTimeZone = "Pacific/Auckland"
	})
	// ?from=2027-01-01&to=2027-01-31 in Pacific/Auckland covers
	// [2026-12-31T11:00:00Z, 2027-01-31T11:00:00Z).
	instants := []time.Time{
		time.Date(2026, 12, 31, 10, 59, 59, 0, time.UTC),
		time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC),
		time.Date(2027, 1, 31, 10, 59, 59, 0, time.UTC),
		time.Date(2027, 1, 31, 11, 0, 0, 0, time.UTC),
	}
	for _, when := range instants {
		env.printAt(t, "member-001", when, 1, 1, "false", "A4")
	}
	jan := env.pageCounts(t, "?from=2027-01-01&to=2027-01-31")
	if len(jan) != 1 || jan[0].Person != "member-001" || jan[0].Pages != 2 || jan[0].Jobs != 2 {
		t.Errorf("January 2027 boundaries = %+v, want member-001 2 pages 2 jobs", jan)
	}
	if dec := env.pageCounts(t, "?from=2026-12-31&to=2026-12-31"); len(dec) != 1 || dec[0].Pages != 1 {
		t.Errorf("2026-12-31 = %+v, want 1 page", dec)
	}
	if feb := env.pageCounts(t, "?from=2027-02-01&to=2027-02-01"); len(feb) != 1 || feb[0].Pages != 1 {
		t.Errorf("2027-02-01 = %+v, want 1 page", feb)
	}
}

func TestPageCountsSplitByColorAndPaper(t *testing.T) {
	env := newTestEnv(t, nil)
	base := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return base }

	// member-001: two true/A4 jobs (one split entry for the combination),
	// true/A3, false/A4 and false/A3. Copies are included in pages.
	env.printAt(t, "member-001", base, 3, 2, "true", "A4")
	env.printAt(t, "member-001", base, 2, 1, "true", "A4")
	env.printAt(t, "member-001", base, 1, 1, "true", "A3")
	env.printAt(t, "member-001", base, 1, 3, "false", "A4")
	env.printAt(t, "member-001", base, 2, 2, "false", "A3")

	// member-002: one false/A4 printed job.
	env.printAt(t, "member-002", base, 1, 1, "false", "A4")

	// Failed, unknown and queued jobs are never counted.
	printWithResult := func(person string, result string) {
		t.Helper()
		cookie := env.memberCookieAt(person, base, "harbour-front")
		env.uploadOK(cookie, uploadOpts{printer: "harbour-front", copies: "1", color: "true", paper: "A4", pdf: makeTestPDF(5)})
		job := env.claimOK(testPCFrontToken, "harbour-front-pc")
		resp, data := env.report(testPCFrontToken, job.JobID, protocol.Report{
			Result: result, PagesPrinted: 5, EventPages: intPtr(5),
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("report %s status = %d, want 200 (body %s)", result, resp.StatusCode, data)
		}
	}
	printWithResult("member-001", protocol.ResultFailed)
	printWithResult("member-001", protocol.ResultUnknown)
	printWithResult("member-002", protocol.ResultFailed)
	// A queued job that is never claimed is not counted either.
	queuedCookie := env.memberCookieAt("member-001", base, "harbour-front")
	env.uploadOK(queuedCookie, uploadOpts{printer: "harbour-front", copies: "1", color: "true", paper: "A4", pdf: makeTestPDF(9)})

	check := func(label string) {
		t.Helper()
		counts := env.pageCounts(t, "?from=2027-01-01&to=2027-01-31")
		if len(counts) != 2 {
			t.Fatalf("%s: page-counts = %+v, want 2 people", label, counts)
		}
		one := counts[0]
		if one.Person != "member-001" || one.Pages != 16 || one.Jobs != 5 {
			t.Errorf("%s: member-001 = %+v, want 16 pages 5 jobs", label, one)
		}
		wantSplit := []pageSplitEntry{
			{Printer: "harbour-front", Paper: "A4", Color: true, Sides: "one-sided", Pages: 8, Jobs: 2, OneSidedSheets: 8},
			{Printer: "harbour-front", Paper: "A4", Color: false, Sides: "one-sided", Pages: 3, Jobs: 1, OneSidedSheets: 3},
			{Printer: "harbour-front", Paper: "A3", Color: true, Sides: "one-sided", Pages: 1, Jobs: 1, OneSidedSheets: 1},
			{Printer: "harbour-front", Paper: "A3", Color: false, Sides: "one-sided", Pages: 4, Jobs: 1, OneSidedSheets: 4},
		}
		if len(one.Split) != len(wantSplit) {
			t.Fatalf("%s: member-001 split = %+v, want %+v", label, one.Split, wantSplit)
		}
		for i := range wantSplit {
			if one.Split[i] != wantSplit[i] {
				t.Errorf("%s: member-001 split[%d] = %+v, want %+v", label, i, one.Split[i], wantSplit[i])
			}
		}
		splitPages, splitJobs := 0, 0
		for _, s := range one.Split {
			splitPages += s.Pages
			splitJobs += s.Jobs
		}
		if splitPages != one.Pages || splitJobs != one.Jobs {
			t.Errorf("%s: split sums = %d pages %d jobs, want %d pages %d jobs",
				label, splitPages, splitJobs, one.Pages, one.Jobs)
		}
		two := counts[1]
		if two.Person != "member-002" || two.Pages != 1 || two.Jobs != 1 {
			t.Errorf("%s: member-002 = %+v, want 1 page 1 job", label, two)
		}
		wantTwoSplit := pageSplitEntry{
			Printer: "harbour-front", Paper: "A4", Color: false, Sides: "one-sided",
			Pages: 1, Jobs: 1, OneSidedSheets: 1,
		}
		if len(two.Split) != 1 || two.Split[0] != wantTwoSplit {
			t.Errorf("%s: member-002 split = %+v, want false/A4 1 page 1 job", label, two.Split)
		}
	}
	check("before sweep")

	// Let the queued job expire; it still never counts.
	env.svc.now = func() time.Time { return base.Add(25 * time.Hour) }
	env.svc.Sweep()
	check("after sweep")

	// The split order is deterministic across repeated requests.
	auth := map[string]string{"Authorization": "Bearer " + testConnectedToken}
	var first string
	for i := 0; i < 5; i++ {
		resp, data := env.do(http.MethodGet, "/connected/v1/page-counts?from=2027-01-01&to=2027-01-31", "", auth, nil, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("page-counts status = %d, want 200", resp.StatusCode)
		}
		if i == 0 {
			first = string(data)
		} else if string(data) != first {
			t.Errorf("page-counts response changed between requests: %s vs %s", first, data)
		}
	}

	// An empty period is an empty people array and still carries the zone.
	emptyAnswer := env.pageCountsAnswer(t, "?from=2027-02-01&to=2027-02-28")
	if len(emptyAnswer.People) != 0 {
		t.Errorf("empty period = %+v, want no entries", emptyAnswer.People)
	}
	if emptyAnswer.TimeZone != "UTC" {
		t.Errorf("empty period time_zone = %q, want UTC", emptyAnswer.TimeZone)
	}
}
