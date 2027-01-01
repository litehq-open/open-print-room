package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func newPrintServiceTestServer(t *testing.T, fault string) (*printService, *httptest.Server) {
	t.Helper()
	svc, err := newPrintService(testToken, fault)
	if err != nil {
		t.Fatalf("newPrintService(%q) error = %v", fault, err)
	}
	srv := httptest.NewServer(svc.handler())
	t.Cleanup(srv.Close)
	return svc, srv
}

func enqueueHTTP(t *testing.T, client *http.Client, baseURL string, payload map[string]any) (*http.Response, []byte) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	return request(t, client, http.MethodPost, baseURL+"/pretend/v1/jobs", "", "application/json", data)
}

func enqueueOK(t *testing.T, client *http.Client, baseURL string, pdf []byte, pages, copies int) protocol.Job {
	t.Helper()
	payload := map[string]any{
		"printer_id": printPCPrinter,
		"pages":      pages,
		"copies":     copies,
		"color":      true,
		"duplex":     false,
		"paper":      protocol.PaperA4,
	}
	if pdf != nil {
		payload["pdf_base64"] = base64.StdEncoding.EncodeToString(pdf)
	}
	resp, body := enqueueHTTP(t, client, baseURL, payload)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("enqueue status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	var job protocol.Job
	if err := json.Unmarshal(body, &job); err != nil {
		t.Fatalf("enqueue body is not JSON: %v", err)
	}
	return job
}

func claimHTTP(t *testing.T, client *http.Client, baseURL string, wait int) (*http.Response, *protocol.Job) {
	t.Helper()
	body, err := json.Marshal(protocol.ClaimRequest{PrintPC: printPCID, WaitSeconds: wait})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	resp, data := request(t, client, http.MethodPost, baseURL+"/print-pc/v1/claim", testToken, "application/json", body)
	if resp.StatusCode == http.StatusNoContent {
		return resp, nil
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("claim status = %d, want 200 or 204 (body %s)", resp.StatusCode, data)
	}
	var job protocol.Job
	if err := json.Unmarshal(data, &job); err != nil {
		t.Fatalf("claim body is not JSON: %v", err)
	}
	return resp, &job
}

func claimOK(t *testing.T, client *http.Client, baseURL string) protocol.Job {
	t.Helper()
	resp, job := claimHTTP(t, client, baseURL, 0)
	if resp.StatusCode != http.StatusOK || job == nil {
		t.Fatalf("claim status = %d, want 200 with a job", resp.StatusCode)
	}
	return *job
}

func reportHTTP(t *testing.T, client *http.Client, baseURL, jobID string, rep protocol.Report) (*http.Response, []byte) {
	t.Helper()
	body, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	return request(t, client, http.MethodPost, baseURL+"/print-pc/v1/jobs/"+jobID+"/report", testToken, "application/json", body)
}

func stateHTTP(t *testing.T, client *http.Client, baseURL, jobID string) (*http.Response, protocol.JobState, []byte) {
	t.Helper()
	resp, data := request(t, client, http.MethodGet, baseURL+"/print-pc/v1/jobs/"+jobID+"/state", testToken, "", nil)
	var st protocol.JobState
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(data, &st); err != nil {
			t.Fatalf("state body is not JSON: %v", err)
		}
	}
	return resp, st, data
}

func fileHTTP(t *testing.T, client *http.Client, baseURL, jobID string) (*http.Response, []byte) {
	t.Helper()
	return request(t, client, http.MethodGet, baseURL+"/print-pc/v1/jobs/"+jobID+"/file", testToken, "", nil)
}

func intPtr(n int) *int {
	return &n
}

func TestNewPrintServiceValidation(t *testing.T) {
	if _, err := newPrintService("", ""); err == nil {
		t.Error("newPrintService(empty token) = nil error, want error")
	}
	if _, err := newPrintService(testToken, "bogus"); err == nil {
		t.Error("newPrintService(unknown fault) = nil error, want error")
	}
	for _, fault := range []string{"", "drop-report", "duplicate-offer", "500-once", "slow-download", "state-unknown"} {
		if _, err := newPrintService(testToken, fault); err != nil {
			t.Errorf("newPrintService(%q) error = %v", fault, err)
		}
	}
}

