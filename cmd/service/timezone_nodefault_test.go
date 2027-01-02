package main

import (
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const wantTimeZoneNotSetMessage = "The building time zone is not set yet. Set the building time zone first."

func newNoZoneTestEnv(t *testing.T) *testEnv {
	t.Helper()
	return newTestEnv(t, func(cfg *Config) {
		cfg.BuildingTimeZone = ""
	})
}

func newNoZoneTestEnvInDir(t *testing.T, dir string) *testEnv {
	t.Helper()
	return newTestEnvInDir(t, dir, func(cfg *Config) {
		cfg.BuildingTimeZone = ""
	})
}

func setBuildingTimeZone(t *testing.T, env *testEnv, adminCookie, csrf, zone string) {
	t.Helper()
	resp, body := env.doForm(http.MethodPost, "/admin/settings/timezone", adminCookie, url.Values{
		"csrf":      {csrf},
		"time_zone": {zone},
	})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin" {
		t.Fatalf("set time zone %q status = %d Location = %q, want 303 /admin (body %s)",
			zone, resp.StatusCode, resp.Header.Get("Location"), body)
	}
}

func TestServiceStartsWithoutBuildingTimeZone(t *testing.T) {
	env := newNoZoneTestEnv(t)
	env.svc.mu.Lock()
	zoneName := env.svc.timeZoneName
	loc := env.svc.location
	env.svc.mu.Unlock()
	if zoneName != "" || loc != nil {
		t.Fatalf("building time zone with none set = %q, %v; want not set", zoneName, loc)
	}

	// Uploads and print PC polling keep working with no zone.
	base := time.Date(2027, 1, 31, 20, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return base }
	cookie := env.memberCookieAt("member-001", base, "harbour-front")
	env.uploadOK(cookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
	job := env.claimOK(testPCFrontToken, "harbour-front-pc")
	resp, data := env.report(testPCFrontToken, job.JobID, protocol.Report{
		Result:       protocol.ResultPrinted,
		PagesPrinted: 1,
		EventPages:   intPtr(1),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("report printed without a zone status = %d, want 200 (body %s)", resp.StatusCode, data)
	}

	// Other connected endpoints keep working.
	auth := map[string]string{"Authorization": "Bearer " + testConnectedToken}
	resp, data = env.do(http.MethodGet, "/connected/v1/people", "", auth, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /connected/v1/people without a zone status = %d, want 200 (body %s)", resp.StatusCode, data)
	}

	// Page counts answer with a clear error until an admin sets the zone.
	resp, data = env.do(http.MethodGet, "/connected/v1/page-counts?from=2027-02-01&to=2027-02-28", "", auth, nil, "")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("page-counts without a zone status = %d, want 409 (body %s)", resp.StatusCode, data)
	}
	e := decodeAPIError(t, data)
	if e.Error.Code != protocol.CodeConflict {
		t.Errorf("page-counts without a zone code = %q, want conflict", e.Error.Code)
	}
	if e.Error.Message != wantTimeZoneNotSetMessage {
		t.Errorf("page-counts without a zone message = %q, want %q", e.Error.Message, wantTimeZoneNotSetMessage)
	}

	// The admin page still renders, and pairing still works.
	adminCookie, csrf := env.adminLogin()
	resp, body := env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin without a zone status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.doForm(http.MethodPost, "/admin/print-pcs/pair", adminCookie, url.Values{
		"csrf": {csrf}, "printer": {"harbour-front"}, "label": {"Front desk"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("POST /admin/print-pcs/pair without a zone status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
}

func TestAdminPageWithoutBuildingTimeZone(t *testing.T) {
	env := newNoZoneTestEnv(t)
	adminCookie, _ := env.adminLogin()
	resp, body := env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin without a zone status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	page := string(body)
	for _, want := range []string{
		"<h2>People</h2>",
		"<h2>Printers</h2>",
		`name="time_zone" value=""`,
		"/admin/settings/timezone",
		wantTimeZoneNotSetMessage,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("admin page without a zone is missing %q", want)
		}
	}
	if strings.Contains(page, "Current time zone:") {
		t.Errorf("admin page without a zone shows a current time zone")
	}
	section := adminPageCountsSection(t, body)
	if !strings.Contains(section, wantTimeZoneNotSetMessage) {
		t.Errorf("admin page counts section does not show the not-set message: %s", section)
	}
	for _, unwanted := range []string{"<h3>", "<p>Pages:", "Local dates in"} {
		if strings.Contains(section, unwanted) {
			t.Errorf("admin page counts section shows %q without a zone: %s", unwanted, section)
		}
	}
}

func TestAdminSettingZoneStoresAndEnablesCounts(t *testing.T) {
	env := newNoZoneTestEnv(t)
	// 2027-01-31T20:00:00Z is 2027-02-01 09:00 in Pacific/Auckland.
	when := time.Date(2027, 1, 31, 20, 0, 0, 0, time.UTC)
	env.printAt(t, "member-001", when, 2, 1, "false", "A4")

	auth := map[string]string{"Authorization": "Bearer " + testConnectedToken}
	resp, data := env.do(http.MethodGet, "/connected/v1/page-counts?from=2027-02-01&to=2027-02-28", "", auth, nil, "")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("page-counts before setting the zone status = %d, want 409 (body %s)", resp.StatusCode, data)
	}

	adminCookie, csrf := env.adminLogin()
	setBuildingTimeZone(t, env, adminCookie, csrf, "Pacific/Auckland")
	stored, err := loadSettings(env.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if stored.BuildingTimeZone != "Pacific/Auckland" {
		t.Errorf("stored building_time_zone = %q, want Pacific/Auckland", stored.BuildingTimeZone)
	}

	answer := env.pageCountsAnswer(t, "?from=2027-02-01&to=2027-02-28")
	if answer.TimeZone != "Pacific/Auckland" {
		t.Errorf("page-counts time_zone = %q, want Pacific/Auckland", answer.TimeZone)
	}
	if len(answer.People) != 1 || answer.People[0].Person != "member-001" ||
		answer.People[0].Pages != 2 || answer.People[0].Jobs != 1 {
		t.Errorf("page-counts after setting the zone = %+v, want member-001 2 pages 1 job", answer.People)
	}
	jan := env.pageCountsAnswer(t, "?from=2027-01-01&to=2027-01-31")
	if len(jan.People) != 0 {
		t.Errorf("January counts after setting Pacific/Auckland = %+v, want none", jan.People)
	}

	resp, body := env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin after setting the zone status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	page := string(body)
	if strings.Contains(page, wantTimeZoneNotSetMessage) {
		t.Errorf("admin page still shows the not-set message after setting the zone")
	}
	if !strings.Contains(page, "Pacific/Auckland") {
		t.Errorf("admin page does not show Pacific/Auckland")
	}
	section := adminPageCountsSection(t, body)
	if !strings.Contains(section, "Local dates in Pacific/Auckland") {
		t.Errorf("admin page counts section does not show the zone used: %s", section)
	}
	if !strings.Contains(section, "<p>Pages: 2, jobs: 1, two-sided sheets: 0, one-sided sheets: 2</p>") {
		t.Errorf("admin page counts section does not show member-001 with 2 pages: %s", section)
	}
}

func TestPageCountsAnswerCarriesBuildingTimeZone(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.BuildingTimeZone = "Pacific/Auckland"
	})
	env.printAt(t, "member-001", time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC), 1, 1, "false", "A4")
	answer := env.pageCountsAnswer(t, "?from=2027-01-01&to=2027-01-31")
	if answer.TimeZone != "Pacific/Auckland" {
		t.Errorf("time_zone = %q, want Pacific/Auckland", answer.TimeZone)
	}
	if len(answer.People) != 1 || answer.People[0].Person != "member-001" {
		t.Errorf("people = %+v, want member-001", answer.People)
	}
	empty := env.pageCountsAnswer(t, "?from=2027-02-01&to=2027-02-28")
	if empty.TimeZone != "Pacific/Auckland" {
		t.Errorf("empty period time_zone = %q, want Pacific/Auckland", empty.TimeZone)
	}
	if len(empty.People) != 0 {
		t.Errorf("empty period people = %+v, want none", empty.People)
	}
}

func TestPageCountsLocalMidnightBoundaries(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.BuildingTimeZone = "Pacific/Auckland"
	})
	// 2027-01-31T10:30:00Z is 2027-01-31 23:30 NZDT.
	// 2027-01-31T11:30:00Z is 2027-02-01 00:30 NZDT.
	env.printAt(t, "member-001", time.Date(2027, 1, 31, 10, 30, 0, 0, time.UTC), 1, 1, "false", "A4")
	env.printAt(t, "member-001", time.Date(2027, 1, 31, 11, 30, 0, 0, time.UTC), 2, 1, "false", "A4")

	jan31 := env.pageCountsAnswer(t, "?from=2027-01-31&to=2027-01-31")
	if len(jan31.People) != 1 || jan31.People[0].Jobs != 1 || jan31.People[0].Pages != 1 {
		t.Errorf("2027-01-31 counts = %+v, want 1 job 1 page", jan31.People)
	}
	if len(jan31.People) == 1 &&
		(len(jan31.People[0].Days) != 1 || jan31.People[0].Days[0].Date != "2027-01-31") {
		t.Errorf("2027-01-31 days = %+v, want date 2027-01-31", jan31.People[0].Days)
	}
	feb1 := env.pageCountsAnswer(t, "?from=2027-02-01&to=2027-02-01")
	if len(feb1.People) != 1 || feb1.People[0].Jobs != 1 || feb1.People[0].Pages != 2 {
		t.Errorf("2027-02-01 counts = %+v, want 1 job 2 pages", feb1.People)
	}
	if len(feb1.People) == 1 &&
		(len(feb1.People[0].Days) != 1 || feb1.People[0].Days[0].Date != "2027-02-01") {
		t.Errorf("2027-02-01 days = %+v, want date 2027-02-01", feb1.People[0].Days)
	}
}

