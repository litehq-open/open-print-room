package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

type fakeJobService struct {
	pdf            []byte
	downloadErr    error
	downloadHang   bool
	reportErr      error
	reportFailures int
	stored         *protocol.Report
	state          protocol.State
	stateErr       error
	stateCalls     int
	downloads      int
	reports        []protocol.Report
	reportIDs      []string
}

func (f *fakeJobService) DownloadFile(ctx context.Context, jobID string, dst io.Writer) error {
	f.downloads++
	if f.downloadHang {
		<-ctx.Done()
		return ctx.Err()
	}
	if f.downloadErr != nil {
		return f.downloadErr
	}
	_, err := dst.Write(f.pdf)
	return err
}

func (f *fakeJobService) Report(ctx context.Context, jobID string, report protocol.Report) error {
	f.reports = append(f.reports, report)
	f.reportIDs = append(f.reportIDs, jobID)
	if f.reportErr != nil {
		return f.reportErr
	}
	if f.reportFailures > 0 {
		f.reportFailures--
		f.storeFirst(report)
		return errors.New("temporary report failure")
	}
	f.storeFirst(report)
	return nil
}

// storeFirst records the first report only, like the service: a repeated
// report returns the stored first result and changes nothing.
func (f *fakeJobService) storeFirst(report protocol.Report) {
	if f.stored != nil {
		return
	}
	cp := report
	f.stored = &cp
	switch report.Result {
	case protocol.ResultPrinted:
		f.state = protocol.StatePrinted
	case protocol.ResultFailed:
		f.state = protocol.StateFailed
	case protocol.ResultUnknown:
		f.state = protocol.StateUnknown
	}
}

func (f *fakeJobService) JobState(ctx context.Context, jobID string) (protocol.State, error) {
	f.stateCalls++
	if f.stateErr != nil {
		return "", f.stateErr
	}
	if f.state == "" {
		return protocol.StatePrinting, nil
	}
	return f.state, nil
}

type fakeDriverVersion struct {
	version uint32
	err     error
	calls   int
	queue   string
}

func (f *fakeDriverVersion) DriverVersion(queue string) (uint32, error) {
	f.calls++
	f.queue = queue
	if f.err != nil {
		return 0, f.err
	}
	return f.version, nil
}

type fakeSpooler struct {
	calls    int
	queue    string
	docName  string
	dataType string
	data     []byte
	err      error
	delay    time.Duration
}

func (f *fakeSpooler) Spool(queue, docName, dataType string, data []byte) error {
	f.calls++
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.queue = queue
	f.docName = docName
	f.dataType = dataType
	f.data = append([]byte(nil), data...)
	return f.err
}

type fakeEventLog struct {
	enableCalls int
	enableErr   error
	alreadyOn   bool
	pages       *int
	err         error
	hang        bool
	xmlData     []byte
	docName     string
	queries     int
}

func (f *fakeEventLog) Enable(ctx context.Context) (bool, error) {
	f.enableCalls++
	if f.enableErr != nil {
		return false, f.enableErr
	}
	if f.alreadyOn {
		return false, nil
	}
	f.alreadyOn = true
	return true, nil
}

func (f *fakeEventLog) PagesForJob(ctx context.Context, docName string) (*int, error) {
	f.queries++
	f.docName = docName
	if f.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.err != nil {
		return nil, f.err
	}
	if f.xmlData != nil {
		n, ok := parseEvent307XML(f.xmlData, docName)
		if !ok {
			return nil, nil
		}
		return &n, nil
	}
	if f.pages == nil {
		return nil, nil
	}
	n := *f.pages
	return &n, nil
}

func newTestPrinter(svc *fakeJobService, dir string, drv *fakeDriverVersion, sp *fakeSpooler, ev *fakeEventLog) *JobPrinter {
	return &JobPrinter{
		Client:  svc,
		Queue:   "Harbour Front",
		TempDir: dir,
		Driver:  drv,
		Spooler: sp,
		Events:  ev,
		Journal: NewJournal(filepath.Join(dir, "journal.json")),
	}
}

func makeTestJob(pdf []byte, jobID string, opts protocol.Options) protocol.Job {
	sum := sha256.Sum256(pdf)
	return protocol.Job{
		JobID:         jobID,
		PrinterID:     "harbour-front",
		Copies:        opts.Copies,
		Color:         opts.Color,
		Duplex:        opts.Duplex,
		DuplexBinding: opts.DuplexBinding,
		Paper:         opts.Paper,
		Size:          int64(len(pdf)),
		SHA256:        hex.EncodeToString(sum[:]),
	}
}

