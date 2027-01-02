package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func (e *testEnv) jobsFor(person string) []JobRecord {
	e.svc.mu.Lock()
	defer e.svc.mu.Unlock()
	out := make([]JobRecord, 0)
	for _, j := range e.svc.jobs {
		if j.Person == person {
			out = append(out, *j)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

func TestStateMachineAndPrintAgain(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.Companies = map[string]string{"member-001": "Harbour House A"}
	})
	memberCookie := env.memberCookie("member-001", "harbour-front", "harbour-copy")

	pdf := makeTestPDF(2)
	resp, body := env.upload(memberCookie, uploadOpts{
		printer: "harbour-front", copies: "2", color: "true", duplex: "true", paper: "A4",
		pdf: pdf, filename: "report.pdf",
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("upload status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Errorf("upload Location = %q, want /", loc)
	}
	resp, body = env.do(http.MethodGet, "/", memberCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("member page after upload status = %d, want 200", resp.StatusCode)
	}
	text := string(body)
	if !strings.Contains(text, "Pages: 2") || !strings.Contains(text, "Total pages: 4") || !strings.Contains(text, "State: queued") {
		t.Errorf("member page does not show pages, total pages and queued state: %s", text)
	}
	jobs := env.jobsFor("member-001")
	if len(jobs) != 1 {
		t.Fatalf("job count = %d, want 1", len(jobs))
	}
	jobID := jobs[0].ID
	if jobs[0].Pages != 2 || jobs[0].TotalPages != 4 || jobs[0].State != protocol.StateQueued {
		t.Errorf("stored job = %+v, want 2 pages, 4 total, queued", jobs[0])
	}

	// A copy printer does not get a job for the front printer.
	resp, job, _ := env.claim(testPCCopyToken, "harbour-copy-pc", 0)
	if resp.StatusCode != http.StatusNoContent || job != nil {
		t.Errorf("claim for another printer status = %d job = %v, want 204", resp.StatusCode, job)
	}

	// The front printer claims it: queued to printing.
	resp, job, data := env.claim(testPCFrontToken, "harbour-front-pc", 0)
	if resp.StatusCode != http.StatusOK || job == nil {
		t.Fatalf("claim status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	sum := sha256.Sum256(pdf)
	if job.JobID != jobID || job.PrinterID != "harbour-front" || job.Pages != 2 || job.Copies != 2 ||
		!job.Color || !job.Duplex || job.Paper != "A4" || job.Size != int64(len(pdf)) ||
		job.SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("claimed job = %+v", job)
	}

	// A job in printing is never offered again.
	resp, second, _ := env.claim(testPCFrontToken, "harbour-front-pc", 0)
	if resp.StatusCode != http.StatusNoContent || second != nil {
		t.Errorf("second claim status = %d job = %v, want 204", resp.StatusCode, second)
	}

	resp, st, data := env.state(testPCFrontToken, jobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StatePrinting {
		t.Errorf("state after claim = %+v status %d body %s, want printing", st, resp.StatusCode, data)
	}

	// The file is downloadable only by the print PC it was offered to.
	resp, data = env.file(testPCFrontToken, jobID)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("file status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/pdf" {
		t.Errorf("file Content-Type = %q, want application/pdf", ct)
	}
	if cl := resp.Header.Get("Content-Length"); cl != strconv.Itoa(len(pdf)) {
		t.Errorf("file Content-Length = %q, want %d", cl, len(pdf))
	}
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		t.Errorf("file Content-Disposition = %q, want none", cd)
	}
	if !bytes.Equal(data, pdf) {
		t.Errorf("file bytes differ from the uploaded PDF")
	}
	resp, data = env.file(testPCCopyToken, jobID)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("file with another print PC token status = %d, want 404", resp.StatusCode)
	}
	if e := decodeAPIError(t, data); e.Error.Code != protocol.CodeNotFound {
		t.Errorf("file with another print PC token code = %q, want not_found", e.Error.Code)
	}
	resp, _, _ = env.state(testPCCopyToken, jobID)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("state with another print PC token status = %d, want 404", resp.StatusCode)
	}
	resp, _ = env.report(testPCCopyToken, jobID, protocol.Report{Result: protocol.ResultPrinted, PagesPrinted: 4})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("report with another print PC token status = %d, want 404", resp.StatusCode)
	}

	// Report printed: idempotent, file deleted, state answers printed.
	resp, data = env.report(testPCFrontToken, jobID, protocol.Report{
		Result: protocol.ResultPrinted, PagesPrinted: 4, EventPages: intPtr(4), Detail: "Printed on harbour-front.",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("report status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	var rr protocol.ReportResult
	if err := json.Unmarshal(data, &rr); err != nil {
		t.Fatalf("report body is not JSON: %v", err)
	}
	if rr.JobID != jobID || rr.Result != protocol.ResultPrinted || rr.PagesPrinted != 4 ||
		rr.EventPages == nil || *rr.EventPages != 4 || rr.Mismatch {
		t.Errorf("report result = %+v", rr)
	}
	resp, st, _ = env.state(testPCFrontToken, jobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StatePrinted {
		t.Errorf("state after printed = %+v status %d, want printed", st, resp.StatusCode)
	}
	resp, data = env.file(testPCFrontToken, jobID)
	if resp.StatusCode != http.StatusGone {
		t.Errorf("file after printed status = %d, want 410", resp.StatusCode)
	}
	if e := decodeAPIError(t, data); e.Error.Code != protocol.CodeGone {
		t.Errorf("file after printed code = %q, want gone", e.Error.Code)
	}
	if files := env.jobFiles(); len(files) != 0 {
		t.Errorf("files left on disk after printed = %d, want 0", len(files))
	}

	// A repeat report returns the stored first result and changes nothing.
	resp, data = env.report(testPCFrontToken, jobID, protocol.Report{
		Result: protocol.ResultFailed, PagesPrinted: 9, EventPages: intPtr(1), Detail: "different",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("repeat report status = %d, want 200", resp.StatusCode)
	}
	rr = protocol.ReportResult{}
	if err := json.Unmarshal(data, &rr); err != nil {
		t.Fatalf("repeat report body is not JSON: %v", err)
	}
	if rr.Result != protocol.ResultPrinted || rr.PagesPrinted != 4 || rr.EventPages == nil ||
		*rr.EventPages != 4 || rr.Mismatch {
		t.Errorf("repeat report = %+v, want the stored first result", rr)
	}
	resp, st, _ = env.state(testPCFrontToken, jobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StatePrinted {
		t.Errorf("state after repeat report = %+v, want printed", st)
	}

	// Mismatch when event_pages differs from pages_printed.
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(2)})
	mismatchJob := env.claimOK(testPCFrontToken, "harbour-front-pc")
	resp, data = env.report(testPCFrontToken, mismatchJob.JobID, protocol.Report{
		Result: protocol.ResultPrinted, PagesPrinted: 2, EventPages: intPtr(1),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mismatch report status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	rr = protocol.ReportResult{}
	if err := json.Unmarshal(data, &rr); err != nil {
		t.Fatalf("mismatch report body is not JSON: %v", err)
	}
	if !rr.Mismatch {
		t.Errorf("mismatch report = %+v, want mismatch true", rr)
	}

	// Failed for good deletes the file.
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
	failedJob := env.claimOK(testPCFrontToken, "harbour-front-pc")
	resp, data = env.report(testPCFrontToken, failedJob.JobID, protocol.Report{
		Result: protocol.ResultFailed, PagesPrinted: 0,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("failed report status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	resp, st, _ = env.state(testPCFrontToken, failedJob.JobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StateFailed {
		t.Errorf("state after failed = %+v, want failed", st)
	}
	resp, _ = env.file(testPCFrontToken, failedJob.JobID)
	if resp.StatusCode != http.StatusGone {
		t.Errorf("file after failed status = %d, want 410", resp.StatusCode)
	}
	if files := env.jobFiles(); len(files) != 0 {
		t.Errorf("files left on disk after failed = %d, want 0", len(files))
	}

	// Unknown keeps the file.
	pdfUnknown := makeTestPDF(1)
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: pdfUnknown})
	unknownJob := env.claimOK(testPCFrontToken, "harbour-front-pc")
	resp, data = env.report(testPCFrontToken, unknownJob.JobID, protocol.Report{
		Result: protocol.ResultUnknown, PagesPrinted: 1,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unknown report status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	resp, st, _ = env.state(testPCFrontToken, unknownJob.JobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StateUnknown {
		t.Errorf("state after unknown = %+v, want unknown", st)
	}
	resp, data = env.file(testPCFrontToken, unknownJob.JobID)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(data, pdfUnknown) {
		t.Errorf("file after unknown status = %d, want 200 with the kept PDF", resp.StatusCode)
	}
	if files := env.jobFiles(); len(files) != 1 {
		t.Errorf("files on disk after unknown = %d, want 1", len(files))
	}
	// A repeat report after unknown still returns the stored result.
	resp, data = env.report(testPCFrontToken, unknownJob.JobID, protocol.Report{
		Result: protocol.ResultPrinted, PagesPrinted: 1,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("repeat unknown report status = %d, want 200", resp.StatusCode)
	}
	rr = protocol.ReportResult{}
	if err := json.Unmarshal(data, &rr); err != nil {
		t.Fatalf("repeat unknown report body is not JSON: %v", err)
	}
	if rr.Result != protocol.ResultUnknown {
		t.Errorf("repeat unknown report result = %q, want unknown", rr.Result)
	}
	resp, st, _ = env.state(testPCFrontToken, unknownJob.JobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StateUnknown {
		t.Errorf("state after repeat unknown = %+v, want unknown", st)
	}

	// The member page shows the exact unknown message and print-again button.
	resp, body = env.do(http.MethodGet, "/", memberCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("member page status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(body), "We are not sure this printed. Please look at the printer.") {
		t.Errorf("member page does not show the unknown message")
	}
	if !strings.Contains(string(body), "/jobs/"+unknownJob.JobID+"/again") {
		t.Errorf("member page does not offer print again for the unknown job")
	}

	// Print again makes a new job id and leaves the old job unknown.
	adminCookie, csrf := env.adminLogin()
	resp, body = env.doForm(http.MethodPost, "/admin/people/member-001/company", adminCookie, url.Values{
		"csrf":    {csrf},
		"company": {"Harbour House B"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("change company status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.doForm(http.MethodPost, "/jobs/"+unknownJob.JobID+"/again", memberCookie, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("print again status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Errorf("print again Location = %q, want /", loc)
	}
	allJobs := env.jobsFor("member-001")
	if len(allJobs) != 5 {
		t.Fatalf("job count after print again = %d, want 5", len(allJobs))
	}
	var newJob *JobRecord
	for i := range allJobs {
		if allJobs[i].ID != unknownJob.JobID && allJobs[i].State == protocol.StateQueued && allJobs[i].Printer == "harbour-front" && allJobs[i].Person == "member-001" {
			// pick the newest queued job
			if newJob == nil || allJobs[i].CreatedAt.After(newJob.CreatedAt) || (allJobs[i].CreatedAt.Equal(newJob.CreatedAt) && allJobs[i].ID > newJob.ID) {
				newJob = &allJobs[i]
			}
		}
	}
	if newJob == nil {
		t.Fatal("print again did not make a new queued job")
	}
	if newJob.ID == unknownJob.JobID {
		t.Errorf("print again reused the old job id")
	}
	if newJob.Company != "Harbour House B" {
		t.Errorf("print again company = %q, want current company Harbour House B", newJob.Company)
	}
	if newJob.Pages != unknownJob.Pages || newJob.Options.Paper != unknownJob.Paper ||
		newJob.Options.Copies != unknownJob.Copies || newJob.Options.Color != unknownJob.Color ||
		newJob.Options.Duplex != unknownJob.Duplex ||
		newJob.TotalPages != unknownJob.Pages*unknownJob.Copies {
		t.Errorf("print again job = %+v, want the same file and options", newJob)
	}
	oldJob := env.jobsFor("member-001")
	foundOld := false
	for _, j := range oldJob {
		if j.ID == unknownJob.JobID {
			foundOld = true
			if j.Company != "Harbour House A" {
				t.Errorf("original job company = %q, want snapshot Harbour House A", j.Company)
			}
			if j.State != protocol.StateUnknown {
				t.Errorf("old job state = %q after print again, want unknown", j.State)
			}
		}
	}
	if !foundOld {
		t.Fatal("old unknown job disappeared after print again")
	}

	// The new job can be claimed and its file downloaded; the old stays unknown.
	claimedAgain := env.claimOK(testPCFrontToken, "harbour-front-pc")
	if claimedAgain.JobID != newJob.ID {
		t.Errorf("claimed again job = %q, want new job %q", claimedAgain.JobID, newJob.ID)
	}
	resp, data = env.file(testPCFrontToken, newJob.ID)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(data, pdfUnknown) {
		t.Errorf("new job file status = %d, want 200 with the same PDF", resp.StatusCode)
	}

	// Print again is refused for jobs not in unknown, other members, and without a session.
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
	queuedJob := env.jobsFor("member-001")
	queuedID := queuedJob[len(queuedJob)-1].ID
	resp, _ = env.doForm(http.MethodPost, "/jobs/"+queuedID+"/again", memberCookie, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("print again on queued job status = %d, want 409", resp.StatusCode)
	}
	resp, _ = env.doForm(http.MethodPost, "/jobs/"+jobID+"/again", memberCookie, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("print again on printed job status = %d, want 409", resp.StatusCode)
	}
	otherCookie := env.memberCookie("member-002", "harbour-front")
	resp, _ = env.doForm(http.MethodPost, "/jobs/"+unknownJob.JobID+"/again", otherCookie, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("print again on another member's job status = %d, want 404", resp.StatusCode)
	}
	resp, _ = env.doForm(http.MethodPost, "/jobs/"+unknownJob.JobID+"/again", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("print again without session status = %d, want 401", resp.StatusCode)
	}

	// Report on a job that is queued (never offered) is 404; bad reports are 400.
	resp, _ = env.report(testPCFrontToken, queuedID, protocol.Report{Result: protocol.ResultPrinted, PagesPrinted: 1})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("report on queued job status = %d, want 404", resp.StatusCode)
	}
	resp, data = env.report(testPCFrontToken, queuedID, protocol.Report{Result: "done", PagesPrinted: 1})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("report with bad result status = %d, want 400", resp.StatusCode)
	}
	if e := decodeAPIError(t, data); e.Error.Code != protocol.CodeBadRequest {
		t.Errorf("report with bad result code = %q, want bad_request", e.Error.Code)
	}
}

func TestClaimValidationAndHeartbeat(t *testing.T) {
	env := newTestEnv(t, nil)

	resp, _, data := env.claim(testPCFrontToken, "another-pc", 0)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("claim with wrong print_pc status = %d, want 403", resp.StatusCode)
	}
	if e := decodeAPIError(t, data); e.Error.Code != protocol.CodeForbidden {
		t.Errorf("claim with wrong print_pc code = %q, want forbidden", e.Error.Code)
	}
	for _, wait := range []int{-1, 31} {
		resp, _, data = env.claim(testPCFrontToken, "harbour-front-pc", wait)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("claim wait=%d status = %d, want 400", wait, resp.StatusCode)
		}
		if e := decodeAPIError(t, data); e.Error.Code != protocol.CodeBadRequest {
			t.Errorf("claim wait=%d code = %q, want bad_request", wait, e.Error.Code)
		}
	}
	resp, _, data = env.claim(testPCFrontToken, "harbour-front-pc", 0)
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("empty claim status = %d, want 204", resp.StatusCode)
	}

	body, _ := json.Marshal(protocol.HeartbeatRequest{PrintPC: "harbour-front-pc", Version: "1.0.0"})
	resp, data = env.do(http.MethodPost, "/print-pc/v1/heartbeat", "", map[string]string{"Authorization": "Bearer " + testPCFrontToken}, bytes.NewReader(body), "application/json")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	var hb protocol.Heartbeat
	if err := json.Unmarshal(data, &hb); err != nil {
		t.Fatalf("heartbeat body is not JSON: %v", err)
	}
	if hb.PrintPC != "harbour-front-pc" || !hb.OK {
		t.Errorf("heartbeat = %+v", hb)
	}
	body, _ = json.Marshal(protocol.HeartbeatRequest{PrintPC: "other-pc", Version: "1.0.0"})
	resp, data = env.do(http.MethodPost, "/print-pc/v1/heartbeat", "", map[string]string{"Authorization": "Bearer " + testPCFrontToken}, bytes.NewReader(body), "application/json")
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("heartbeat wrong print_pc status = %d, want 403", resp.StatusCode)
	}
	if e := decodeAPIError(t, data); e.Error.Code != protocol.CodeForbidden {
		t.Errorf("heartbeat wrong print_pc code = %q, want forbidden", e.Error.Code)
	}
	resp, data = env.do(http.MethodPost, "/print-pc/v1/heartbeat", "", map[string]string{"Authorization": "Bearer " + testPCFrontToken}, strings.NewReader("not json"), "application/json")
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("heartbeat bad JSON status = %d, want 400", resp.StatusCode)
	}

	// Wrong method on a known print PC path.
	resp, data = env.do(http.MethodGet, "/print-pc/v1/claim", "", map[string]string{"Authorization": "Bearer " + testPCFrontToken}, nil, "")
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET claim status = %d, want 405", resp.StatusCode)
	}
	if e := decodeAPIError(t, data); e.Error.Code != protocol.CodeMethodNotAllowed {
		t.Errorf("GET claim code = %q, want method_not_allowed", e.Error.Code)
	}
	resp, data = env.do(http.MethodGet, "/print-pc/v1/jobs/job-x/state", "", map[string]string{"Authorization": "Bearer " + testPCFrontToken}, nil, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown job state status = %d, want 404", resp.StatusCode)
	}
	if e := decodeAPIError(t, data); e.Error.Code != protocol.CodeNotFound {
		t.Errorf("unknown job state code = %q, want not_found", e.Error.Code)
	}
}

func TestPrintPCAuthFailures(t *testing.T) {
	env := newTestEnv(t, nil)
	endpoints := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/print-pc/v1/claim", `{"print_pc":"harbour-front-pc","wait_seconds":0}`},
		{http.MethodGet, "/print-pc/v1/jobs/job-x/file", ""},
		{http.MethodGet, "/print-pc/v1/jobs/job-x/state", ""},
		{http.MethodPost, "/print-pc/v1/jobs/job-x/report", `{"result":"printed","pages_printed":1}`},
		{http.MethodPost, "/print-pc/v1/heartbeat", `{"print_pc":"harbour-front-pc","version":"1.0.0"}`},
	}
	auths := []map[string]string{
		nil,
		{"Authorization": "Bearer wrong-token"},
		{"Authorization": "Bearer "},
		{"Authorization": "Basic abc"},
		{"Authorization": testPCFrontToken},
	}
	for _, ep := range endpoints {
		for i, hdr := range auths {
			var reader io.Reader
			if ep.body != "" {
				reader = strings.NewReader(ep.body)
			}
			resp, data := env.do(ep.method, ep.path, "", hdr, reader, "application/json")
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s %s auth case %d status = %d, want 401", ep.method, ep.path, i, resp.StatusCode)
			}
			if e := decodeAPIError(t, data); e.Error.Code != protocol.CodeUnauthorized {
				t.Errorf("%s %s auth case %d code = %q, want unauthorized", ep.method, ep.path, i, e.Error.Code)
			}
		}
	}

	// Connected system auth: no token and wrong token get 401.
	for _, path := range []string{"/connected/v1/people", "/connected/v1/printers", "/connected/v1/page-counts?from=2027-01-01&to=2027-01-31"} {
		for _, hdr := range []map[string]string{nil, {"Authorization": "Bearer wrong-token"}} {
			resp, data := env.do(http.MethodGet, path, "", hdr, nil, "")
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("GET %s status = %d, want 401", path, resp.StatusCode)
			}
			if e := decodeAPIError(t, data); e.Error.Code != protocol.CodeUnauthorized {
				t.Errorf("GET %s code = %q, want unauthorized", path, e.Error.Code)
			}
		}
	}
}

func TestUploadValidationAndCounting(t *testing.T) {
	env := newTestEnv(t, nil)
	memberCookie := env.memberCookie("member-001", "harbour-front", "harbour-copy", "harbour-legacy")

	// Pages counted at upload, total pages = pages x copies shown before printing.
	resp, body := env.upload(memberCookie, uploadOpts{
		printer: "harbour-front", copies: "4", color: "true", duplex: "true", paper: "A3",
		pdf: makeTestPDF(3), filename: "any-name.pdf",
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("upload status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.do(http.MethodGet, "/", memberCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("member page after upload status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(body), "Pages: 3") || !strings.Contains(string(body), "Total pages: 12") {
		t.Errorf("member page does not show pages 3 and total pages 12")
	}
	jobs := env.jobsFor("member-001")
	if len(jobs) != 1 || jobs[0].Pages != 3 || jobs[0].TotalPages != 12 || jobs[0].State != protocol.StateQueued {
		t.Errorf("stored job = %+v, want pages 3 total 12 queued", jobs)
	}

	countBefore := len(env.jobsFor("member-001"))

	// Locked PDF refused in plain words, no job made.
	resp, body = env.upload(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeLockedTestPDF()})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("locked PDF status = %d, want 422 (body %s)", resp.StatusCode, body)
	}
	if !strings.Contains(strings.ToLower(string(body)), "locked") {
		t.Errorf("locked PDF body = %q, want plain words about a lock", body)
	}

	// Unreadable PDF refused in plain words, no job made.
	resp, body = env.upload(memberCookie, uploadOpts{printer: "harbour-front", pdf: []byte("not a pdf at all")})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("unreadable PDF status = %d, want 422 (body %s)", resp.StatusCode, body)
	}
	if !strings.Contains(strings.ToLower(string(body)), "cannot be read") {
		t.Errorf("unreadable PDF body = %q, want plain words", body)
	}

	// A printer with pdf_direct false is refused in plain words.
	resp, body = env.upload(memberCookie, uploadOpts{printer: "harbour-legacy", pdf: makeTestPDF(1)})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("pdf_direct false status = %d, want 422 (body %s)", resp.StatusCode, body)
	}
	if !strings.Contains(strings.ToLower(string(body)), "does not take pdf") {
		t.Errorf("pdf_direct false body = %q, want plain words", body)
	}

	if got := len(env.jobsFor("member-001")); got != countBefore {
		t.Errorf("refused uploads made jobs: count = %d, want %d", got, countBefore)
	}

	// A printer not in the session's allowed printers is refused.
	restricted := env.memberCookie("member-001", "harbour-front")
	resp, body = env.upload(restricted, uploadOpts{printer: "harbour-copy", pdf: makeTestPDF(1)})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("printer not allowed status = %d, want 422 (body %s)", resp.StatusCode, body)
	}

	// Bad field values get 400.
	badFields := []uploadOpts{
		{printer: "harbour-front", copies: "0", pdf: makeTestPDF(1)},
		{printer: "harbour-front", copies: "100", pdf: makeTestPDF(1)},
		{printer: "harbour-front", copies: "many", pdf: makeTestPDF(1)},
		{printer: "harbour-front", color: "yes", pdf: makeTestPDF(1)},
		{printer: "harbour-front", duplex: "maybe", pdf: makeTestPDF(1)},
		{printer: "harbour-front", paper: "Letter", pdf: makeTestPDF(1)},
	}
	for _, o := range badFields {
		resp, body = env.upload(memberCookie, o)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("upload with bad fields %+v status = %d, want 400 (body %s)", o, resp.StatusCode, body)
		}
	}

	// Options the printer cannot do are refused with 422.
	unsupported := []uploadOpts{
		{printer: "harbour-copy", color: "true", pdf: makeTestPDF(1)},
		{printer: "harbour-copy", duplex: "true", pdf: makeTestPDF(1)},
		{printer: "harbour-copy", paper: "A3", pdf: makeTestPDF(1)},
	}
	for _, o := range unsupported {
		resp, body = env.upload(memberCookie, o)
		if resp.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("upload with unsupported options %+v status = %d, want 422 (body %s)", o, resp.StatusCode, body)
		}
	}

	// Missing file field gets 400.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("printer", "harbour-front")
	_ = mw.WriteField("copies", "1")
	_ = mw.WriteField("color", "false")
	_ = mw.WriteField("duplex", "false")
	_ = mw.WriteField("paper", "A4")
	_ = mw.Close()
	resp, body = env.do(http.MethodPost, "/jobs", memberCookie, nil, &buf, mw.FormDataContentType())
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("upload without file status = %d, want 400 (body %s)", resp.StatusCode, body)
	}

	// Missing printer field gets 400.
	buf = bytes.Buffer{}
	mw = multipart.NewWriter(&buf)
	_ = mw.WriteField("copies", "1")
	_ = mw.WriteField("color", "false")
	_ = mw.WriteField("duplex", "false")
	_ = mw.WriteField("paper", "A4")
	fw, err := mw.CreateFormFile("file", "document.pdf")
	if err != nil {
		t.Fatalf("CreateFormFile() error = %v", err)
	}
	if _, err := fw.Write(makeTestPDF(1)); err != nil {
		t.Fatalf("write form file error = %v", err)
	}
	_ = mw.Close()
	resp, body = env.do(http.MethodPost, "/jobs", memberCookie, nil, &buf, mw.FormDataContentType())
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("upload without printer status = %d, want 400 (body %s)", resp.StatusCode, body)
	}

	// Upload without a session gets 401.
	resp, _ = env.upload("", uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("upload without session status = %d, want 401", resp.StatusCode)
	}

	// A PDF over the size limit gets 413.
	env.svc.maxPDFSize = 10
	resp, body = env.upload(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize upload status = %d, want 413 (body %s)", resp.StatusCode, body)
	}
}