func TestZoneChangeAfterPrintDoesNotMoveMonth(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.BuildingTimeZone = "Pacific/Auckland"
	})
	// 2027-01-31T10:00:00Z is 2027-01-31 23:00 NZDT.
	// 2027-01-31T20:00:00Z is 2027-02-01 09:00 NZDT.
	env.printAt(t, "member-001", time.Date(2027, 1, 31, 10, 0, 0, 0, time.UTC), 1, 1, "false", "A4")
	env.printAt(t, "member-001", time.Date(2027, 1, 31, 20, 0, 0, 0, time.UTC), 3, 1, "false", "A4")

	beforeJan := env.pageCountsAnswer(t, "?from=2027-01-01&to=2027-01-31")
	beforeFeb := env.pageCountsAnswer(t, "?from=2027-02-01&to=2027-02-28")
	if len(beforeJan.People) != 1 || beforeJan.People[0].Pages != 1 || beforeJan.People[0].Jobs != 1 {
		t.Fatalf("January before zone change = %+v, want 1 page 1 job", beforeJan.People)
	}
	if len(beforeFeb.People) != 1 || beforeFeb.People[0].Pages != 3 || beforeFeb.People[0].Jobs != 1 {
		t.Fatalf("February before zone change = %+v, want 3 pages 1 job", beforeFeb.People)
	}

	adminCookie, csrf := env.adminLogin()
	setBuildingTimeZone(t, env, adminCookie, csrf, "UTC")

	afterJan := env.pageCountsAnswer(t, "?from=2027-01-01&to=2027-01-31")
	afterFeb := env.pageCountsAnswer(t, "?from=2027-02-01&to=2027-02-28")
	if afterJan.TimeZone != "UTC" || afterFeb.TimeZone != "UTC" {
		t.Errorf("time_zone after change = %q, %q; want UTC", afterJan.TimeZone, afterFeb.TimeZone)
	}
	if !reflect.DeepEqual(beforeJan.People, afterJan.People) {
		t.Errorf("January counts moved after zone change: before %+v after %+v", beforeJan.People, afterJan.People)
	}
	if !reflect.DeepEqual(beforeFeb.People, afterFeb.People) {
		t.Errorf("February counts moved after zone change: before %+v after %+v", beforeFeb.People, afterFeb.People)
	}

	// The default current-month view uses the new zone.
	env.svc.now = func() time.Time { return time.Date(2027, 1, 31, 20, 0, 0, 0, time.UTC) }
	resp, body := env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin after zone change status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	section := adminPageCountsSection(t, body)
	for _, want := range []string{
		`name="from" value="2027-01-01"`,
		`name="to" value="2027-01-31"`,
		"Local dates in UTC",
		"<p>Pages: 1, jobs: 1, two-sided sheets: 0, one-sided sheets: 1</p>",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("admin default month after zone change is missing %q: %s", want, section)
		}
	}
}