func TestPrintServiceAuth(t *testing.T) {
	_, srv := newPrintServiceTestServer(t, "")
	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/print-pc/v1/claim", `{"print_pc":"harbour-front-pc","wait_seconds":0}`},
		{http.MethodGet, "/print-pc/v1/jobs/job-x/file", ""},
		{http.MethodGet, "/print-pc/v1/jobs/job-x/state", ""},
		{http.MethodPost, "/print-pc/v1/jobs/job-x/report", `{"result":"printed","pages_printed":1}`},
		{http.MethodPost, "/print-pc/v1/heartbeat", `{"print_pc":"harbour-front-pc","version":"test"}`},
	}
	for _, tc := range cases {
		var body []byte
		if tc.body != "" {
			body = []byte(tc.body)
		}
		for _, token := range []string{"", "wrong-token"} {
			resp, data := request(t, http.DefaultClient, tc.method, srv.URL+tc.path, token, "application/json", body)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s %s token=%q status = %d, want 401", tc.method, tc.path, token, resp.StatusCode)
			}
			if e := decodeError(t, data); e.Error.Code != protocol.CodeUnauthorized {
				t.Errorf("%s %s token=%q error code = %q, want unauthorized", tc.method, tc.path, token, e.Error.Code)
			}
		}
	}
}