func TestNewServicePublicURLValidation(t *testing.T) {
	refused := []struct {
		name      string
		publicURL string
		want      string
	}{
		{"path", "https://h.example/prints", "path"},
		{"path with trailing slash", "https://h.example/prints/", "path"},
		{"http scheme", "http://h.example", "https"},
		{"missing host", "https://", "host"},
		{"query", "https://h.example?x=1", "scheme and host"},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t, t.TempDir())
			cfg.PublicURL = tc.publicURL
			svc, err := NewService(cfg, log.New(io.Discard, "", 0))
			if err == nil {
				svc.Close()
				t.Fatalf("NewService accepted public_url %q", tc.publicURL)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("NewService public_url %q error = %q, want it to mention %q", tc.publicURL, err.Error(), tc.want)
			}
		})
	}
	for _, publicURL := range []string{"https://h.example", "https://h.example/", "https://h.example:8443/"} {
		t.Run("accept "+publicURL, func(t *testing.T) {
			cfg := testConfig(t, t.TempDir())
			cfg.PublicURL = publicURL
			svc, err := NewService(cfg, log.New(io.Discard, "", 0))
			if err != nil {
				t.Fatalf("NewService public_url %q error = %v", publicURL, err)
			}
			svc.Close()
			if got := strings.TrimRight(publicURL, "/"); svc.publicURL != got {
				t.Errorf("service publicURL = %q, want %q", svc.publicURL, got)
			}
		})
	}
}