func intPtr(n int) *int { return &n }

func singleReport(t *testing.T, svc *fakeJobService, jobID string) protocol.Report {
	t.Helper()
	if len(svc.reports) != 1 {
		t.Fatalf("reports = %d, want 1", len(svc.reports))
	}
	if svc.reportIDs[0] != jobID {
		t.Errorf("report job id = %q, want %q", svc.reportIDs[0], jobID)
	}
	return svc.reports[0]
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read temp dir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "opr-") || strings.HasSuffix(entry.Name(), ".tmp") {
			t.Errorf("temporary file left behind: %s", entry.Name())
		}
	}
}

func readLogFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	return string(data)
}

func TestSpoolerReceivesPJLHeadAndPDFOnce(t *testing.T) {
	pdf := readFixture(t, "one-page-classic.pdf")
	cases := []struct {
		name string
		opts protocol.Options
	}{
		{"copies 1 color duplex A4", protocol.Options{Copies: 1, Color: true, Duplex: true, Paper: protocol.PaperA4}},
		{"copies 2 mono single A4", protocol.Options{Copies: 2, Color: false, Duplex: false, Paper: protocol.PaperA4}},
		{"copies 3 color single A3", protocol.Options{Copies: 3, Color: true, Duplex: false, Paper: protocol.PaperA3}},
		{"copies 99 mono duplex A3", protocol.Options{Copies: 99, Color: false, Duplex: true, Paper: protocol.PaperA3}},
		{"short-edge duplex", protocol.Options{Copies: 2, Color: false, Duplex: true, DuplexBinding: "short-edge", Paper: protocol.PaperA4}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			svc := &fakeJobService{pdf: pdf}
			drv := &fakeDriverVersion{version: 3}
			sp := &fakeSpooler{}
			ev := &fakeEventLog{}
			printer := newTestPrinter(svc, dir, drv, sp, ev)
			job := makeTestJob(pdf, "job-4f2a", tc.opts)
			printer.ProcessJob(context.Background(), job)

			duplex := "OFF"
			if tc.opts.Duplex {
				duplex = "ON"
			}
			render := "GRAYSCALE"
			binding := "LONGEDGE"
			if tc.opts.DuplexBinding == "short-edge" {
				binding = "SHORTEDGE"
			}
			if tc.opts.Color {
				render = "COLOR"
			}
			head := fmt.Sprintf(
				"@PJL JOB\r\n@PJL SET QTY=%d\r\n@PJL SET DUPLEX=%s\r\n@PJL SET BINDING=%s\r\n@PJL SET RENDERMODE=%s\r\n@PJL SET PAPER=%s\r\n@PJL ENTER LANGUAGE=PDF\r\n",
				tc.opts.Copies, duplex, binding, render, tc.opts.Paper,
			)
			want := append([]byte(head), pdf...)

			if sp.calls != 1 {
				t.Fatalf("spooler calls = %d, want 1", sp.calls)
			}
			if !bytes.Equal(sp.data, want) {
				t.Errorf("spooled bytes do not equal PJL head + PDF\n got %q\nwant %q", sp.data, want)
			}
			if sp.dataType != dataTypeRAW {
				t.Errorf("data type = %q, want %q", sp.dataType, dataTypeRAW)
			}
			if sp.queue != "Harbour Front" || sp.docName != job.JobID {
				t.Errorf("spool target = queue %q doc %q, want Harbour Front and %q", sp.queue, sp.docName, job.JobID)
			}
			rep := singleReport(t, svc, job.JobID)
			if rep.Result != protocol.ResultPrinted {
				t.Errorf("result = %q, want printed", rep.Result)
			}
			if rep.PagesPrinted != tc.opts.Copies {
				t.Errorf("pages_printed = %d, want %d", rep.PagesPrinted, tc.opts.Copies)
			}
			if rep.EventPages != nil {
				t.Errorf("event_pages = %d, want nil", *rep.EventPages)
			}
			if rep.Detail == "" {
				t.Error("detail is empty")
			}
			assertNoTempFiles(t, dir)
		})
	}
}

