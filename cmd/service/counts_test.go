package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func effectiveCompany(s *Service, person string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.companyFor(person)
}

func TestAddSheets(t *testing.T) {
	cases := []struct {
		pages, copies int
		duplex        bool
		two, one      int
	}{
		{1, 1, true, 0, 1},
		{2, 1, true, 1, 0},
		{3, 1, true, 1, 1},
		{5, 3, true, 6, 3},
		{1000000, 2, true, 1000000, 0},
		{3, 4, false, 0, 12},
	}
	for _, tc := range cases {
		two, one := addSheets(tc.pages, tc.copies, tc.duplex)
		if two != tc.two || one != tc.one {
			t.Errorf("addSheets(%d, %d, %t) = %d, %d; want %d, %d",
				tc.pages, tc.copies, tc.duplex, two, one, tc.two, tc.one)
		}
	}
}

func TestPageCountsWeekCutsAndRangeClip(t *testing.T) {
	env := newTestEnv(t, nil)
	jan2 := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	jan8 := time.Date(2027, 1, 8, 12, 0, 0, 0, time.UTC)
	env.svc.mu.Lock()
	for id, when := range map[string]time.Time{"job-a": jan2, "job-b": jan8} {
		printed := when
		env.svc.jobs[id] = &JobRecord{
			ID:        id,
			Person:    "member-001",
			Printer:   "harbour-front",
			Options:   protocol.Options{Paper: "A4", Copies: 1, Duplex: true},
			Pages:     3,
			State:     protocol.StatePrinted,
			PrintedAt: &printed,
		}
	}
	env.svc.mu.Unlock()
	counts, message := env.svc.pageCountsForPeriod("2027-01-02", "2027-01-08", time.UTC)
	if message != "" || len(counts) != 1 {
		t.Fatalf("counts = %+v, message = %q", counts, message)
	}
	if len(counts[0].Weeks) != 2 {
		t.Fatalf("weeks = %+v, want two range-clipped weeks", counts[0].Weeks)
	}
	if counts[0].Weeks[0].WeekStart != "2027-01-02" || counts[0].Weeks[0].WeekEnd != "2027-01-03" ||
		counts[0].Weeks[1].WeekStart != "2027-01-04" || counts[0].Weeks[1].WeekEnd != "2027-01-08" {
		t.Errorf("week boundaries = %+v", counts[0].Weeks)
	}
	if counts[0].TwoSidedSheets != 2 || counts[0].OneSidedSheets != 2 {
		t.Errorf("sheet totals = %d two-sided, %d one-sided", counts[0].TwoSidedSheets, counts[0].OneSidedSheets)
	}
}

