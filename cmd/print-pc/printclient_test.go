package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const clientTestToken = "harbour-test-token-9f2a"

type recordingTransport struct {
	status int
	body   string
	header http.Header
	reqs   []*http.Request
	bodies [][]byte
}

func (rt *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
	}
	rt.reqs = append(rt.reqs, req)
	rt.bodies = append(rt.bodies, body)
	status := rt.status
	if status == 0 {
		status = http.StatusOK
	}
	header := rt.header
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(rt.body)),
		Request:    req,
	}, nil
}

func newRecordingClient(t *testing.T, rt *recordingTransport) *Client {
	t.Helper()
	client, err := NewClient(Config{
		ServiceURL: "https://prints.harbour-house.example",
		PrintPCID:  "harbour-front-pc",
		Token:      clientTestToken,
	})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	client.http.Transport = rt
	return client
}

func TestClientDownloadFile(t *testing.T) {
	rt := &recordingTransport{status: http.StatusOK, body: "PDF-BYTES"}
	client := newRecordingClient(t, rt)
	defer client.Close()

	var dst bytes.Buffer
	if err := client.DownloadFile(context.Background(), "job-4f2a", &dst); err != nil {
		t.Fatalf("DownloadFile() error = %v", err)
	}
	if dst.String() != "PDF-BYTES" {
		t.Errorf("downloaded bytes = %q, want PDF-BYTES", dst.String())
	}
	if len(rt.reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(rt.reqs))
	}
	req := rt.reqs[0]
	if req.Method != http.MethodGet {
		t.Errorf("method = %q, want GET", req.Method)
	}
	if req.URL.Path != "/print-pc/v1/jobs/job-4f2a/file" {
		t.Errorf("path = %q, want the job file path", req.URL.Path)
	}
	if req.Header.Get("Authorization") != "Bearer "+clientTestToken {
		t.Errorf("Authorization header = %q, want the bearer token", req.Header.Get("Authorization"))
	}
	if req.Header.Get("Accept") != "application/pdf" {
		t.Errorf("Accept header = %q, want application/pdf", req.Header.Get("Accept"))
	}
}

func TestClientDownloadFileErrorHasNoToken(t *testing.T) {
	rt := &recordingTransport{
		status: http.StatusNotFound,
		body:   `{"error":{"code":"not_found","message":"Unknown job."}}`,
	}
	client := newRecordingClient(t, rt)
	defer client.Close()

	var dst bytes.Buffer
	err := client.DownloadFile(context.Background(), "job-4f2a", &dst)
	if err == nil {
		t.Fatal("DownloadFile() error = nil, want an error")
	}
	if !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "not_found") {
		t.Errorf("error = %q, want status 404 and code not_found", err)
	}
	if strings.Contains(err.Error(), clientTestToken) {
		t.Errorf("error contains the bearer token: %q", err)
	}
	if dst.Len() != 0 {
		t.Errorf("wrote %d bytes on a failed download, want 0", dst.Len())
	}
}

func TestClientJobState(t *testing.T) {
	rt := &recordingTransport{
		status: http.StatusOK,
		body:   `{"job_id":"job-4f2a","state":"printed"}`,
	}
	client := newRecordingClient(t, rt)
	defer client.Close()

	state, err := client.JobState(context.Background(), "job-4f2a")
	if err != nil {
		t.Fatalf("JobState() error = %v", err)
	}
	if state != protocol.StatePrinted {
		t.Errorf("state = %q, want printed", state)
	}
	if len(rt.reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(rt.reqs))
	}
	req := rt.reqs[0]
	if req.Method != http.MethodGet {
		t.Errorf("method = %q, want GET", req.Method)
	}
	if req.URL.Path != "/print-pc/v1/jobs/job-4f2a/state" {
		t.Errorf("path = %q, want the job state path", req.URL.Path)
	}
	if req.Header.Get("Authorization") != "Bearer "+clientTestToken {
		t.Errorf("Authorization header = %q, want the bearer token", req.Header.Get("Authorization"))
	}
}

func TestClientJobStateErrorHasNoToken(t *testing.T) {
	rt := &recordingTransport{
		status: http.StatusNotFound,
		body:   `{"error":{"code":"not_found","message":"Unknown job."}}`,
	}
	client := newRecordingClient(t, rt)
	defer client.Close()

	_, err := client.JobState(context.Background(), "job-4f2a")
	if err == nil {
		t.Fatal("JobState() error = nil, want an error")
	}
	if !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "not_found") {
		t.Errorf("error = %q, want status 404 and code not_found", err)
	}
	if strings.Contains(err.Error(), clientTestToken) {
		t.Errorf("error contains the bearer token: %q", err)
	}
}

func TestClientReport(t *testing.T) {
	rt := &recordingTransport{
		status: http.StatusOK,
		body:   `{"job_id":"job-4f2a","result":"printed","pages_printed":4,"event_pages":4,"mismatch":false}`,
	}
	client := newRecordingClient(t, rt)
	defer client.Close()

	eventPages := 4
	report := protocol.Report{
		Result:       protocol.ResultPrinted,
		PagesPrinted: 4,
		EventPages:   &eventPages,
		Detail:       "Printed on the configured printer.",
	}
	if err := client.Report(context.Background(), "job-4f2a", report); err != nil {
		t.Fatalf("Report() error = %v", err)
	}
	if len(rt.reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(rt.reqs))
	}
	req := rt.reqs[0]
	if req.Method != http.MethodPost {
		t.Errorf("method = %q, want POST", req.Method)
	}
	if req.URL.Path != "/print-pc/v1/jobs/job-4f2a/report" {
		t.Errorf("path = %q, want the job report path", req.URL.Path)
	}
	if req.Header.Get("Authorization") != "Bearer "+clientTestToken {
		t.Errorf("Authorization header = %q, want the bearer token", req.Header.Get("Authorization"))
	}
	if req.Header.Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", req.Header.Get("Content-Type"))
	}

	var got protocol.Report
	if err := json.Unmarshal(rt.bodies[0], &got); err != nil {
		t.Fatalf("report body is not JSON: %v", err)
	}
	if got.Result != report.Result || got.PagesPrinted != report.PagesPrinted || got.Detail != report.Detail {
		t.Errorf("report body = %+v, want result %q pages %d detail %q", got, report.Result, report.PagesPrinted, report.Detail)
	}
	if got.EventPages == nil || *got.EventPages != eventPages {
		t.Errorf("report event_pages = %v, want %d", got.EventPages, eventPages)
	}
}

func TestClientReportNullEventPages(t *testing.T) {
	rt := &recordingTransport{
		status: http.StatusOK,
		body:   `{"job_id":"job-4f2a","result":"printed","pages_printed":2,"event_pages":null,"mismatch":false}`,
	}
	client := newRecordingClient(t, rt)
	defer client.Close()

	report := protocol.Report{
		Result:       protocol.ResultPrinted,
		PagesPrinted: 2,
		EventPages:   nil,
		Detail:       "Printed on the configured printer.",
	}
	if err := client.Report(context.Background(), "job-4f2a", report); err != nil {
		t.Fatalf("Report() error = %v", err)
	}
	if !strings.Contains(string(rt.bodies[0]), `"event_pages":null`) {
		t.Errorf("report body = %s, want event_pages null", rt.bodies[0])
	}
}