func TestRealTLSAndServerValidation(t *testing.T) {
	if _, err := newHTTPServer(Config{Listen: "127.0.0.1:0"}, http.NotFoundHandler()); err == nil {
		t.Error("newHTTPServer without cert/key = nil error, want error")
	}
	if _, err := newHTTPServer(Config{Listen: "", Cert: "c", Key: "k"}, http.NotFoundHandler()); err == nil {
		t.Error("newHTTPServer without listen = nil error, want error")
	}

	env := newTestEnv(t, nil)
	// The trusted test client works over TLS.
	resp, _ := env.do(http.MethodGet, "/link", "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("trusted TLS GET /link status = %d, want 200", resp.StatusCode)
	}

	// A client that does not trust the test certificate fails: checking is on.
	untrusted := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}}
	defer untrusted.CloseIdleConnections()
	if _, err := untrusted.Get(env.baseURL + "/link"); err == nil {
		t.Error("HTTPS client without the test certificate succeeded, want certificate check failure")
	}

	// Plain HTTP on the TLS port does not serve the service.
	plainClient := &http.Client{Timeout: 5 * time.Second}
	plainResp, err := plainClient.Get("http://" + env.ln.Addr().String() + "/link")
	if err == nil {
		defer plainResp.Body.Close()
		if plainResp.StatusCode == http.StatusOK {
			t.Error("plain HTTP request got 200, want no plain HTTP service")
		}
	}
}