func TestInvalidOptionsRefused(t *testing.T) {
	pdf := readFixture(t, "one-page-classic.pdf")
	base := protocol.Options{Copies: 1, Color: true, Duplex: true, Paper: protocol.PaperA4}
	cases := []struct {
		name   string
		mutate func(*protocol.Job)
	}{
		{"paper with CRLF", func(j *protocol.Job) { j.Paper = "A4\r\n@PJL SET QTY=99" }},
		{"paper with newline", func(j *protocol.Job) { j.Paper = "A4\n@PJL SET QTY=99" }},
		{"paper with control char", func(j *protocol.Job) { j.Paper = "A4\x00" }},
		{"paper outside fixed list", func(j *protocol.Job) { j.Paper = "A5" }},
		{"copies zero", func(j *protocol.Job) { j.Copies = 0 }},
		{"copies too high", func(j *protocol.Job) { j.Copies = 100 }},
		{"copies negative", func(j *protocol.Job) { j.Copies = -1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			svc := &fakeJobService{pdf: pdf}
			drv := &fakeDriverVersion{version: 3}
			sp := &fakeSpooler{}
			ev := &fakeEventLog{}
			printer := newTestPrinter(svc, dir, drv, sp, ev)
			job := makeTestJob(pdf, "job-bad", base)
			tc.mutate(&job)
			printer.ProcessJob(context.Background(), job)

			if sp.calls != 0 {
				t.Errorf("spooler calls = %d, want 0", sp.calls)
			}
			if drv.calls != 0 {
				t.Errorf("driver calls = %d, want 0", drv.calls)
			}
			if svc.downloads != 0 {
				t.Errorf("downloads = %d, want 0", svc.downloads)
			}
			rep := singleReport(t, svc, job.JobID)
			if rep.Result != protocol.ResultFailed {
				t.Errorf("result = %q, want failed", rep.Result)
			}
			if rep.PagesPrinted != 0 {
				t.Errorf("pages_printed = %d, want 0", rep.PagesPrinted)
			}
			if rep.EventPages != nil {
				t.Errorf("event_pages = %d, want nil", *rep.EventPages)
			}
			if rep.Detail == "" || strings.ContainsAny(rep.Detail, "\r\n") {
				t.Errorf("detail = %q, want a short plain sentence", rep.Detail)
			}
			assertNoTempFiles(t, dir)
		})
	}
}

func TestDriverVersionDataType(t *testing.T) {
	pdf := readFixture(t, "one-page-classic.pdf")
	opts := protocol.Options{Copies: 1, Color: true, Duplex: true, Paper: protocol.PaperA4}
	cases := []struct {
		name        string
		version     uint32
		wantType    string
		wantPrinted bool
	}{
		{"version 3 RAW", 3, dataTypeRAW, true},
		{"version 4 XPS_PASS", 4, dataTypeXPSPass, true},
		{"version 0 unknown", 0, "", false},
		{"version 2 unknown", 2, "", false},
		{"version 5 unknown", 5, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			svc := &fakeJobService{pdf: pdf}
			drv := &fakeDriverVersion{version: tc.version}
			sp := &fakeSpooler{}
			ev := &fakeEventLog{}
			printer := newTestPrinter(svc, dir, drv, sp, ev)
			job := makeTestJob(pdf, "job-4f2a", opts)
			printer.ProcessJob(context.Background(), job)

			if drv.queue != "Harbour Front" {
				t.Errorf("driver queue = %q, want Harbour Front", drv.queue)
			}
			rep := singleReport(t, svc, job.JobID)
			if tc.wantPrinted {
				if rep.Result != protocol.ResultPrinted {
					t.Errorf("result = %q, want printed", rep.Result)
				}
				if sp.calls != 1 {
					t.Fatalf("spooler calls = %d, want 1", sp.calls)
				}
				if sp.dataType != tc.wantType {
					t.Errorf("data type = %q, want %q", sp.dataType, tc.wantType)
				}
				if rep.PagesPrinted != 1 {
					t.Errorf("pages_printed = %d, want 1", rep.PagesPrinted)
				}
			} else {
				if rep.Result != protocol.ResultFailed {
					t.Errorf("result = %q, want failed", rep.Result)
				}
				if sp.calls != 0 {
					t.Errorf("spooler calls = %d, want 0", sp.calls)
				}
				if rep.PagesPrinted != 1 {
					t.Errorf("pages_printed = %d, want 1", rep.PagesPrinted)
				}
				if rep.EventPages != nil {
					t.Errorf("event_pages = %d, want nil", *rep.EventPages)
				}
				if rep.Detail == "" {
					t.Error("detail is empty")
				}
			}
			assertNoTempFiles(t, dir)
		})
	}

	t.Run("driver lookup error", func(t *testing.T) {
		dir := t.TempDir()
		svc := &fakeJobService{pdf: pdf}
		drv := &fakeDriverVersion{err: errors.New("open printer failed")}
		sp := &fakeSpooler{}
		ev := &fakeEventLog{}
		printer := newTestPrinter(svc, dir, drv, sp, ev)
		job := makeTestJob(pdf, "job-4f2a", opts)
		printer.ProcessJob(context.Background(), job)

		if sp.calls != 0 {
			t.Errorf("spooler calls = %d, want 0", sp.calls)
		}
		rep := singleReport(t, svc, job.JobID)
		if rep.Result != protocol.ResultFailed {
			t.Errorf("result = %q, want failed", rep.Result)
		}
		if rep.PagesPrinted != 1 {
			t.Errorf("pages_printed = %d, want 1", rep.PagesPrinted)
		}
		if rep.Detail == "" {
			t.Error("detail is empty")
		}
		assertNoTempFiles(t, dir)
	})
}