func TestPrintServiceHeartbeat(t *testing.T) {
	_, srv := newPrintServiceTestServer(t, "")
	body, err := json.Marshal(protocol.HeartbeatRequest{PrintPC: printPCID, Version: "1.0.0"})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	resp, data := request(t, http.DefaultClient, http.MethodPost, srv.URL+"/print-pc/v1/heartbeat", testToken, "application/json", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	var hb protocol.Heartbeat
	if err := json.Unmarshal(data, &hb); err != nil {
		t.Fatalf("heartbeat body is not JSON: %v", err)
	}
	if hb.PrintPC != printPCID || !hb.OK {
		t.Errorf("heartbeat = %+v, want print_pc %q ok true", hb, printPCID)
	}

	body, err = json.Marshal(protocol.HeartbeatRequest{PrintPC: "other-pc", Version: "1.0.0"})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	resp, data = request(t, http.DefaultClient, http.MethodPost, srv.URL+"/print-pc/v1/heartbeat", testToken, "application/json", body)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("heartbeat wrong print_pc status = %d, want 403", resp.StatusCode)
	}
	if e := decodeError(t, data); e.Error.Code != protocol.CodeForbidden {
		t.Errorf("heartbeat wrong print_pc code = %q, want forbidden", e.Error.Code)
	}

	resp, data = request(t, http.DefaultClient, http.MethodPost, srv.URL+"/print-pc/v1/heartbeat", testToken, "application/json", []byte("not json"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("heartbeat bad JSON status = %d, want 400", resp.StatusCode)
	}
	if e := decodeError(t, data); e.Error.Code != protocol.CodeBadRequest {
		t.Errorf("heartbeat bad JSON code = %q, want bad_request", e.Error.Code)
	}
}

func TestPrintServiceClaimFileState(t *testing.T) {
	_, srv := newPrintServiceTestServer(t, "")

	// Empty queue gives 204.
	resp, job := claimHTTP(t, http.DefaultClient, srv.URL, 0)
	if resp.StatusCode != http.StatusNoContent || job != nil {
		t.Fatalf("empty claim status = %d job = %v, want 204 and no job", resp.StatusCode, job)
	}

	pdf := makePDF(2)
	enq := enqueueOK(t, http.DefaultClient, srv.URL, pdf, 2, 3)
	if !strings.HasPrefix(enq.JobID, "job-") {
		t.Errorf("job id = %q, want job- prefix", enq.JobID)
	}
	if enq.PrinterID != printPCPrinter || enq.Pages != 2 || enq.Copies != 3 ||
		!enq.Color || enq.Duplex || enq.Paper != protocol.PaperA4 {
		t.Errorf("enqueued job = %+v", enq)
	}
	sum := sha256.Sum256(pdf)
	if enq.SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("sha256 = %q, want %q", enq.SHA256, hex.EncodeToString(sum[:]))
	}
	if enq.Size != int64(len(pdf)) {
		t.Errorf("size = %d, want %d", enq.Size, len(pdf))
	}

	got := claimOK(t, http.DefaultClient, srv.URL)
	if got.JobID != enq.JobID || got.PrinterID != enq.PrinterID || got.Pages != enq.Pages ||
		got.Copies != enq.Copies || got.Color != enq.Color || got.Duplex != enq.Duplex ||
		got.Paper != enq.Paper || got.Size != enq.Size || got.SHA256 != enq.SHA256 {
		t.Errorf("claimed job = %+v, want %+v", got, enq)
	}

	// A job in printing is never offered again.
	resp, second := claimHTTP(t, http.DefaultClient, srv.URL, 0)
	if resp.StatusCode != http.StatusNoContent || second != nil {
		t.Errorf("second claim status = %d job = %v, want 204 and no job", resp.StatusCode, second)
	}

	resp, st, data := stateHTTP(t, http.DefaultClient, srv.URL, enq.JobID)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("state status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	if st.JobID != enq.JobID || st.State != protocol.StatePrinting {
		t.Errorf("state = %+v, want job %q printing", st, enq.JobID)
	}

	resp, data = fileHTTP(t, http.DefaultClient, srv.URL, enq.JobID)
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
		t.Errorf("file has Content-Disposition %q, want none", cd)
	}
	if !bytes.Equal(data, pdf) {
		t.Errorf("file bytes differ from the uploaded PDF")
	}

	// Unknown job.
	resp, data = fileHTTP(t, http.DefaultClient, srv.URL, "job-unknown")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown file status = %d, want 404", resp.StatusCode)
	}
	if e := decodeError(t, data); e.Error.Code != protocol.CodeNotFound {
		t.Errorf("unknown file code = %q, want not_found", e.Error.Code)
	}
	resp, _, data = stateHTTP(t, http.DefaultClient, srv.URL, "job-unknown")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown state status = %d, want 404", resp.StatusCode)
	}
	if e := decodeError(t, data); e.Error.Code != protocol.CodeNotFound {
		t.Errorf("unknown state code = %q, want not_found", e.Error.Code)
	}

	// Queued but not offered: file 409, state 404, report 404.
	queued := enqueueOK(t, http.DefaultClient, srv.URL, makePDF(1), 1, 1)
	resp, data = fileHTTP(t, http.DefaultClient, srv.URL, queued.JobID)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("queued file status = %d, want 409", resp.StatusCode)
	}
	if e := decodeError(t, data); e.Error.Code != protocol.CodeConflict {
		t.Errorf("queued file code = %q, want conflict", e.Error.Code)
	}
	resp, _, _ = stateHTTP(t, http.DefaultClient, srv.URL, queued.JobID)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("queued state status = %d, want 404", resp.StatusCode)
	}
	resp, _ = reportHTTP(t, http.DefaultClient, srv.URL, queued.JobID, protocol.Report{Result: protocol.ResultPrinted, PagesPrinted: 1})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("queued report status = %d, want 404", resp.StatusCode)
	}

	// Claim validation.
	body, err := json.Marshal(protocol.ClaimRequest{PrintPC: "other-pc", WaitSeconds: 0})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	resp, data = request(t, http.DefaultClient, http.MethodPost, srv.URL+"/print-pc/v1/claim", testToken, "application/json", body)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("claim wrong print_pc status = %d, want 403", resp.StatusCode)
	}
	if e := decodeError(t, data); e.Error.Code != protocol.CodeForbidden {
		t.Errorf("claim wrong print_pc code = %q, want forbidden", e.Error.Code)
	}
	for _, wait := range []int{-1, 31} {
		body, err = json.Marshal(protocol.ClaimRequest{PrintPC: printPCID, WaitSeconds: wait})
		if err != nil {
			t.Fatalf("json.Marshal() error = %v", err)
		}
		resp, data = request(t, http.DefaultClient, http.MethodPost, srv.URL+"/print-pc/v1/claim", testToken, "application/json", body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("claim wait=%d status = %d, want 400", wait, resp.StatusCode)
		}
		if e := decodeError(t, data); e.Error.Code != protocol.CodeBadRequest {
			t.Errorf("claim wait=%d code = %q, want bad_request", wait, e.Error.Code)
		}
	}
}

func TestPrintServiceLongPoll(t *testing.T) {
	svc, srv := newPrintServiceTestServer(t, "")
	pdf := makePDF(1)
	enqueued := make(chan struct{})
	go func() {
		defer close(enqueued)
		time.Sleep(30 * time.Millisecond)
		if _, err := svc.enqueue(printPCPrinter, 1, protocol.Options{Paper: protocol.PaperA4, Copies: 1}, pdf); err != nil {
			t.Errorf("enqueue() error = %v", err)
		}
	}()
	start := time.Now()
	resp, job := claimHTTP(t, http.DefaultClient, srv.URL, 2)
	<-enqueued
	if resp.StatusCode != http.StatusOK || job == nil {
		t.Fatalf("long-poll claim status = %d, want 200 with a job", resp.StatusCode)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("long-poll claim took %v, want under 5s", elapsed)
	}
}

