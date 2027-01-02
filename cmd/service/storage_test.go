package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func TestExpirySweepsJobsAndDeletesFiles(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.SessionLifetime = "72h"
	})
	memberCookie := env.memberCookie("member-001", "harbour-front")
	base := env.svc.now()

	// A queued job that runs out of time becomes expired and its file is deleted.
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
	jobs := env.jobsFor("member-001")
	queuedID := jobs[len(jobs)-1].ID
	if files := env.jobFiles(); len(files) != 1 {
		t.Fatalf("files on disk after upload = %d, want 1", len(files))
	}
	env.svc.now = func() time.Time { return base.Add(25 * time.Hour) }
	env.svc.Sweep()
	if files := env.jobFiles(); len(files) != 0 {
		t.Errorf("files on disk after expiry sweep = %d, want 0", len(files))
	}
	resp, _, _ := env.claim(testPCFrontToken, "harbour-front-pc", 0)
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("claim after expiry status = %d, want 204", resp.StatusCode)
	}
	for _, j := range env.jobsFor("member-001") {
		if j.ID == queuedID && j.State != protocol.StateExpired {
			t.Errorf("queued job state after sweep = %q, want expired", j.State)
		}
	}

	// An unknown job that runs out of time becomes expired and its file is deleted.
	env.svc.now = func() time.Time { return base }
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
	unknownJob := env.claimOK(testPCFrontToken, "harbour-front-pc")
	resp, data := env.report(testPCFrontToken, unknownJob.JobID, protocol.Report{
		Result: protocol.ResultUnknown, PagesPrinted: 1,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unknown report status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	env.svc.now = func() time.Time { return base.Add(25 * time.Hour) }
	env.svc.Sweep()
	resp, st, _ := env.state(testPCFrontToken, unknownJob.JobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StateExpired {
		t.Errorf("state after expiry = %+v status %d, want expired", st, resp.StatusCode)
	}
	resp, _ = env.file(testPCFrontToken, unknownJob.JobID)
	if resp.StatusCode != http.StatusGone {
		t.Errorf("file after expiry status = %d, want 410", resp.StatusCode)
	}
	if files := env.jobFiles(); len(files) != 0 {
		t.Errorf("files on disk after unknown job expiry = %d, want 0", len(files))
	}

	// A later first report from the same print PC is accepted from expired,
	// so printed pages always count.
	env.svc.now = func() time.Time { return base }
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
	unreported := env.claimOK(testPCFrontToken, "harbour-front-pc")
	env.svc.now = func() time.Time { return base.Add(25 * time.Hour) }
	env.svc.Sweep()
	resp, data = env.report(testPCFrontToken, unreported.JobID, protocol.Report{
		Result: protocol.ResultPrinted, PagesPrinted: 1, EventPages: intPtr(1),
	})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("report on expired job status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	resp, st, _ = env.state(testPCFrontToken, unreported.JobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StatePrinted {
		t.Errorf("state after report on expired job = %+v status %d, want printed", st, resp.StatusCode)
	}
	if files := env.jobFiles(); len(files) != 0 {
		t.Errorf("files on disk after expired report = %d, want 0", len(files))
	}
}

func TestPrintAgainAfterFileExpired(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.SessionLifetime = "72h"
	})
	memberCookie := env.memberCookie("member-001", "harbour-front")
	base := env.svc.now()
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
	unknownJob := env.claimOK(testPCFrontToken, "harbour-front-pc")
	resp, data := env.report(testPCFrontToken, unknownJob.JobID, protocol.Report{
		Result: protocol.ResultUnknown, PagesPrinted: 1,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unknown report status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	env.svc.now = func() time.Time { return base.Add(25 * time.Hour) }
	resp, data = env.doForm(http.MethodPost, "/jobs/"+unknownJob.JobID+"/again", memberCookie, nil)
	if resp.StatusCode != http.StatusGone {
		t.Errorf("print again on expired file status = %d, want 410 (body %s)", resp.StatusCode, data)
	}
	resp, st, _ := env.state(testPCFrontToken, unknownJob.JobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StateExpired {
		t.Errorf("state after print again on expired file = %+v status %d, want expired", st, resp.StatusCode)
	}
	if files := env.jobFiles(); len(files) != 0 {
		t.Errorf("files on disk after expired print again = %d, want 0", len(files))
	}
}

func TestSweeperOnStart(t *testing.T) {
	dir := t.TempDir()
	env1 := newTestEnvInDir(t, dir, func(cfg *Config) {
		cfg.Retention = "30ms"
	})
	memberCookie := env1.memberCookie("member-001", "harbour-front")
	env1.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
	if files := env1.jobFiles(); len(files) != 1 {
		t.Fatalf("files on disk after upload = %d, want 1", len(files))
	}
	time.Sleep(60 * time.Millisecond)

	env2 := newTestEnvInDir(t, dir, nil)
	jobs := env2.jobsFor("member-001")
	if len(jobs) != 1 {
		t.Fatalf("jobs loaded after restart = %d, want 1", len(jobs))
	}
	if jobs[0].State != protocol.StateExpired {
		t.Errorf("job state after start sweep = %q, want expired", jobs[0].State)
	}
	if files := env2.jobFiles(); len(files) != 0 {
		t.Errorf("files on disk after start sweep = %d, want 0", len(files))
	}
}

func TestSweeperTimer(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.Retention = "1s"
		cfg.SweepInterval = "50ms"
	})
	env.svc.StartSweeper()
	memberCookie := env.memberCookie("member-001", "harbour-front")
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
	job := env.claimOK(testPCFrontToken, "harbour-front-pc")

	deadline := time.Now().Add(4 * time.Second)
	for {
		resp, st, _ := env.state(testPCFrontToken, job.JobID)
		if resp.StatusCode == http.StatusOK && st.State == protocol.StateExpired {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the sweeper timer did not expire the job in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if files := env.jobFiles(); len(files) != 0 {
		t.Errorf("files on disk after timer sweep = %d, want 0", len(files))
	}
}

func TestPageCountsPerPerson(t *testing.T) {
	env := newTestEnv(t, nil)
	base := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return base }
	member1 := env.memberCookieAt("member-001", base, "harbour-front")
	member2 := env.memberCookieAt("member-002", base, "harbour-front")

	printJob := func(cookie string, pages, copies int, result string) string {
		t.Helper()
		env.uploadOK(cookie, uploadOpts{printer: "harbour-front", copies: strconv.Itoa(copies), pdf: makeTestPDF(pages)})
		job := env.claimOK(testPCFrontToken, "harbour-front-pc")
		rep := protocol.Report{Result: result, PagesPrinted: pages * copies}
		if result == protocol.ResultPrinted {
			rep.EventPages = intPtr(pages * copies)
		}
		resp, data := env.report(testPCFrontToken, job.JobID, rep)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("report %s status = %d, want 200 (body %s)", result, resp.StatusCode, data)
		}
		return job.JobID
	}

	// member-001: 2 pages x 2 copies printed, 1 page x 1 printed, plus failed and unknown.
	printJob(member1, 2, 2, protocol.ResultPrinted)
	printJob(member1, 1, 1, protocol.ResultPrinted)
	printJob(member1, 4, 1, protocol.ResultFailed)
	printJob(member1, 5, 1, protocol.ResultUnknown)
	// member-002: 3 pages x 1 printed.
	printJob(member2, 3, 1, protocol.ResultPrinted)
	// A queued job that never printed.
	env.uploadOK(member1, uploadOpts{printer: "harbour-front", copies: "1", pdf: makeTestPDF(6)})

	auth := map[string]string{"Authorization": "Bearer " + testConnectedToken}
	resp, data := env.do(http.MethodGet, "/connected/v1/page-counts?from=2027-01-01&to=2027-01-31", "", auth, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page-counts status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	var answer pageCountsAnswer
	if err := json.Unmarshal(data, &answer); err != nil {
		t.Fatalf("page-counts body is not JSON: %v", err)
	}
	counts := answer.People
	if answer.TimeZone != "UTC" {
		t.Errorf("page-counts time_zone = %q, want UTC", answer.TimeZone)
	}
	if len(counts) != 2 {
		t.Fatalf("page-counts = %+v, want 2 people", counts)
	}
	if counts[0].Person != "member-001" || counts[0].Pages != 5 || counts[0].Jobs != 2 {
		t.Errorf("member-001 counts = %+v, want 5 pages 2 jobs", counts[0])
	}
	if counts[1].Person != "member-002" || counts[1].Pages != 3 || counts[1].Jobs != 1 {
		t.Errorf("member-002 counts = %+v, want 3 pages 1 job", counts[1])
	}

	// A period with no printed jobs is an empty people array, not null, and
	// still carries the zone.
	resp, data = env.do(http.MethodGet, "/connected/v1/page-counts?from=2027-01-16&to=2027-01-31", "", auth, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("empty page-counts status = %d, want 200", resp.StatusCode)
	}
	var emptyAnswer pageCountsAnswer
	if err := json.Unmarshal(data, &emptyAnswer); err != nil {
		t.Fatalf("empty page-counts body is not JSON: %v", err)
	}
	if emptyAnswer.TimeZone != "UTC" || emptyAnswer.People == nil || len(emptyAnswer.People) != 0 {
		t.Errorf("empty page-counts = %+v, want time_zone UTC and an empty people array", emptyAnswer)
	}

	// A job belongs to the date it reached printed.
	february := time.Date(2027, 2, 1, 9, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return february }
	member1Feb := env.memberCookieAt("member-001", february, "harbour-front")
	printJob(member1Feb, 1, 2, protocol.ResultPrinted)
	resp, data = env.do(http.MethodGet, "/connected/v1/page-counts?from=2027-01-01&to=2027-01-31", "", auth, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("January page-counts status = %d, want 200", resp.StatusCode)
	}
	answer = pageCountsAnswer{}
	if err := json.Unmarshal(data, &answer); err != nil {
		t.Fatalf("January page-counts body is not JSON: %v", err)
	}
	counts = answer.People
	if len(counts) != 2 || counts[0].Pages != 5 || counts[0].Jobs != 2 {
		t.Errorf("January counts after February job = %+v, want unchanged 5 pages 2 jobs", counts)
	}
	resp, data = env.do(http.MethodGet, "/connected/v1/page-counts?from=2027-02-01&to=2027-02-28", "", auth, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("February page-counts status = %d, want 200", resp.StatusCode)
	}
	answer = pageCountsAnswer{}
	if err := json.Unmarshal(data, &answer); err != nil {
		t.Fatalf("February page-counts body is not JSON: %v", err)
	}
	counts = answer.People
	if len(counts) != 1 || counts[0].Person != "member-001" || counts[0].Pages != 2 || counts[0].Jobs != 1 {
		t.Errorf("February counts = %+v, want member-001 2 pages 1 job", counts)
	}

	// Bad date queries.
	badQueries := []string{
		"/connected/v1/page-counts",
		"/connected/v1/page-counts?from=2027-01-01",
		"/connected/v1/page-counts?to=2027-01-31",
		"/connected/v1/page-counts?from=not-a-date&to=2027-01-31",
		"/connected/v1/page-counts?from=2027-01-01&to=2027-13-40",
		"/connected/v1/page-counts?from=2027-02-01&to=2027-01-01",
	}
	for _, path := range badQueries {
		resp, data = env.do(http.MethodGet, path, "", auth, nil, "")
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400", path, resp.StatusCode)
		}
		if e := decodeAPIError(t, data); e.Error.Code != protocol.CodeBadRequest {
			t.Errorf("GET %s code = %q, want bad_request", path, e.Error.Code)
		}
	}
}

func TestConnectedPeopleAndPrinters(t *testing.T) {
	env := newTestEnv(t, nil)
	auth := map[string]string{"Authorization": "Bearer " + testConnectedToken}

	resp, data := env.do(http.MethodGet, "/connected/v1/people", "", auth, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("people status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	var people []protocol.Person
	if err := json.Unmarshal(data, &people); err != nil {
		t.Fatalf("people body is not JSON: %v", err)
	}
	if len(people) != 2 || people[0].Person != "member-001" || people[1].Person != "member-002" {
		t.Errorf("people = %+v, want member-001 and member-002", people)
	}

	resp, data = env.do(http.MethodGet, "/connected/v1/printers", "", auth, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("printers status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	var printers []protocol.Printer
	if err := json.Unmarshal(data, &printers); err != nil {
		t.Fatalf("printers body is not JSON: %v", err)
	}
	if len(printers) != 3 {
		t.Fatalf("printers count = %d, want 3", len(printers))
	}
	front := printers[0]
	if front.ID != "harbour-front" || front.Name != "Front office" || len(front.Paper) != 2 ||
		!front.Color || !front.Duplex || !front.PDFDirect {
		t.Errorf("harbour-front = %+v", front)
	}
	legacy := printers[2]
	if legacy.ID != "harbour-legacy" || legacy.PDFDirect {
		t.Errorf("harbour-legacy = %+v, want pdf_direct false", legacy)
	}

	// Wrong method and unknown path.
	resp, data = env.do(http.MethodPost, "/connected/v1/people", "", auth, nil, "")
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST people status = %d, want 405", resp.StatusCode)
	}
	if e := decodeAPIError(t, data); e.Error.Code != protocol.CodeMethodNotAllowed {
		t.Errorf("POST people code = %q, want method_not_allowed", e.Error.Code)
	}
	resp, data = env.do(http.MethodGet, "/connected/v1/nope", "", auth, nil, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown connected path status = %d, want 404", resp.StatusCode)
	}
	if e := decodeAPIError(t, data); e.Error.Code != protocol.CodeNotFound {
		t.Errorf("unknown connected path code = %q, want not_found", e.Error.Code)
	}

	// Empty people list answers [].
	emptyEnv := newTestEnv(t, func(cfg *Config) {
		cfg.People = nil
	})
	resp, data = emptyEnv.do(http.MethodGet, "/connected/v1/people", "", auth, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("empty people status = %d, want 200", resp.StatusCode)
	}
	if strings.TrimSpace(string(data)) != "[]" {
		t.Errorf("empty people body = %q, want []", data)
	}
}