func TestPDFPageCountFixtures(t *testing.T) {
	fixtures := []struct {
		name  string
		pages int
	}{
		{"one-page-classic.pdf", 1},
		{"two-pages-xref-stream.pdf", 2},
		{"thirteen-pages-compressed.pdf", 13},
	}
	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			pdf := readFixture(t, fx.name)
			got, err := protocol.CountPages(pdf)
			if err != nil {
				t.Fatalf("CountPages() error = %v", err)
			}
			if got != fx.pages {
				t.Fatalf("CountPages() = %d, want %d", got, fx.pages)
			}

			const copies = 2
			opts := protocol.Options{Copies: copies, Color: false, Duplex: true, Paper: protocol.PaperA3}
			dir := t.TempDir()
			svc := &fakeJobService{pdf: pdf}
			drv := &fakeDriverVersion{version: 4}
			sp := &fakeSpooler{}
			ev := &fakeEventLog{}
			printer := newTestPrinter(svc, dir, drv, sp, ev)
			job := makeTestJob(pdf, "job-4f2a", opts)
			printer.ProcessJob(context.Background(), job)

			rep := singleReport(t, svc, job.JobID)
			if rep.Result != protocol.ResultPrinted {
				t.Errorf("result = %q, want printed", rep.Result)
			}
			if rep.PagesPrinted != fx.pages*copies {
				t.Errorf("pages_printed = %d, want %d", rep.PagesPrinted, fx.pages*copies)
			}
			if sp.calls != 1 || sp.dataType != dataTypeXPSPass {
				t.Errorf("spooler calls = %d data type = %q, want 1 and %q", sp.calls, sp.dataType, dataTypeXPSPass)
			}
			head, err := protocol.BuildPJLHead(opts)
			if err != nil {
				t.Fatalf("BuildPJLHead() error = %v", err)
			}
			want := append(append([]byte(nil), head...), pdf...)
			if !bytes.Equal(sp.data, want) {
				t.Error("spooled bytes do not equal PJL head + PDF")
			}
			assertNoTempFiles(t, dir)
		})
	}
}

func TestJobPrinterEventPagesAndMismatch(t *testing.T) {
	pdf := readFixture(t, "two-pages-xref-stream.pdf")
	eventXML := readFixture(t, "event307.xml")
	mismatchXML := readFixture(t, "event307-mismatch.xml")
	opts := protocol.Options{Copies: 2, Color: true, Duplex: true, Paper: protocol.PaperA4}
	cases := []struct {
		name          string
		jobID         string
		xmlData       []byte
		eventErr      error
		wantEvent     *int
		wantDifferent bool
	}{
		{"readable event is ignored", "job-4f2a", eventXML, nil, nil, false},
		{"mismatch event is ignored", "job-4f2a", mismatchXML, nil, nil, false},
		{"event not found is null", "job-absent", eventXML, nil, nil, false},
		{"log unreadable is null", "job-4f2a", nil, errors.New("log unreadable"), nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			svc := &fakeJobService{pdf: pdf}
			drv := &fakeDriverVersion{version: 3}
			sp := &fakeSpooler{}
			ev := &fakeEventLog{xmlData: tc.xmlData, err: tc.eventErr}
			printer := newTestPrinter(svc, dir, drv, sp, ev)
			job := makeTestJob(pdf, tc.jobID, opts)
			printer.ProcessJob(context.Background(), job)

			rep := singleReport(t, svc, job.JobID)
			if rep.Result != protocol.ResultPrinted {
				t.Errorf("result = %q, want printed", rep.Result)
			}
			if rep.PagesPrinted != 4 {
				t.Errorf("pages_printed = %d, want 4 (PDF count used)", rep.PagesPrinted)
			}
			if tc.wantEvent == nil {
				if rep.EventPages != nil {
					t.Errorf("event_pages = %d, want nil", *rep.EventPages)
				}
			} else if rep.EventPages == nil || *rep.EventPages != *tc.wantEvent {
				t.Errorf("event_pages = %v, want %d", rep.EventPages, *tc.wantEvent)
			}
			if ev.docName != "" {
				t.Errorf("event log was queried for %q; event_pages must never be read", ev.docName)
			}
			gotDifferent := strings.Contains(strings.ToLower(rep.Detail), "different")
			if gotDifferent != tc.wantDifferent {
				t.Errorf("detail = %q, different=%v, want different=%v", rep.Detail, gotDifferent, tc.wantDifferent)
			}
			assertNoTempFiles(t, dir)
		})
	}
}