func TestPrintServiceReport(t *testing.T) {
	svc, srv := newPrintServiceTestServer(t, "")

	// printed with matching event_pages.
	pdf := makePDF(2)
	j1 := enqueueOK(t, http.DefaultClient, srv.URL, pdf, 2, 2)
	claimed := claimOK(t, http.DefaultClient, srv.URL)
	if claimed.JobID != j1.JobID {
		t.Fatalf("claimed job = %q, want %q", claimed.JobID, j1.JobID)
	}
	resp, body := reportHTTP(t, http.DefaultClient, srv.URL, j1.JobID, protocol.Report{
		Result:       protocol.ResultPrinted,
		PagesPrinted: 4,
		EventPages:   intPtr(4),
		Detail:       "Printed on harbour-front.",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("report status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	var rr protocol.ReportResult
	if err := json.Unmarshal(body, &rr); err != nil {
		t.Fatalf("report body is not JSON: %v", err)
	}
	if rr.JobID != j1.JobID || rr.Result != protocol.ResultPrinted || rr.PagesPrinted != 4 ||
		rr.EventPages == nil || *rr.EventPages != 4 || rr.Mismatch {
		t.Errorf("report result = %+v", rr)
	}
	resp, st, _ := stateHTTP(t, http.DefaultClient, srv.URL, j1.JobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StatePrinted {
		t.Errorf("state after printed = %+v status %d, want printed", st, resp.StatusCode)
	}
	resp, data := fileHTTP(t, http.DefaultClient, srv.URL, j1.JobID)
	if resp.StatusCode != http.StatusGone {
		t.Errorf("file after printed status = %d, want 410", resp.StatusCode)
	}
	if e := decodeError(t, data); e.Error.Code != protocol.CodeGone {
		t.Errorf("file after printed code = %q, want gone", e.Error.Code)
	}

	// A repeat report returns the stored first result and changes nothing.
	resp, body = reportHTTP(t, http.DefaultClient, srv.URL, j1.JobID, protocol.Report{
		Result:       protocol.ResultFailed,
		PagesPrinted: 9,
		EventPages:   nil,
		Detail:       "different",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("repeat report status = %d, want 200", resp.StatusCode)
	}
	rr = protocol.ReportResult{}
	if err := json.Unmarshal(body, &rr); err != nil {
		t.Fatalf("repeat report body is not JSON: %v", err)
	}
	if rr.Result != protocol.ResultPrinted || rr.PagesPrinted != 4 || rr.EventPages == nil ||
		*rr.EventPages != 4 || rr.Mismatch {
		t.Errorf("repeat report result = %+v, want stored first result", rr)
	}
	resp, st, _ = stateHTTP(t, http.DefaultClient, srv.URL, j1.JobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StatePrinted {
		t.Errorf("state after repeat = %+v, want printed", st)
	}

	// Mismatch when event_pages differs from pages_printed.
	j2 := enqueueOK(t, http.DefaultClient, srv.URL, makePDF(2), 2, 1)
	claimOK(t, http.DefaultClient, srv.URL)
	resp, body = reportHTTP(t, http.DefaultClient, srv.URL, j2.JobID, protocol.Report{
		Result:       protocol.ResultPrinted,
		PagesPrinted: 4,
		EventPages:   intPtr(3),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mismatch report status = %d, want 200", resp.StatusCode)
	}
	rr = protocol.ReportResult{}
	if err := json.Unmarshal(body, &rr); err != nil {
		t.Fatalf("mismatch report body is not JSON: %v", err)
	}
	if !rr.Mismatch {
		t.Errorf("mismatch report = %+v, want mismatch true", rr)
	}

	// Null event_pages is not a mismatch.
	j3 := enqueueOK(t, http.DefaultClient, srv.URL, makePDF(1), 1, 1)
	claimOK(t, http.DefaultClient, srv.URL)
	resp, body = reportHTTP(t, http.DefaultClient, srv.URL, j3.JobID, protocol.Report{
		Result:       protocol.ResultPrinted,
		PagesPrinted: 2,
		EventPages:   nil,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("null event_pages report status = %d, want 200", resp.StatusCode)
	}
	rr = protocol.ReportResult{}
	if err := json.Unmarshal(body, &rr); err != nil {
		t.Fatalf("null event_pages report body is not JSON: %v", err)
	}
	if rr.EventPages != nil || rr.Mismatch {
		t.Errorf("null event_pages report = %+v, want null and no mismatch", rr)
	}
	if !strings.Contains(string(body), `"event_pages":null`) {
		t.Errorf("null event_pages report body = %s, want event_pages null", body)
	}

	// failed deletes the file.
	j4 := enqueueOK(t, http.DefaultClient, srv.URL, makePDF(1), 1, 1)
	claimOK(t, http.DefaultClient, srv.URL)
	resp, body = reportHTTP(t, http.DefaultClient, srv.URL, j4.JobID, protocol.Report{
		Result:       protocol.ResultFailed,
		PagesPrinted: 0,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("failed report status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	resp, st, _ = stateHTTP(t, http.DefaultClient, srv.URL, j4.JobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StateFailed {
		t.Errorf("state after failed = %+v, want failed", st)
	}
	resp, _ = fileHTTP(t, http.DefaultClient, srv.URL, j4.JobID)
	if resp.StatusCode != http.StatusGone {
		t.Errorf("file after failed status = %d, want 410", resp.StatusCode)
	}

	// unknown keeps the file; a repeat report still returns unknown.
	pdf5 := makePDF(2)
	j5 := enqueueOK(t, http.DefaultClient, srv.URL, pdf5, 2, 1)
	claimOK(t, http.DefaultClient, srv.URL)
	resp, body = reportHTTP(t, http.DefaultClient, srv.URL, j5.JobID, protocol.Report{
		Result:       protocol.ResultUnknown,
		PagesPrinted: 2,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unknown report status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	resp, st, _ = stateHTTP(t, http.DefaultClient, srv.URL, j5.JobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StateUnknown {
		t.Errorf("state after unknown = %+v, want unknown", st)
	}
	resp, data = fileHTTP(t, http.DefaultClient, srv.URL, j5.JobID)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(data, pdf5) {
		t.Errorf("file after unknown status = %d, want 200 with the kept PDF", resp.StatusCode)
	}
	resp, body = reportHTTP(t, http.DefaultClient, srv.URL, j5.JobID, protocol.Report{
		Result:       protocol.ResultPrinted,
		PagesPrinted: 2,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("repeat unknown report status = %d, want 200", resp.StatusCode)
	}
	rr = protocol.ReportResult{}
	if err := json.Unmarshal(body, &rr); err != nil {
		t.Fatalf("repeat unknown report body is not JSON: %v", err)
	}
	if rr.Result != protocol.ResultUnknown {
		t.Errorf("repeat unknown report result = %q, want unknown", rr.Result)
	}
	resp, st, _ = stateHTTP(t, http.DefaultClient, srv.URL, j5.JobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StateUnknown {
		t.Errorf("state after repeat unknown = %+v, want unknown", st)
	}

	// Invalid reports.
	j6 := enqueueOK(t, http.DefaultClient, srv.URL, makePDF(1), 1, 1)
	claimOK(t, http.DefaultClient, srv.URL)
	resp, body = reportHTTP(t, http.DefaultClient, srv.URL, j6.JobID, protocol.Report{Result: "done", PagesPrinted: 1})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("bad result status = %d, want 400", resp.StatusCode)
	}
	if e := decodeError(t, body); e.Error.Code != protocol.CodeBadRequest {
		t.Errorf("bad result code = %q, want bad_request", e.Error.Code)
	}
	resp, _ = reportHTTP(t, http.DefaultClient, srv.URL, j6.JobID, protocol.Report{Result: protocol.ResultPrinted, PagesPrinted: -1})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("negative pages_printed status = %d, want 400", resp.StatusCode)
	}

	// Expired job cannot be reported; file is gone.
	j7 := enqueueOK(t, http.DefaultClient, srv.URL, makePDF(1), 1, 1)
	claimOK(t, http.DefaultClient, srv.URL)
	svc.expireJob(j7.JobID)
	resp, body = reportHTTP(t, http.DefaultClient, srv.URL, j7.JobID, protocol.Report{
		Result:       protocol.ResultPrinted,
		PagesPrinted: 1,
	})
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("expired report status = %d, want 409", resp.StatusCode)
	}
	if e := decodeError(t, body); e.Error.Code != protocol.CodeConflict {
		t.Errorf("expired report code = %q, want conflict", e.Error.Code)
	}
	resp, st, _ = stateHTTP(t, http.DefaultClient, srv.URL, j7.JobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StateExpired {
		t.Errorf("state after expire = %+v, want expired", st)
	}
	resp, _ = fileHTTP(t, http.DefaultClient, srv.URL, j7.JobID)
	if resp.StatusCode != http.StatusGone {
		t.Errorf("file after expire status = %d, want 410", resp.StatusCode)
	}
}

func TestPrintServiceFaultDropReport(t *testing.T) {
	_, srv := newPrintServiceTestServer(t, "drop-report")
	j := enqueueOK(t, http.DefaultClient, srv.URL, makePDF(1), 1, 1)
	claimOK(t, http.DefaultClient, srv.URL)

	body, err := json.Marshal(protocol.Report{Result: protocol.ResultPrinted, PagesPrinted: 1})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/print-pc/v1/jobs/"+j.JobID+"/report", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request error = %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		if resp != nil {
			resp.Body.Close()
		}
		t.Fatal("report with drop-report succeeded, want the connection closed")
	}
	if resp != nil {
		resp.Body.Close()
	}

	// The report was received before the connection closed.
	resp2, st, data := stateHTTP(t, http.DefaultClient, srv.URL, j.JobID)
	if resp2.StatusCode != http.StatusOK || st.State != protocol.StatePrinted {
		t.Errorf("state after dropped report = %+v status %d body %s, want printed", st, resp2.StatusCode, data)
	}
	resp3, _ := fileHTTP(t, http.DefaultClient, srv.URL, j.JobID)
	if resp3.StatusCode != http.StatusGone {
		t.Errorf("file after dropped report status = %d, want 410", resp3.StatusCode)
	}
}

func TestPrintServiceFaultDuplicateOffer(t *testing.T) {
	_, srv := newPrintServiceTestServer(t, "duplicate-offer")
	j := enqueueOK(t, http.DefaultClient, srv.URL, makePDF(1), 1, 1)
	first := claimOK(t, http.DefaultClient, srv.URL)
	second := claimOK(t, http.DefaultClient, srv.URL)
	if first.JobID != j.JobID || second.JobID != first.JobID {
		t.Errorf("duplicate offer jobs = %q and %q, want both %q", first.JobID, second.JobID, j.JobID)
	}
	resp, third := claimHTTP(t, http.DefaultClient, srv.URL, 0)
	if resp.StatusCode != http.StatusNoContent || third != nil {
		t.Errorf("third claim status = %d job = %v, want 204 and no job", resp.StatusCode, third)
	}
}

func TestPrintServiceFault500Once(t *testing.T) {
	_, srv := newPrintServiceTestServer(t, "500-once")
	j := enqueueOK(t, http.DefaultClient, srv.URL, makePDF(1), 1, 1)
	body, err := json.Marshal(protocol.ClaimRequest{PrintPC: printPCID, WaitSeconds: 0})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	resp, data := request(t, http.DefaultClient, http.MethodPost, srv.URL+"/print-pc/v1/claim", testToken, "application/json", body)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("first claim status = %d, want 500", resp.StatusCode)
	}
	if e := decodeError(t, data); e.Error.Code != protocol.CodeInternalError {
		t.Errorf("first claim code = %q, want internal_error", e.Error.Code)
	}
	got := claimOK(t, http.DefaultClient, srv.URL)
	if got.JobID != j.JobID {
		t.Errorf("second claim job = %q, want %q", got.JobID, j.JobID)
	}
	resp, second := claimHTTP(t, http.DefaultClient, srv.URL, 0)
	if resp.StatusCode != http.StatusNoContent || second != nil {
		t.Errorf("third claim status = %d job = %v, want 204 and no job", resp.StatusCode, second)
	}
}

func TestPrintServiceFaultSlowDownload(t *testing.T) {
	svc, srv := newPrintServiceTestServer(t, "slow-download")
	svc.mu.Lock()
	svc.slowDelay = 80 * time.Millisecond
	svc.mu.Unlock()
	pdf := makePDF(1)
	j := enqueueOK(t, http.DefaultClient, srv.URL, pdf, 1, 1)
	claimOK(t, http.DefaultClient, srv.URL)
	start := time.Now()
	resp, data := fileHTTP(t, http.DefaultClient, srv.URL, j.JobID)
	elapsed := time.Since(start)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("slow file status = %d, want 200", resp.StatusCode)
	}
	if !bytes.Equal(data, pdf) {
		t.Errorf("slow file bytes differ from the uploaded PDF")
	}
	if elapsed < 50*time.Millisecond {
		t.Errorf("slow-download returned in %v, want at least 50ms", elapsed)
	}
}

func TestPrintServiceFaultStateUnknown(t *testing.T) {
	_, srv := newPrintServiceTestServer(t, "state-unknown")
	j := enqueueOK(t, http.DefaultClient, srv.URL, makePDF(1), 1, 1)
	claimOK(t, http.DefaultClient, srv.URL)
	resp, st, data := stateHTTP(t, http.DefaultClient, srv.URL, j.JobID)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("state status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	if st.State != protocol.StateUnknown {
		t.Errorf("state with state-unknown fault = %q, want unknown", st.State)
	}
}

func TestPrintServiceEnqueue(t *testing.T) {
	_, srv := newPrintServiceTestServer(t, "")

	// No PDF supplied: the service makes one with the given page count.
	resp, body := enqueueHTTP(t, http.DefaultClient, srv.URL, map[string]any{"pages": 3})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("enqueue generated PDF status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	var job protocol.Job
	if err := json.Unmarshal(body, &job); err != nil {
		t.Fatalf("enqueue body is not JSON: %v", err)
	}
	if job.Pages != 3 || job.Copies != 1 || job.Paper != protocol.PaperA4 {
		t.Errorf("enqueued job = %+v, want pages 3 copies 1 paper A4", job)
	}
	claimed := claimOK(t, http.DefaultClient, srv.URL)
	if claimed.JobID != job.JobID || claimed.Pages != 3 {
		t.Errorf("claimed job = %+v, want job %q pages 3", claimed, job.JobID)
	}
	resp, pdfData := fileHTTP(t, http.DefaultClient, srv.URL, job.JobID)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("generated file status = %d, want 200", resp.StatusCode)
	}
	if !bytes.HasPrefix(pdfData, []byte("%PDF-")) {
		t.Errorf("generated PDF does not start with %%PDF-")
	}
	n, err := protocol.CountPages(pdfData)
	if err != nil || n != 3 {
		t.Errorf("CountPages(generated PDF) = (%d, %v), want 3", n, err)
	}

	// Pages counted from a supplied PDF when pages is omitted.
	pdf2 := makePDF(2)
	resp, body = enqueueHTTP(t, http.DefaultClient, srv.URL, map[string]any{
		"pdf_base64": base64.StdEncoding.EncodeToString(pdf2),
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("enqueue supplied PDF status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	var job2 protocol.Job
	if err := json.Unmarshal(body, &job2); err != nil {
		t.Fatalf("enqueue body is not JSON: %v", err)
	}
	if job2.Pages != 2 {
		t.Errorf("supplied PDF pages = %d, want 2", job2.Pages)
	}

	bad := []map[string]any{
		{"pages": 1, "copies": 100},
		{"pages": 1, "paper": "Letter"},
		{"pages": 0},
		{"pages": 1, "pdf_base64": "!!!not-base64!!!"},
	}
	for _, p := range bad {
		resp, body := enqueueHTTP(t, http.DefaultClient, srv.URL, p)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("enqueue %v status = %d, want 400", p, resp.StatusCode)
		}
		if e := decodeError(t, body); e.Error.Code != protocol.CodeBadRequest {
			t.Errorf("enqueue %v code = %q, want bad_request", p, e.Error.Code)
		}
	}

	resp, body = enqueueHTTP(t, http.DefaultClient, srv.URL, map[string]any{
		"pdf_base64": base64.StdEncoding.EncodeToString([]byte("not a pdf")),
	})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("enqueue unreadable PDF status = %d, want 422", resp.StatusCode)
	}
	if e := decodeError(t, body); e.Error.Code != protocol.CodeUnprocessable {
		t.Errorf("enqueue unreadable PDF code = %q, want unprocessable", e.Error.Code)
	}
}

func TestPrintServiceMethodNotAllowedAndUnknown(t *testing.T) {
	_, srv := newPrintServiceTestServer(t, "")
	resp, data := request(t, http.DefaultClient, http.MethodGet, srv.URL+"/print-pc/v1/claim", testToken, "", nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET claim status = %d, want 405", resp.StatusCode)
	}
	if e := decodeError(t, data); e.Error.Code != protocol.CodeMethodNotAllowed {
		t.Errorf("GET claim code = %q, want method_not_allowed", e.Error.Code)
	}
	resp, data = request(t, http.DefaultClient, http.MethodGet, srv.URL+"/pretend/v1/jobs", "", "", nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET enqueue status = %d, want 405", resp.StatusCode)
	}
	if e := decodeError(t, data); e.Error.Code != protocol.CodeMethodNotAllowed {
		t.Errorf("GET enqueue code = %q, want method_not_allowed", e.Error.Code)
	}
	resp, data = request(t, http.DefaultClient, http.MethodGet, srv.URL+"/print-pc/v1/nope", testToken, "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown print-pc path status = %d, want 404", resp.StatusCode)
	}
	if e := decodeError(t, data); e.Error.Code != protocol.CodeNotFound {
		t.Errorf("unknown print-pc path code = %q, want not_found", e.Error.Code)
	}
	resp, data = request(t, http.DefaultClient, http.MethodGet, srv.URL+"/print-pc/v1/jobs/job-x/nope", testToken, "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown job action status = %d, want 404", resp.StatusCode)
	}
	if e := decodeError(t, data); e.Error.Code != protocol.CodeNotFound {
		t.Errorf("unknown job action code = %q, want not_found", e.Error.Code)
	}
}

func TestNewServerValidation(t *testing.T) {
	if _, err := newServer(config{mode: "print-service", token: testToken}); err == nil {
		t.Error("newServer(print-service without cert) = nil error, want error")
	}
	if _, err := newServer(config{mode: "connected", token: testToken, secret: testSecret}); err != nil {
		t.Errorf("newServer(connected) error = %v", err)
	}
	if _, err := newServer(config{mode: "connected", token: testToken, secret: ""}); err == nil {
		t.Error("newServer(connected without secret) = nil error, want error")
	}
	if _, err := newServer(config{mode: "nope", token: testToken}); err == nil {
		t.Error("newServer(unknown mode) = nil error, want error")
	}
	if _, err := newServer(config{mode: "print-service", token: testToken, fault: "bogus", cert: "c", key: "k"}); err == nil {
		t.Error("newServer(unknown fault) = nil error, want error")
	}
	if _, err := newServer(config{mode: "connected", token: testToken, secret: testSecret, cert: "only-cert"}); err == nil {
		t.Error("newServer(cert without key) = nil error, want error")
	}
}

func writeTestCert(t *testing.T) (certPath, keyPath string, pool *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey() error = %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "pretend-system test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate() error = %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey() error = %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	dir := t.TempDir()
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	pool = x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certPEM) {
		t.Fatal("failed to add test certificate to pool")
	}
	return certPath, keyPath, pool
}

func TestPrintServiceHTTPS(t *testing.T) {
	certPath, keyPath, pool := writeTestCert(t)
	cfg := config{
		mode:  "print-service",
		addr:  "127.0.0.1:0",
		token: testToken,
		cert:  certPath,
		key:   keyPath,
	}
	srv, err := newServer(cfg)
	if err != nil {
		t.Fatalf("newServer() error = %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	go func() {
		_ = srv.ServeTLS(ln, "", "")
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	baseURL := "https://" + ln.Addr().String()

	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}}
	defer client.CloseIdleConnections()
	body, err := json.Marshal(protocol.HeartbeatRequest{PrintPC: printPCID, Version: "test"})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	resp, data := request(t, client, http.MethodPost, baseURL+"/print-pc/v1/heartbeat", testToken, "application/json", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTPS heartbeat status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	var hb protocol.Heartbeat
	if err := json.Unmarshal(data, &hb); err != nil {
		t.Fatalf("heartbeat body is not JSON: %v", err)
	}
	if hb.PrintPC != printPCID || !hb.OK {
		t.Errorf("HTTPS heartbeat = %+v", hb)
	}

	// A client that does not trust the certificate must fail: checking is on.
	untrusted := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
	}}
	defer untrusted.CloseIdleConnections()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/print-pc/v1/heartbeat", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request error = %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err = untrusted.Do(req)
	if err == nil {
		if resp != nil {
			resp.Body.Close()
		}
		t.Fatal("HTTPS client without the test CA succeeded, want certificate check failure")
	}
	if resp != nil {
		resp.Body.Close()
	}
}