func TestLogsHaveNoSecretsOrFileNames(t *testing.T) {
	env := newTestEnv(t, nil)
	memberCookie := env.memberCookie("member-001", "harbour-front")

	marker := "PRIVATE-PDF-CONTENT-MARKER-12345"
	filename := "private-document-name.pdf"
	pdf := append(makeTestPDF(1), []byte("% "+marker+"\n")...)
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: pdf, filename: filename})
	job := env.claimOK(testPCFrontToken, "harbour-front-pc")
	resp, data := env.file(testPCFrontToken, job.JobID)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("file status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	resp, data = env.report(testPCFrontToken, job.JobID, protocol.Report{
		Result: protocol.ResultPrinted, PagesPrinted: 1, EventPages: intPtr(1), Detail: "Printed on harbour-front.",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("report status = %d, want 200 (body %s)", resp.StatusCode, data)
	}

	// Admin sign-in and link creation also must not log the password or token.
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.doForm(http.MethodPost, "/admin/people/member-001/links", adminCookie, url.Values{
		"csrf": {adminCSRF}, "printers": {"harbour-front"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create link status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	linkToken := extractLinkToken(t, body)
	passJTI, _ := randomHex(16)
	pass := signTestPass(t, "member-002", []string{"harbour-front"}, time.Now().Add(5*time.Minute).Unix(), passJTI)
	resp, body = env.enter(pass)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("enter status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	cookieValue := ""
	if c := findSetCookie(resp, cookieMember); c != nil {
		cookieValue = c.Value
	}

	logs := env.logs.String()
	if logs == "" {
		t.Error("the service logged nothing; the log capture test needs some log output")
	}
	secrets := []string{
		testPCFrontToken, testPCCopyToken, testConnectedToken, testPassSecret,
		testAdminPassword, pass, linkToken, cookieValue, filename, marker,
		protocol.HashToken(testPCFrontToken), protocol.HashToken(testAdminPassword),
	}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(logs, secret) {
			t.Errorf("logs contain a secret or private file detail: %q", secret)
		}
	}

	// Stored job records do not hold the uploaded file name or content.
	jobDir := filepath.Join(env.dir, "jobs")
	entries, err := os.ReadDir(jobDir)
	if err != nil {
		t.Fatalf("ReadDir(jobs) error = %v", err)
	}
	for _, entry := range entries {
		record, err := os.ReadFile(filepath.Join(jobDir, entry.Name()))
		if err != nil {
			t.Fatalf("read job record error = %v", err)
		}
		if strings.Contains(string(record), filename) {
			t.Errorf("job record contains the uploaded file name")
		}
		if strings.Contains(string(record), marker) {
			t.Errorf("job record contains file content")
		}
	}
	for _, name := range env.jobFiles() {
		if strings.Contains(name, filename) {
			t.Errorf("stored file name contains the uploaded file name")
		}
	}
}