func TestJobPrintedBeforeZoneSetFixedInFirstZone(t *testing.T) {
	dir := t.TempDir()
	env := newNoZoneTestEnvInDir(t, dir)
	// 2027-01-31T20:00:00Z is 2027-02-01 09:00 in Pacific/Auckland and
	// 2027-01-31 20:00 in UTC.
	env.printAt(t, "member-001", time.Date(2027, 1, 31, 20, 0, 0, 0, time.UTC), 2, 1, "false", "A4")

	auth := map[string]string{"Authorization": "Bearer " + testConnectedToken}
	resp, data := env.do(http.MethodGet, "/connected/v1/page-counts?from=2027-01-01&to=2027-02-28", "", auth, nil, "")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("page-counts before the first zone status = %d, want 409 (body %s)", resp.StatusCode, data)
	}

	adminCookie, csrf := env.adminLogin()
	setBuildingTimeZone(t, env, adminCookie, csrf, "Pacific/Auckland")

	feb := env.pageCountsAnswer(t, "?from=2027-02-01&to=2027-02-28")
	if len(feb.People) != 1 || feb.People[0].Pages != 2 || feb.People[0].Jobs != 1 {
		t.Fatalf("February after first zone = %+v, want 2 pages 1 job", feb.People)
	}
	jan := env.pageCountsAnswer(t, "?from=2027-01-01&to=2027-01-31")
	if len(jan.People) != 0 {
		t.Fatalf("January after first zone = %+v, want none", jan.People)
	}
	jobs := env.jobsFor("member-001")
	if len(jobs) != 1 || jobs[0].PrintedLocalDate != "2027-02-01" {
		t.Fatalf("job after first zone = %+v, want printed local date 2027-02-01", jobs)
	}

	setBuildingTimeZone(t, env, adminCookie, csrf, "UTC")

	jan = env.pageCountsAnswer(t, "?from=2027-01-01&to=2027-01-31")
	if len(jan.People) != 0 {
		t.Errorf("January after changing to UTC = %+v, want none; the job was fixed in the first zone", jan.People)
	}
	feb = env.pageCountsAnswer(t, "?from=2027-02-01&to=2027-02-28")
	if len(feb.People) != 1 || feb.People[0].Pages != 2 || feb.People[0].Jobs != 1 {
		t.Errorf("February after changing to UTC = %+v, want 2 pages 1 job", feb.People)
	}

	// The fixed local date survives a restart.
	env.svc.Close()
	_ = env.srv.Close()
	_ = env.ln.Close()
	env2 := newNoZoneTestEnvInDir(t, dir)
	jan = env2.pageCountsAnswer(t, "?from=2027-01-01&to=2027-01-31")
	if len(jan.People) != 0 {
		t.Errorf("January after restart = %+v, want none", jan.People)
	}
	feb = env2.pageCountsAnswer(t, "?from=2027-02-01&to=2027-02-28")
	if len(feb.People) != 1 || feb.People[0].Pages != 2 || feb.People[0].Jobs != 1 {
		t.Errorf("February after restart = %+v, want 2 pages 1 job", feb.People)
	}
	if feb.TimeZone != "UTC" {
		t.Errorf("time_zone after restart = %q, want UTC (stored setting)", feb.TimeZone)
	}
}