func TestFileVerificationFailures(t *testing.T) {
	pdf := readFixture(t, "one-page-classic.pdf")
	opts := protocol.Options{Copies: 1, Color: true, Duplex: true, Paper: protocol.PaperA4}
	cases := []struct {
		name  string
		setup func(*protocol.Job, *fakeJobService)
	}{
		{"sha256 mismatch", func(j *protocol.Job, s *fakeJobService) { j.SHA256 = strings.Repeat("0", 64) }},
		{"size mismatch", func(j *protocol.Job, s *fakeJobService) { j.Size = int64(len(pdf)) + 1 }},
		{"missing sha256", func(j *protocol.Job, s *fakeJobService) { j.SHA256 = "" }},
		{"zero size", func(j *protocol.Job, s *fakeJobService) { j.Size = 0 }},
		{"download error", func(j *protocol.Job, s *fakeJobService) { s.downloadErr = errors.New("connection lost") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			svc := &fakeJobService{pdf: pdf}
			drv := &fakeDriverVersion{version: 3}
			sp := &fakeSpooler{}
			ev := &fakeEventLog{}
			printer := newTestPrinter(svc, dir, drv, sp, ev)
			job := makeTestJob(pdf, "job-4f2a", opts)
			tc.setup(&job, svc)
			printer.ProcessJob(context.Background(), job)

			if sp.calls != 0 {
				t.Errorf("spooler calls = %d, want 0", sp.calls)
			}
			if drv.calls != 0 {
				t.Errorf("driver calls = %d, want 0", drv.calls)
			}
			rep := singleReport(t, svc, job.JobID)
			if rep.Result != protocol.ResultFailed {
				t.Errorf("result = %q, want failed", rep.Result)
			}
			if rep.PagesPrinted != 0 {
				t.Errorf("pages_printed = %d, want 0", rep.PagesPrinted)
			}
			if rep.EventPages != nil {
				t.Errorf("event_pages = %d, want nil", *rep.EventPages)
			}
			if rep.Detail == "" {
				t.Error("detail is empty")
			}
			assertNoTempFiles(t, dir)
		})
	}
}

func TestSpoolerErrorReportedFailed(t *testing.T) {
	pdf := readFixture(t, "one-page-classic.pdf")
	opts := protocol.Options{Copies: 1, Color: true, Duplex: true, Paper: protocol.PaperA4}
	dir := t.TempDir()
	svc := &fakeJobService{pdf: pdf}
	drv := &fakeDriverVersion{version: 3}
	sp := &fakeSpooler{err: errors.New("spool failed")}
	ev := &fakeEventLog{}
	printer := newTestPrinter(svc, dir, drv, sp, ev)
	job := makeTestJob(pdf, "job-4f2a", opts)
	printer.ProcessJob(context.Background(), job)

	if sp.calls != 1 {
		t.Errorf("spooler calls = %d, want 1", sp.calls)
	}
	if ev.queries != 0 {
		t.Errorf("event log queries = %d, want 0 after a spool failure", ev.queries)
	}
	rep := singleReport(t, svc, job.JobID)
	if rep.Result != protocol.ResultFailed {
		t.Errorf("result = %q, want failed", rep.Result)
	}
	if rep.PagesPrinted != 1 {
		t.Errorf("pages_printed = %d, want 1", rep.PagesPrinted)
	}
	if rep.Detail == "" {
		t.Error("detail is empty")
	}
	assertNoTempFiles(t, dir)
}