func TestAdminCompanySetting(t *testing.T) {
	env := newTestEnv(t, nil)
	cookie, csrf := env.adminLogin()
	resp, _ := env.doForm(http.MethodPost, "/admin/people/member-001/company", cookie, url.Values{
		"csrf":    {"wrong"},
		"company": {"Harbour House"},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad CSRF status = %d, want 403", resp.StatusCode)
	}
	resp, _ = env.doForm(http.MethodPost, "/admin/people/member-001/company", cookie, url.Values{
		"csrf":    {csrf},
		"company": {"Harbour House"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("set company status = %d, want 303", resp.StatusCode)
	}
	pageResp, body := env.do(http.MethodGet, "/admin", cookie, nil, nil, "")
	if pageResp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Harbour House") {
		t.Fatalf("admin page does not show company (status %d)", pageResp.StatusCode)
	}
	auth := map[string]string{"Authorization": "Bearer " + testConnectedToken}
	peopleResp, peopleBody := env.do(http.MethodGet, "/connected/v1/people", "", auth, nil, "")
	if peopleResp.StatusCode != http.StatusOK || !strings.Contains(string(peopleBody), `"company":"Harbour House"`) {
		t.Fatalf("connected people does not include company: %s", peopleBody)
	}
	member := env.memberCookie("member-001", "harbour-front")
	env.uploadOK(member, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
	resp, _ = env.doForm(http.MethodPost, "/admin/people/member-001/company", cookie, url.Values{
		"csrf":    {csrf},
		"company": {""},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("clear company status = %d, want 303", resp.StatusCode)
	}
	if got := effectiveCompany(env.svc, "member-001"); got != "" {
		t.Errorf("company after clear = %q", got)
	}
	jobs := env.jobsFor("member-001")
	if len(jobs) != 1 || jobs[0].Company != "Harbour House" {
		t.Errorf("job company snapshot = %+v", jobs)
	}
}

func TestClearedCompanyOverrideSurvivesRestart(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.Companies = map[string]string{
			"member-001": "Harbour House A",
			"member-002": "Harbour House C",
		}
	})
	cookie, csrf := env.adminLogin()
	resp, _ := env.doForm(http.MethodPost, "/admin/people/member-001/company", cookie, url.Values{
		"csrf":    {csrf},
		"company": {""},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("clear company status = %d, want 303", resp.StatusCode)
	}
	stored, err := loadSettings(env.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if company, exists := stored.Companies["member-001"]; !exists || company != "" {
		t.Errorf("stored overrides after clear = %#v, want an explicit empty member-001 override", stored.Companies)
	}
	if _, exists := stored.Companies["member-002"]; exists {
		t.Errorf("stored overrides after clear include config company member-002: %#v", stored.Companies)
	}
	job, _, err := env.svc.createJob("member-001", "", "", "harbour-front",
		protocol.Options{Paper: "A4", Copies: 1}, 2, makeTestPDF(2))
	if err != nil {
		t.Fatal(err)
	}
	printed := env.svc.now()
	env.svc.mu.Lock()
	job.State, job.PrintedAt = protocol.StatePrinted, &printed
	if err := env.svc.saveJobLocked(job); err != nil {
		env.svc.mu.Unlock()
		t.Fatal(err)
	}
	env.svc.mu.Unlock()

	env.svc.Close()
	restarted, err := NewService(env.cfg, nil)
	if err != nil {
		t.Fatalf("NewService() after clear = %v", err)
	}
	env.svc = restarted
	t.Cleanup(restarted.Close)
	if got := effectiveCompany(restarted, "member-001"); got != "" {
		t.Errorf("cleared company after restart = %q, want empty", got)
	}
	if got := effectiveCompany(restarted, "member-002"); got != "Harbour House C" {
		t.Errorf("unmodified config company after restart = %q, want Harbour House C", got)
	}
	if got := restarted.jobs[job.ID].Company; got != "" {
		t.Errorf("job company after restart = %q, want empty snapshot", got)
	}
	counts, message := restarted.pageCountsForPeriod(printed.Format("2006-01-02"), printed.Format("2006-01-02"), time.UTC)
	if message != "" || len(counts) != 1 || len(counts[0].Split) != 1 || counts[0].Split[0].Company != "" {
		t.Errorf("counts after restart = %+v, message %q", counts, message)
	}
	peopleReq := httptest.NewRequest(http.MethodGet, "/connected/v1/people", nil)
	peopleReq.Header.Set("Authorization", "Bearer "+testConnectedToken)
	peopleRec := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(peopleRec, peopleReq)
	if peopleRec.Code != http.StatusOK ||
		!strings.Contains(peopleRec.Body.String(), `"person":"member-001","company":""`) ||
		!strings.Contains(peopleRec.Body.String(), `"person":"member-002","company":"Harbour House C"`) {
		t.Errorf("connected people after restart = %d %s", peopleRec.Code, peopleRec.Body.String())
	}
	loginReq := httptest.NewRequest(http.MethodGet, "/admin/login", nil)
	loginRec := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(loginRec, loginReq)
	var pending *http.Cookie
	for _, candidate := range loginRec.Result().Cookies() {
		if candidate.Name == cookieAdminLogin {
			pending = candidate
		}
	}
	if pending == nil {
		t.Fatal("admin login did not issue a pending cookie after restart")
	}
	loginBody := loginRec.Body.String()
	csrf = restarted.loginCSRF(pending.Value)
	if !strings.Contains(loginBody, csrf) {
		t.Fatal("admin login page did not contain its CSRF value")
	}
	form := url.Values{"password": {testAdminPassword}, "csrf": {csrf}}
	signInReq := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(form.Encode()))
	signInReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	signInReq.AddCookie(pending)
	signInRec := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(signInRec, signInReq)
	var adminSessionCookie *http.Cookie
	for _, candidate := range signInRec.Result().Cookies() {
		if candidate.Name == cookieAdmin {
			adminSessionCookie = candidate
		}
	}
	if signInRec.Code != http.StatusSeeOther || adminSessionCookie == nil {
		t.Fatalf("admin sign-in after restart = %d, cookie %v", signInRec.Code, adminSessionCookie)
	}
	adminReq := httptest.NewRequest(http.MethodGet, "/admin", nil)
	adminReq.AddCookie(adminSessionCookie)
	adminRec := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(adminRec, adminReq)
	if adminRec.Code != http.StatusOK || !strings.Contains(adminRec.Body.String(), `member-001 (company: )`) {
		t.Errorf("admin page after restart does not show empty company (status %d)", adminRec.Code)
	}
}

func TestTimeZoneOnlySaveDoesNotFreezeConfigCompanies(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.Companies = map[string]string{"member-001": "Harbour House A"}
	})
	adminCookie, csrf := env.adminLogin()
	resp, body := env.doForm(http.MethodPost, "/admin/settings/timezone", adminCookie, url.Values{
		"csrf":      {csrf},
		"time_zone": {"Pacific/Auckland"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("set time zone status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	stored, err := loadSettings(env.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Companies) != 0 {
		t.Errorf("time-zone-only save stored companies in settings.json: %#v", stored.Companies)
	}
	env.svc.Close()
	cfg := env.cfg
	cfg.Companies = map[string]string{"member-001": "Harbour House B"}
	restarted, err := NewService(cfg, nil)
	if err != nil {
		t.Fatalf("NewService() after config company change = %v", err)
	}
	defer restarted.Close()
	if got := effectiveCompany(restarted, "member-001"); got != "Harbour House B" {
		t.Errorf("company after config change and restart = %q, want Harbour House B", got)
	}
	peopleReq := httptest.NewRequest(http.MethodGet, "/connected/v1/people", nil)
	peopleReq.Header.Set("Authorization", "Bearer "+testConnectedToken)
	peopleRec := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(peopleRec, peopleReq)
	if peopleRec.Code != http.StatusOK ||
		!strings.Contains(peopleRec.Body.String(), `"person":"member-001","company":"Harbour House B"`) {
		t.Errorf("connected people after config change = %d %s", peopleRec.Code, peopleRec.Body.String())
	}
}

func TestAdminCompanyOverrideWinsOverConfigChange(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.Companies = map[string]string{"member-001": "Harbour House A"}
	})
	adminCookie, csrf := env.adminLogin()
	resp, body := env.doForm(http.MethodPost, "/admin/people/member-001/company", adminCookie, url.Values{
		"csrf":    {csrf},
		"company": {"Harbour House Override"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("set company status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	stored, err := loadSettings(env.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Companies["member-001"] != "Harbour House Override" {
		t.Errorf("stored overrides = %#v, want Harbour House Override", stored.Companies)
	}
	if _, exists := stored.Companies["member-002"]; exists {
		t.Errorf("settings stored a company that was not overridden: %#v", stored.Companies)
	}
	env.svc.Close()
	cfg := env.cfg
	cfg.Companies = map[string]string{"member-001": "Harbour House B"}
	restarted, err := NewService(cfg, nil)
	if err != nil {
		t.Fatalf("NewService() after override and config change = %v", err)
	}
	defer restarted.Close()
	if got := effectiveCompany(restarted, "member-001"); got != "Harbour House Override" {
		t.Errorf("override after config change = %q, want Harbour House Override", got)
	}
	peopleReq := httptest.NewRequest(http.MethodGet, "/connected/v1/people", nil)
	peopleReq.Header.Set("Authorization", "Bearer "+testConnectedToken)
	peopleRec := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(peopleRec, peopleReq)
	if peopleRec.Code != http.StatusOK ||
		!strings.Contains(peopleRec.Body.String(), `"person":"member-001","company":"Harbour House Override"`) {
		t.Errorf("connected people after override = %d %s", peopleRec.Code, peopleRec.Body.String())
	}
}

func TestLegacySettingsCompaniesLoadAsOverrides(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"building_time_zone":"UTC","companies":{"member-001":"Harbour House Stored A","member-002":"Harbour House Stored C"}}`
	if err := os.WriteFile(settingsPath(dir), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	env := newTestEnvInDir(t, dir, func(cfg *Config) {
		cfg.Companies = map[string]string{
			"member-001": "Harbour House Config A",
			"member-002": "Harbour House Config C",
		}
	})
	if got := effectiveCompany(env.svc, "member-001"); got != "Harbour House Stored A" {
		t.Errorf("legacy stored company = %q, want Harbour House Stored A", got)
	}
	if got := effectiveCompany(env.svc, "member-002"); got != "Harbour House Stored C" {
		t.Errorf("legacy stored company for member-002 = %q, want Harbour House Stored C", got)
	}
	env.svc.mu.Lock()
	_, override := env.svc.companyOverrides["member-001"]
	env.svc.mu.Unlock()
	if !override {
		t.Error("legacy stored company was not loaded as an admin override")
	}
	env.svc.Close()
	cfg := env.cfg
	cfg.Companies = map[string]string{"member-001": "Harbour House Config Changed"}
	restarted, err := NewService(cfg, nil)
	if err != nil {
		t.Fatalf("NewService() after legacy settings and config change = %v", err)
	}
	defer restarted.Close()
	if got := effectiveCompany(restarted, "member-001"); got != "Harbour House Stored A" {
		t.Errorf("legacy stored company after config change = %q, want Harbour House Stored A", got)
	}
}

func TestRemovedPersonCompanyOverrideDoesNotBlockRestart(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.People = append(cfg.People, "member-003")
		cfg.Companies = map[string]string{
			"member-001": "Harbour House A",
			"member-002": "Harbour House C",
		}
	})
	adminCookie, csrf := env.adminLogin()
	resp, _ := env.doForm(http.MethodPost, "/admin/people/member-003/company", adminCookie, url.Values{
		"csrf":    {csrf},
		"company": {"Harbour House B"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("set removed person's company status = %d, want 303", resp.StatusCode)
	}

	job, _, err := env.svc.createJob("member-003", "", "", "harbour-front",
		protocol.Options{Paper: "A4", Copies: 1}, 2, makeTestPDF(2))
	if err != nil {
		t.Fatal(err)
	}
	printed := env.svc.now()
	env.svc.mu.Lock()
	job.State, job.PrintedAt = protocol.StatePrinted, &printed
	if err := env.svc.saveJobLocked(job); err != nil {
		env.svc.mu.Unlock()
		t.Fatal(err)
	}
	env.svc.mu.Unlock()
	env.svc.Close()

	// Simulate removing the person from the deployment config while preserving
	// settings.json and the historical job file in the same data directory.
	cfg := env.cfg
	cfg.People = []string{"member-001", "member-002"}
	restarted, err := NewService(cfg, nil)
	if err != nil {
		t.Fatalf("NewService() after removing a person with a stored override = %v", err)
	}
	defer restarted.Close()
	restarted.mu.Lock()
	_, removedOverride := restarted.companyOverrides["member-003"]
	restarted.mu.Unlock()
	if removedOverride {
		t.Errorf("removed person's override is present in service map: %#v", restarted.companyOverrides)
	}
	if got := effectiveCompany(restarted, "member-003"); got != "" {
		t.Errorf("removed person's effective company = %q, want empty", got)
	}
	if got := effectiveCompany(restarted, "member-001"); got != "Harbour House A" {
		t.Errorf("member-001 company after restart = %q, want Harbour House A", got)
	}
	if got := effectiveCompany(restarted, "member-002"); got != "Harbour House C" {
		t.Errorf("member-002 company after restart = %q, want Harbour House C", got)
	}
	counts, message := restarted.pageCountsForPeriod(printed.Format("2006-01-02"), printed.Format("2006-01-02"), time.UTC)
	if message != "" || len(counts) != 1 || counts[0].Person != "member-003" ||
		len(counts[0].Split) != 1 || counts[0].Split[0].Company != "Harbour House B" {
		t.Errorf("removed person's historical count = %+v, message %q", counts, message)
	}

	peopleReq := httptest.NewRequest(http.MethodGet, "/connected/v1/people", nil)
	peopleReq.Header.Set("Authorization", "Bearer "+testConnectedToken)
	peopleRec := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(peopleRec, peopleReq)
	if peopleRec.Code != http.StatusOK || strings.Contains(peopleRec.Body.String(), "member-003") ||
		!strings.Contains(peopleRec.Body.String(), `"person":"member-001","company":"Harbour House A"`) ||
		!strings.Contains(peopleRec.Body.String(), `"person":"member-002","company":"Harbour House C"`) {
		t.Errorf("connected people includes removed person (status %d): %s", peopleRec.Code, peopleRec.Body.String())
	}
	_, adminValue, err := restarted.newAdminSession()
	if err != nil {
		t.Fatal(err)
	}
	adminReq := httptest.NewRequest(http.MethodGet, "/admin", nil)
	adminReq.AddCookie(&http.Cookie{Name: cookieAdmin, Value: adminValue})
	adminRec := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(adminRec, adminReq)
	adminPeopleSection := strings.SplitN(adminRec.Body.String(), "<h2>Printers</h2>", 2)[0]
	if adminRec.Code != http.StatusOK || strings.Contains(adminPeopleSection, "member-003") ||
		strings.Contains(adminPeopleSection, "Harbour House B") {
		t.Errorf("admin page shows removed person's stale override (status %d)", adminRec.Code)
	}

	// The stale key remains on disk until settings are next saved. Since the
	// service map omits it, a subsequent save drops it from settings.json.
	settings, err := loadSettings(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if settings.Companies["member-003"] != "Harbour House B" {
		t.Errorf("stored stale override before save = %#v", settings.Companies)
	}
	if err := restarted.saveSettingsLocked(); err != nil {
		t.Fatal(err)
	}
	settings, err = loadSettings(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := settings.Companies["member-003"]; exists {
		t.Errorf("stale override remains after next save: %#v", settings.Companies)
	}
}

func TestLegacyStoredJobCountsUnderEmptyCompany(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.Companies = map[string]string{"member-001": "Harbour House Current"}
	})
	printed := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	legacy := `{"id":"legacy-job","person":"member-001","printer":"harbour-front",` +
		`"options":{"paper":"A4","copies":1,"duplex":true},"pages":3,"total_pages":3,` +
		`"state":"printed","created_at":"2027-01-02T12:00:00Z",` +
		`"expires_at":"2027-01-03T12:00:00Z","file_id":"legacy-file","size":123,` +
		`"sha256":"legacy-hash","printed_at":"2027-01-02T12:00:00Z"}`
	if err := os.WriteFile(env.svc.jobPath("legacy-job"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	env.svc.Close()
	restarted, err := NewService(env.cfg, nil)
	if err != nil {
		t.Fatalf("NewService() with a legacy job lacking company = %v", err)
	}
	defer restarted.Close()
	job := restarted.jobs["legacy-job"]
	if job == nil || job.Company != "" {
		t.Fatalf("legacy job after reload = %+v, want empty company snapshot", job)
	}
	counts, message := restarted.pageCountsForPeriod(printed.Format("2006-01-02"), printed.Format("2006-01-02"), time.UTC)
	if message != "" || len(counts) != 1 || counts[0].Person != "member-001" ||
		counts[0].Pages != 3 || counts[0].Jobs != 1 ||
		len(counts[0].Split) != 1 || counts[0].Split[0].Company != "" {
		t.Errorf("legacy job counts = %+v, message %q", counts, message)
	}
}

func TestConfigPeopleStringAndObject(t *testing.T) {
	var cfg Config
	err := json.Unmarshal([]byte(`{"people":["member-001",{"person":"member-002","company":"Harbour House"}]}`), &cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.People) != 2 || cfg.People[0] != "member-001" || cfg.People[1] != "member-002" ||
		cfg.Companies["member-002"] != "Harbour House" {
		t.Fatalf("decoded people = %#v, companies = %#v", cfg.People, cfg.Companies)
	}
}

func TestDuplicatePersonNumberRefusedAtStart(t *testing.T) {
	cfg := testConfig(t, t.TempDir())
	cfg.People = []string{"member-001", "member-002", "member-001"}
	_, err := NewService(cfg, nil)
	if err == nil {
		t.Fatal("NewService() with a duplicate person number = nil error, want refusal")
	}
	if !strings.Contains(err.Error(), "member-001") || !strings.Contains(err.Error(), "more than once") {
		t.Errorf("duplicate person error = %q, want the duplicate number named", err.Error())
	}
}