func TestJobPrinterLogsNoSecrets(t *testing.T) {
	const token = "harbour-test-token-9f2a"
	const contentMarker = "harbour-private-content-marker-7f3a"
	const plantedName = "harbour-confidential-7f3a.pdf"

	pdf := append([]byte(nil), readFixture(t, "one-page-classic.pdf")...)
	pdf = append(pdf, []byte("% "+contentMarker+"\n")...)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, plantedName), []byte(contentMarker), 0o600); err != nil {
		t.Fatalf("plant private file: %v", err)
	}
	logPath := filepath.Join(dir, "logs", "print-pc.log")
	logger, err := NewLogger(logPath, logMaxBytes, logMaxFiles, token)
	if err != nil {
		t.Fatalf("NewLogger() error = %v", err)
	}
	defer logger.Close()

	svc := &fakeJobService{pdf: pdf}
	drv := &fakeDriverVersion{version: 4}
	sp := &fakeSpooler{}
	ev := &fakeEventLog{}
	printer := newTestPrinter(svc, dir, drv, sp, ev)
	printer.Logger = logger
	job := makeTestJob(pdf, "job-4f2a", protocol.Options{Copies: 1, Color: true, Duplex: true, Paper: protocol.PaperA4})
	printer.ProcessJob(context.Background(), job)
	logger.Close()

	logText := readLogFile(t, logPath)
	if logText == "" {
		t.Fatal("log is empty")
	}
	if !strings.Contains(logText, job.JobID) {
		t.Errorf("log does not record the job id:\n%s", logText)
	}
	for _, secret := range []string{token, contentMarker, plantedName, dir, ".tmp", "opr-"} {
		if strings.Contains(logText, secret) {
			t.Errorf("log contains %q:\n%s", secret, logText)
		}
	}
	assertNoTempFiles(t, dir)
}

func TestEnablePrintLog(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "logs", "print-pc.log")
	logger, err := NewLogger(logPath, logMaxBytes, logMaxFiles)
	if err != nil {
		t.Fatalf("NewLogger() error = %v", err)
	}
	ev := &fakeEventLog{enableErr: errors.New("log is off")}
	enablePrintLog(context.Background(), ev, logger)
	logger.Close()

	if ev.enableCalls != 1 {
		t.Errorf("enable calls = %d, want 1", ev.enableCalls)
	}
	if !strings.Contains(readLogFile(t, logPath), "could not be switched on") {
		t.Errorf("log does not record the failed switch-on:\n%s", readLogFile(t, logPath))
	}

	okEv := &fakeEventLog{}
	enablePrintLog(context.Background(), okEv, nil)
	if okEv.enableCalls != 1 {
		t.Errorf("enable calls = %d, want 1", okEv.enableCalls)
	}
}

func TestEnablePrintLogRecordsSwitchOnOnce(t *testing.T) {
	const switchedLine = "print service operational log was off; switched it on"

	t.Run("was off", func(t *testing.T) {
		dir := t.TempDir()
		logger, logPath := testLogger(t, dir, recoveryTestToken)

		probe := &fakeEventLog{}
		switchedOn, err := probe.Enable(context.Background())
		if err != nil || !switchedOn {
			t.Fatalf("Enable() on an off log = (%v, %v), want switched on", switchedOn, err)
		}

		ev := &fakeEventLog{}
		enablePrintLog(context.Background(), ev, logger)
		logger.Close()
		logText := readLogFile(t, logPath)
		if got := strings.Count(logText, switchedLine); got != 1 {
			t.Errorf("switched-on lines = %d, want 1:\n%s", got, logText)
		}
		assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-", ".tmp", dir)
	})

	t.Run("already on", func(t *testing.T) {
		dir := t.TempDir()
		logger, logPath := testLogger(t, dir, recoveryTestToken)

		probe := &fakeEventLog{alreadyOn: true}
		switchedOn, err := probe.Enable(context.Background())
		if err != nil || switchedOn {
			t.Fatalf("Enable() on an on log = (%v, %v), want (false, nil)", switchedOn, err)
		}

		ev := &fakeEventLog{alreadyOn: true}
		enablePrintLog(context.Background(), ev, logger)
		logger.Close()
		if logText := readLogFile(t, logPath); strings.Contains(logText, "switched it on") {
			t.Errorf("log records a switch-on when the log was already on:\n%s", logText)
		}
	})
}
