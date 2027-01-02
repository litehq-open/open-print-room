package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const recoveryTestToken = "harbour-test-token-9f2a"

func testLogger(t *testing.T, dir string, secrets ...string) (*Logger, string) {
	t.Helper()
	logPath := filepath.Join(dir, "logs", "print-pc.log")
	logger, err := NewLogger(logPath, logMaxBytes, logMaxFiles, secrets...)
	if err != nil {
		t.Fatalf("NewLogger() error = %v", err)
	}
	t.Cleanup(func() { logger.Close() })
	return logger, logPath
}

func assertLogNoSecrets(t *testing.T, logPath string, secrets ...string) {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	text := string(data)
	for _, s := range secrets {
		if s != "" && strings.Contains(text, s) {
			t.Errorf("log contains %q:\n%s", s, text)
		}
	}
}

// runCrash runs fn and reports the simulated crash boundary, if one panicked.
func runCrash(fn func()) (point string, crashed bool) {
	defer func() {
		if r := recover(); r != nil {
			if c, ok := r.(simulatedCrash); ok {
				point = c.point
				crashed = true
				return
			}
			panic(r)
		}
	}()
	fn()
	return "", false
}

func TestCrashRecoveryNeverSpoolsTwice(t *testing.T) {
	pdf := readFixture(t, "one-page-classic.pdf")
	opts := protocol.Options{Copies: 1, Color: true, Duplex: true, Paper: protocol.PaperA4}
	boundaries := []struct {
		name       string
		wantSpool  int
		wantReport string
	}{
		{"about_to_send", 0, protocol.ResultUnknown},
		{"after_spool", 1, protocol.ResultUnknown},
		{"sent", 1, protocol.ResultUnknown},
		{"after_report", 1, protocol.ResultPrinted},
	}
	for _, bc := range boundaries {
		t.Run(bc.name, func(t *testing.T) {
			dir := t.TempDir()
			svc := &fakeJobService{pdf: pdf}
			drv := &fakeDriverVersion{version: 3}
			sp := &fakeSpooler{}
			ev := &fakeEventLog{}
			logger, logPath := testLogger(t, dir, recoveryTestToken)
			job := makeTestJob(pdf, "job-4f2a", opts)

			printer := newTestPrinter(svc, dir, drv, sp, ev)
			printer.Logger = logger
			printer.crashAt = func(point string) bool { return point == bc.name }

			point, crashed := runCrash(func() {
				printer.ProcessJob(context.Background(), job)
			})
			if !crashed || point != bc.name {
				t.Fatalf("crash = (%q, %v), want %q", point, crashed, bc.name)
			}
			if sp.calls != bc.wantSpool {
				t.Fatalf("spooler calls before restart = %d, want %d", sp.calls, bc.wantSpool)
			}

			restart := newTestPrinter(svc, dir, drv, sp, ev)
			restart.Logger = logger
			restart.Recover(context.Background())

			if sp.calls != bc.wantSpool {
				t.Errorf("spooler calls after restart = %d, want %d", sp.calls, bc.wantSpool)
			}
			if sp.calls > 1 {
				t.Errorf("spooler calls = %d, want at most 1", sp.calls)
			}
			if len(svc.reports) != 1 {
				t.Fatalf("reports = %d, want 1", len(svc.reports))
			}
			if svc.reports[0].Result != bc.wantReport {
				t.Errorf("report result = %q, want %q", svc.reports[0].Result, bc.wantReport)
			}
			assertNoTempFiles(t, dir)
			if _, ok := restart.Journal.Lookup(job.JobID); ok {
				t.Error("journal entry was left behind after recovery")
			}
			logger.Close()
			assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-", ".tmp", dir)
		})
	}
}

func TestDuplicateOfferRefused(t *testing.T) {
	pdf := readFixture(t, "one-page-classic.pdf")
	opts := protocol.Options{Copies: 1, Color: true, Duplex: true, Paper: protocol.PaperA4}
	job := makeTestJob(pdf, "job-4f2a", opts)

	t.Run("same process", func(t *testing.T) {
		dir := t.TempDir()
		svc := &fakeJobService{pdf: pdf}
		drv := &fakeDriverVersion{version: 3}
		sp := &fakeSpooler{}
		ev := &fakeEventLog{}
		logger, logPath := testLogger(t, dir, recoveryTestToken)
		printer := newTestPrinter(svc, dir, drv, sp, ev)
		printer.Logger = logger

		printer.ProcessJob(context.Background(), job)
		printer.ProcessJob(context.Background(), job)

		if sp.calls != 1 {
			t.Errorf("spooler calls = %d, want 1", sp.calls)
		}
		if len(svc.reports) != 1 {
			t.Errorf("reports = %d, want 1", len(svc.reports))
		}
		if svc.reports[0].Result != protocol.ResultPrinted {
			t.Errorf("report result = %q, want printed", svc.reports[0].Result)
		}
		assertNoTempFiles(t, dir)
		if _, ok := printer.Journal.Lookup(job.JobID); ok {
			t.Error("journal entry was left behind")
		}
		logger.Close()
		assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-", ".tmp", dir)
	})

	t.Run("after restart", func(t *testing.T) {
		dir := t.TempDir()
		svc := &fakeJobService{pdf: pdf}
		drv := &fakeDriverVersion{version: 3}
		sp := &fakeSpooler{}
		ev := &fakeEventLog{}
		logger, logPath := testLogger(t, dir, recoveryTestToken)
		printer := newTestPrinter(svc, dir, drv, sp, ev)
		printer.Logger = logger

		printer.ProcessJob(context.Background(), job)

		restart := newTestPrinter(svc, dir, drv, sp, ev)
		restart.Logger = logger
		restart.Recover(context.Background())
		restart.ProcessJob(context.Background(), job)

		if sp.calls != 1 {
			t.Errorf("spooler calls = %d, want 1", sp.calls)
		}
		if len(svc.reports) != 1 {
			t.Errorf("reports = %d, want 1", len(svc.reports))
		}
		assertNoTempFiles(t, dir)
		if _, ok := restart.Journal.Lookup(job.JobID); ok {
			t.Error("journal entry was left behind")
		}
		logger.Close()
		assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-", ".tmp", dir)
	})
}

func TestRecoveryNeverSentSendsOnce(t *testing.T) {
	pdf := readFixture(t, "one-page-classic.pdf")
	opts := protocol.Options{Copies: 1, Color: true, Duplex: true, Paper: protocol.PaperA4}
	for _, state := range []protocol.State{protocol.StateQueued, protocol.StateOffered, protocol.StatePrinting} {
		t.Run(string(state), func(t *testing.T) {
			dir := t.TempDir()
			job := makeTestJob(pdf, "job-4f2a", opts)
			journalPath := filepath.Join(dir, "journal.json")
			j := NewJournal(journalPath)
			if err := j.Put(journalEntry{
				JobID:   job.JobID,
				Attempt: 1,
				State:   journalStateNeverSent,
				Job:     &job,
			}); err != nil {
				t.Fatalf("Put() error = %v", err)
			}

			svc := &fakeJobService{pdf: pdf, state: state}
			drv := &fakeDriverVersion{version: 3}
			sp := &fakeSpooler{}
			ev := &fakeEventLog{}
			logger, logPath := testLogger(t, dir, recoveryTestToken)
			printer := newTestPrinter(svc, dir, drv, sp, ev)
			printer.Logger = logger
			printer.Recover(context.Background())

			if sp.calls != 1 {
				t.Errorf("spooler calls = %d, want 1", sp.calls)
			}
			if len(svc.reports) != 1 || svc.reports[0].Result != protocol.ResultPrinted {
				t.Errorf("reports = %+v, want one printed report", svc.reports)
			}
			if svc.downloads != 1 {
				t.Errorf("downloads = %d, want 1", svc.downloads)
			}
			assertNoTempFiles(t, dir)
			if _, ok := printer.Journal.Lookup(job.JobID); ok {
				t.Error("journal entry was left behind")
			}
			logger.Close()
			assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-", ".tmp", dir)
		})
	}
}

func TestRecoveryActsOnServiceState(t *testing.T) {
	pdf := readFixture(t, "one-page-classic.pdf")
	opts := protocol.Options{Copies: 1, Color: true, Duplex: true, Paper: protocol.PaperA4}
	cases := []struct {
		name       string
		state      protocol.State
		stateErr   error
		wantSpool  int
		wantReport int
	}{
		{"printed", protocol.StatePrinted, nil, 0, 0},
		{"failed", protocol.StateFailed, nil, 0, 0},
		{"expired", protocol.StateExpired, nil, 0, 0},
		{"unknown", protocol.StateUnknown, nil, 0, 0},
		{"printing", protocol.StatePrinting, nil, 0, 1},
		{"not found", "", &apiStatusError{status: 404, code: protocol.CodeNotFound}, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			job := makeTestJob(pdf, "job-4f2a", opts)
			tempBase := "opr-left-1.tmp"
			if err := os.WriteFile(filepath.Join(dir, tempBase), []byte("private content"), 0o600); err != nil {
				t.Fatalf("write temp job file: %v", err)
			}
			journalPath := filepath.Join(dir, "journal.json")
			j := NewJournal(journalPath)
			if err := j.Put(journalEntry{
				JobID:        job.JobID,
				Attempt:      1,
				State:        journalStateAboutToSend,
				Job:          &job,
				TempFile:     tempBase,
				PagesPrinted: 2,
			}); err != nil {
				t.Fatalf("Put() error = %v", err)
			}

			svc := &fakeJobService{pdf: pdf, state: tc.state, stateErr: tc.stateErr}
			drv := &fakeDriverVersion{version: 3}
			sp := &fakeSpooler{}
			ev := &fakeEventLog{}
			logger, logPath := testLogger(t, dir, recoveryTestToken)
			printer := newTestPrinter(svc, dir, drv, sp, ev)
			printer.Logger = logger
			printer.Recover(context.Background())

			if sp.calls != tc.wantSpool {
				t.Errorf("spooler calls = %d, want %d", sp.calls, tc.wantSpool)
			}
			if len(svc.reports) != tc.wantReport {
				t.Errorf("reports = %d, want %d", len(svc.reports), tc.wantReport)
			}
			if tc.wantReport == 1 {
				rep := svc.reports[0]
				if rep.Result != protocol.ResultUnknown {
					t.Errorf("result = %q, want unknown", rep.Result)
				}
				if rep.PagesPrinted != 2 {
					t.Errorf("pages_printed = %d, want 2 from the journal", rep.PagesPrinted)
				}
			}
			assertNoTempFiles(t, dir)
			if _, ok := printer.Journal.Lookup(job.JobID); ok {
				t.Error("journal entry was left behind")
			}
			logger.Close()
			assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-", ".tmp", dir)
		})
	}
}

func TestReportRetriedWithSamePayload(t *testing.T) {
	pdf := readFixture(t, "one-page-classic.pdf")
	opts := protocol.Options{Copies: 1, Color: true, Duplex: true, Paper: protocol.PaperA4}
	job := makeTestJob(pdf, "job-4f2a", opts)

	t.Run("until confirmed", func(t *testing.T) {
		dir := t.TempDir()
		svc := &fakeJobService{pdf: pdf, reportFailures: 2}
		drv := &fakeDriverVersion{version: 3}
		sp := &fakeSpooler{}
		ev := &fakeEventLog{}
		logger, logPath := testLogger(t, dir, recoveryTestToken)
		printer := newTestPrinter(svc, dir, drv, sp, ev)
		printer.Logger = logger
		printer.ReportRetryBase = time.Millisecond
		printer.ReportRetryMax = 5 * time.Millisecond

		printer.ProcessJob(context.Background(), job)

		if sp.calls != 1 {
			t.Errorf("spooler calls = %d, want 1", sp.calls)
		}
		if len(svc.reports) != 3 {
			t.Fatalf("reports = %d, want 3 (two retries then success)", len(svc.reports))
		}
		for i, rep := range svc.reports {
			if rep.Result != protocol.ResultPrinted || rep.PagesPrinted != 1 || rep.Detail != svc.reports[0].Detail {
				t.Errorf("report %d = %+v, want the same printed report as report 0", i, rep)
			}
			if rep.EventPages != nil {
				t.Errorf("report %d event_pages = %d, want nil", i, *rep.EventPages)
			}
		}
		if svc.stored == nil || svc.stored.Result != protocol.ResultPrinted || svc.stored.PagesPrinted != 1 {
			t.Errorf("stored first report = %+v, want the printed report", svc.stored)
		}
		assertNoTempFiles(t, dir)
		if _, ok := printer.Journal.Lookup(job.JobID); ok {
			t.Error("journal entry was left behind")
		}
		logger.Close()
		assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-", ".tmp", dir)
	})

	t.Run("permanent refusal is not retried", func(t *testing.T) {
		dir := t.TempDir()
		svc := &fakeJobService{pdf: pdf, reportErr: &apiStatusError{status: 401}}
		drv := &fakeDriverVersion{version: 3}
		sp := &fakeSpooler{}
		ev := &fakeEventLog{}
		logger, logPath := testLogger(t, dir, recoveryTestToken)
		printer := newTestPrinter(svc, dir, drv, sp, ev)
		printer.Logger = logger
		printer.ReportRetryBase = time.Millisecond
		printer.ReportRetryMax = 5 * time.Millisecond

		printer.ProcessJob(context.Background(), job)

		if sp.calls != 1 {
			t.Errorf("spooler calls = %d, want 1", sp.calls)
		}
		if len(svc.reports) != 1 {
			t.Errorf("reports = %d, want 1 (a permanent refusal is not retried)", len(svc.reports))
		}
		assertNoTempFiles(t, dir)
		entry, ok := printer.Journal.Lookup(job.JobID)
		if !ok {
			t.Fatal("journal entry was removed after a permanent report refusal")
		}
		if entry.State != journalStateReported || entry.Result != protocol.ResultPrinted {
			t.Errorf("journal entry = %+v, want state reported result printed", entry)
		}
		logger.Close()
		assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-", ".tmp", dir)
	})
}

func TestRefusedReportKeepsJournalAndNeverSpoolsAgain(t *testing.T) {
	pdf := readFixture(t, "one-page-classic.pdf")
	opts := protocol.Options{Copies: 1, Color: true, Duplex: true, Paper: protocol.PaperA4}
	dir := t.TempDir()
	svc := &fakeJobService{pdf: pdf, reportErr: &apiStatusError{status: 401}}
	drv := &fakeDriverVersion{version: 3}
	sp := &fakeSpooler{}
	ev := &fakeEventLog{}
	logger, logPath := testLogger(t, dir, recoveryTestToken)
	printer := newTestPrinter(svc, dir, drv, sp, ev)
	printer.Logger = logger
	printer.ReportRetryBase = time.Millisecond
	printer.ReportRetryMax = 5 * time.Millisecond
	job := makeTestJob(pdf, "job-4f2a", opts)

	// The report is refused for good (for example after a token rotation).
	printer.ProcessJob(context.Background(), job)
	if sp.calls != 1 {
		t.Fatalf("spooler calls = %d, want 1", sp.calls)
	}
	if len(svc.reports) != 1 {
		t.Fatalf("reports = %d, want 1", len(svc.reports))
	}
	first := svc.reports[0]
	if first.Result != protocol.ResultPrinted {
		t.Fatalf("first report result = %q, want printed", first.Result)
	}
	entry, ok := printer.Journal.Lookup(job.JobID)
	if !ok {
		t.Fatal("journal entry was removed after a permanent report refusal")
	}
	if entry.State != journalStateReported || entry.Result != first.Result ||
		entry.PagesPrinted != first.PagesPrinted || entry.Detail != first.Detail {
		t.Errorf("journal entry = %+v, want the refused printed report kept as reported", entry)
	}
	assertNoTempFiles(t, dir)

	// The same job is offered again while the service still says printing.
	// The stored report is sent again, never the page.
	svc.state = protocol.StatePrinting
	printer.ProcessJob(context.Background(), job)
	if sp.calls != 1 {
		t.Errorf("spooler calls after refused duplicate offer = %d, want 1", sp.calls)
	}
	if len(svc.reports) != 2 {
		t.Fatalf("reports = %d, want 2", len(svc.reports))
	}
	if _, ok := printer.Journal.Lookup(job.JobID); !ok {
		t.Error("journal entry was removed after the report was refused again")
	}

	// The token works again: the next offer resends the same report and only
	// then clears the journal entry.
	svc.reportErr = nil
	printer.ProcessJob(context.Background(), job)
	if sp.calls != 1 {
		t.Errorf("spooler calls after confirmed resend = %d, want 1", sp.calls)
	}
	if len(svc.reports) != 3 {
		t.Fatalf("reports = %d, want 3", len(svc.reports))
	}
	resent := svc.reports[2]
	if resent.Result != first.Result || resent.PagesPrinted != first.PagesPrinted ||
		resent.Detail != first.Detail || resent.EventPages != nil {
		t.Errorf("resent report = %+v, want the stored report %+v", resent, first)
	}
	if _, ok := printer.Journal.Lookup(job.JobID); ok {
		t.Error("journal entry was left behind after the confirmed resend")
	}
	assertNoTempFiles(t, dir)
	logger.Close()
	assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-", ".tmp", dir)
}

func TestTimeoutDeletesFileAndReports(t *testing.T) {
	pdf := readFixture(t, "one-page-classic.pdf")
	opts := protocol.Options{Copies: 1, Color: true, Duplex: true, Paper: protocol.PaperA4}
	job := makeTestJob(pdf, "job-4f2a", opts)

	t.Run("before spool reports failed", func(t *testing.T) {
		dir := t.TempDir()
		svc := &fakeJobService{pdf: pdf, downloadHang: true}
		drv := &fakeDriverVersion{version: 3}
		sp := &fakeSpooler{}
		ev := &fakeEventLog{}
		logger, logPath := testLogger(t, dir, recoveryTestToken)
		printer := newTestPrinter(svc, dir, drv, sp, ev)
		printer.Logger = logger
		printer.Timeout = time.Second
		printer.ReportRetryBase = time.Millisecond
		printer.ReportRetryMax = 5 * time.Millisecond

		start := time.Now()
		printer.ProcessJob(context.Background(), job)
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("timeout took %v, want under 5s", elapsed)
		}

		if sp.calls != 0 {
			t.Errorf("spooler calls = %d, want 0", sp.calls)
		}
		if len(svc.reports) != 1 {
			t.Fatalf("reports = %d, want 1", len(svc.reports))
		}
		rep := svc.reports[0]
		if rep.Result != protocol.ResultFailed {
			t.Errorf("result = %q, want failed", rep.Result)
		}
		if !strings.Contains(strings.ToLower(rep.Detail), "time") {
			t.Errorf("detail = %q, want it to say the job ran out of time", rep.Detail)
		}
		assertNoTempFiles(t, dir)
		if _, ok := printer.Journal.Lookup(job.JobID); ok {
			t.Error("journal entry was left behind")
		}
		logger.Close()
		assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-", ".tmp", dir)
	})

	t.Run("spool exceeds timeout reports unknown", func(t *testing.T) {
		dir := t.TempDir()
		svc := &fakeJobService{pdf: pdf}
		drv := &fakeDriverVersion{version: 3}
		sp := &fakeSpooler{delay: 2500 * time.Millisecond}
		ev := &fakeEventLog{}
		logger, logPath := testLogger(t, dir, recoveryTestToken)
		printer := newTestPrinter(svc, dir, drv, sp, ev)
		printer.Logger = logger
		printer.Timeout = 2 * time.Second
		printer.ReportRetryBase = time.Millisecond
		printer.ReportRetryMax = 5 * time.Millisecond

		start := time.Now()
		printer.ProcessJob(context.Background(), job)
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("timeout took %v, want under 5s", elapsed)
		}

		if sp.calls != 1 {
			t.Errorf("spooler calls = %d, want 1", sp.calls)
		}
		if ev.queries != 0 {
			t.Errorf("event log queries = %d, want 0", ev.queries)
		}
		if len(svc.reports) != 1 {
			t.Fatalf("reports = %d, want 1", len(svc.reports))
		}
		rep := svc.reports[0]
		if rep.Result != protocol.ResultUnknown {
			t.Errorf("result = %q, want unknown because the job ran out of time after spooling", rep.Result)
		}
		if rep.PagesPrinted != 1 {
			t.Errorf("pages_printed = %d, want 1", rep.PagesPrinted)
		}
		if !strings.Contains(strings.ToLower(rep.Detail), "time") {
			t.Errorf("detail = %q, want it to say the job ran out of time", rep.Detail)
		}
		assertNoTempFiles(t, dir)
		if _, ok := printer.Journal.Lookup(job.JobID); ok {
			t.Error("journal entry was left behind")
		}
		logger.Close()
		assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-", ".tmp", dir)
	})
}

func TestOrphanFileDeletedOnStart(t *testing.T) {
	dir := t.TempDir()
	const marker = "harbour private page body"
	orphan := filepath.Join(dir, "opr-left-1.tmp")
	if err := os.WriteFile(orphan, []byte(marker), 0o600); err != nil {
		t.Fatalf("write orphan: %v", err)
	}
	planted := filepath.Join(dir, "harbour-confidential-7f3a.pdf")
	if err := os.WriteFile(planted, []byte(marker), 0o600); err != nil {
		t.Fatalf("write planted file: %v", err)
	}
	logger, logPath := testLogger(t, dir, recoveryTestToken)
	svc := &fakeJobService{}
	sp := &fakeSpooler{}
	printer := newTestPrinter(svc, dir, &fakeDriverVersion{version: 3}, sp, &fakeEventLog{})
	printer.Logger = logger
	printer.Recover(context.Background())

	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Errorf("orphan job file still exists (err = %v)", err)
	}
	if _, err := os.Stat(planted); err != nil {
		t.Errorf("a file that is not a job temp file was removed: %v", err)
	}
	if sp.calls != 0 || svc.stateCalls != 0 {
		t.Errorf("spooler calls = %d state calls = %d, want 0 and 0", sp.calls, svc.stateCalls)
	}
	logger.Close()
	assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-left-1.tmp", "harbour-confidential-7f3a.pdf", marker, dir)
}

func TestCorruptAndPartialJournalSafe(t *testing.T) {
	t.Run("corrupt file", func(t *testing.T) {
		dir := t.TempDir()
		journalPath := filepath.Join(dir, "journal.json")
		corruptData := []byte(`{"entries":[{"job_id":"job-x","state":"abo`)
		if err := os.WriteFile(journalPath, corruptData, 0o600); err != nil {
			t.Fatalf("write corrupt journal: %v", err)
		}
		orphan := filepath.Join(dir, "opr-part-1.tmp")
		if err := os.WriteFile(orphan, []byte("private content"), 0o600); err != nil {
			t.Fatalf("write orphan: %v", err)
		}
		logger, logPath := testLogger(t, dir, recoveryTestToken)
		svc := &fakeJobService{}
		sp := &fakeSpooler{}
		printer := newTestPrinter(svc, dir, &fakeDriverVersion{version: 3}, sp, &fakeEventLog{})
		printer.Logger = logger
		printer.Recover(context.Background())

		if sp.calls != 0 || svc.stateCalls != 0 {
			t.Errorf("spooler calls = %d state calls = %d, want 0 and 0", sp.calls, svc.stateCalls)
		}
		if _, err := os.Stat(orphan); !os.IsNotExist(err) {
			t.Errorf("orphan job file still exists (err = %v)", err)
		}
		kept, err := os.ReadFile(journalPath)
		if err != nil {
			t.Fatalf("corrupt journal was removed: %v", err)
		}
		if !bytes.Equal(kept, corruptData) {
			t.Errorf("corrupt journal was changed:\n got %q\nwant %q", kept, corruptData)
		}
		reloaded := NewJournal(journalPath)
		if corrupt, err := reloaded.Load(); err != nil || !corrupt {
			t.Errorf("kept journal Load() = (%v, %v), want true, nil", corrupt, err)
		}
		if !reloaded.Damaged() {
			t.Error("reloaded journal Damaged() = false, want true")
		}
		if len(reloaded.Entries()) != 0 {
			t.Errorf("corrupt journal has %d entries, want 0", len(reloaded.Entries()))
		}
		logger.Close()
		assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-part-1.tmp", "private content", dir)
	})

	t.Run("partial entries", func(t *testing.T) {
		dir := t.TempDir()
		journalPath := filepath.Join(dir, "journal.json")
		writeJournalJSON(t, journalPath, journalFile{Entries: []journalEntry{
			{JobID: "job-part", Attempt: 1, State: journalStateNeverSent},
			{JobID: "job-mystery", Attempt: 1, State: "mystery"},
		}})
		before, err := os.ReadFile(journalPath)
		if err != nil {
			t.Fatalf("read journal: %v", err)
		}
		orphan := filepath.Join(dir, "opr-part-2.tmp")
		if err := os.WriteFile(orphan, []byte("private content"), 0o600); err != nil {
			t.Fatalf("write orphan: %v", err)
		}
		logger, logPath := testLogger(t, dir, recoveryTestToken)
		svc := &fakeJobService{}
		sp := &fakeSpooler{}
		printer := newTestPrinter(svc, dir, &fakeDriverVersion{version: 3}, sp, &fakeEventLog{})
		printer.Logger = logger
		printer.Recover(context.Background())

		if sp.calls != 0 || svc.stateCalls != 0 {
			t.Errorf("spooler calls = %d state calls = %d, want 0 and 0", sp.calls, svc.stateCalls)
		}
		if _, err := os.Stat(orphan); !os.IsNotExist(err) {
			t.Errorf("orphan job file still exists (err = %v)", err)
		}
		if !printer.Journal.Damaged() {
			t.Error("journal Damaged() = false after partial entries, want true")
		}
		if len(printer.Journal.Entries()) != 0 {
			t.Errorf("journal has %d entries after Load(), want 0", len(printer.Journal.Entries()))
		}
		after, err := os.ReadFile(journalPath)
		if err != nil {
			t.Fatalf("partial journal was removed: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("partial journal was rewritten:\n got %s\nwant %s", after, before)
		}
		logger.Close()
		assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-part-2.tmp", "private content", dir)
	})

	t.Run("sent record without offer never spools", func(t *testing.T) {
		dir := t.TempDir()
		journalPath := filepath.Join(dir, "journal.json")
		j := NewJournal(journalPath)
		if err := j.Put(journalEntry{
			JobID:        "job-part",
			Attempt:      1,
			State:        journalStateAboutToSend,
			PagesPrinted: 1,
			TempFile:     "opr-part-3.tmp",
		}); err != nil {
			t.Fatalf("Put() error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "opr-part-3.tmp"), []byte("private content"), 0o600); err != nil {
			t.Fatalf("write temp job file: %v", err)
		}
		logger, logPath := testLogger(t, dir, recoveryTestToken)
		svc := &fakeJobService{}
		sp := &fakeSpooler{}
		printer := newTestPrinter(svc, dir, &fakeDriverVersion{version: 3}, sp, &fakeEventLog{})
		printer.Logger = logger
		printer.Recover(context.Background())

		if sp.calls != 0 {
			t.Errorf("spooler calls = %d, want 0", sp.calls)
		}
		if len(svc.reports) != 1 || svc.reports[0].Result != protocol.ResultUnknown {
			t.Errorf("reports = %+v, want one unknown report", svc.reports)
		}
		assertNoTempFiles(t, dir)
		if _, ok := printer.Journal.Lookup("job-part"); ok {
			t.Error("journal entry was left behind")
		}
		logger.Close()
		assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-part-3.tmp", "private content", dir)
	})
}

func TestRecoveryReportedJournalResendsReport(t *testing.T) {
	pdf := readFixture(t, "one-page-classic.pdf")
	opts := protocol.Options{Copies: 1, Color: true, Duplex: true, Paper: protocol.PaperA4}
	dir := t.TempDir()
	job := makeTestJob(pdf, "job-4f2a", opts)
	eventPages := 2
	const detail = "Printed, but the printer reported a different page count."
	j := NewJournal(filepath.Join(dir, "journal.json"))
	if err := j.Put(journalEntry{
		JobID:        job.JobID,
		Attempt:      1,
		State:        journalStateReported,
		Job:          &job,
		PagesPrinted: 2,
		EventPages:   &eventPages,
		Result:       protocol.ResultPrinted,
		Detail:       detail,
	}); err != nil {
		t.Fatalf("Put() error = %v", err)
	}

	svc := &fakeJobService{pdf: pdf, state: protocol.StatePrinting}
	drv := &fakeDriverVersion{version: 3}
	sp := &fakeSpooler{}
	ev := &fakeEventLog{}
	logger, logPath := testLogger(t, dir, recoveryTestToken)
	printer := newTestPrinter(svc, dir, drv, sp, ev)
	printer.Logger = logger
	printer.Recover(context.Background())

	if sp.calls != 0 {
		t.Errorf("spooler calls = %d, want 0", sp.calls)
	}
	if len(svc.reports) != 1 {
		t.Fatalf("reports = %d, want 1", len(svc.reports))
	}
	rep := svc.reports[0]
	const wantDetail = "Printed on the configured printer."
	if rep.Result != protocol.ResultPrinted || rep.PagesPrinted != 2 || rep.Detail != wantDetail {
		t.Errorf("resent report = %+v, want the stored printed report with detail %q", rep, wantDetail)
	}
	if rep.EventPages != nil {
		t.Errorf("resent report event_pages = %v, want nil", rep.EventPages)
	}
	assertNoTempFiles(t, dir)
	if _, ok := printer.Journal.Lookup(job.JobID); ok {
		t.Error("journal entry was left behind after the confirmed resend")
	}
	logger.Close()
	assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-", ".tmp", dir)
}

func TestDamagedJournalBlocksProcessJob(t *testing.T) {
	pdf := readFixture(t, "one-page-classic.pdf")
	opts := protocol.Options{Copies: 1, Color: true, Duplex: true, Paper: protocol.PaperA4}
	job := makeTestJob(pdf, "job-4f2a", opts)
	partial, err := json.Marshal(journalFile{Entries: []journalEntry{
		{JobID: job.JobID, Attempt: 1, State: journalStateNeverSent, Job: &job},
		{JobID: "job-mystery", Attempt: 1, State: "mystery"},
	}})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	const damagedLine = "journal file is damaged; not printing until an administrator looks at it"
	cases := []struct {
		name string
		data []byte
	}{
		{"corrupt json", []byte(`{"entries":[{"job_id":"job-4f2a","attempt":1,"state":"abo`)},
		{"partial entries", partial},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			journalPath := filepath.Join(dir, "journal.json")
			if err := os.WriteFile(journalPath, tc.data, 0o600); err != nil {
				t.Fatalf("write damaged journal: %v", err)
			}
			svc := &fakeJobService{pdf: pdf, state: protocol.StatePrinting}
			drv := &fakeDriverVersion{version: 3}
			sp := &fakeSpooler{}
			ev := &fakeEventLog{}
			logger, logPath := testLogger(t, dir, recoveryTestToken)
			printer := newTestPrinter(svc, dir, drv, sp, ev)
			printer.Logger = logger
			printer.ReportRetryBase = time.Millisecond
			printer.ReportRetryMax = 5 * time.Millisecond

			printer.ProcessJob(context.Background(), job)

			if sp.calls != 0 {
				t.Errorf("spooler calls = %d, want 0 while the journal is damaged", sp.calls)
			}
			if len(svc.reports) != 1 || svc.reports[0].Result != protocol.ResultUnknown {
				t.Errorf("reports = %+v, want one unknown report", svc.reports)
			}
			kept, err := os.ReadFile(journalPath)
			if err != nil {
				t.Fatalf("damaged journal was removed: %v", err)
			}
			if !bytes.Equal(kept, tc.data) {
				t.Errorf("damaged journal was changed:\n got %q\nwant %q", kept, tc.data)
			}
			logText := readLogFile(t, logPath)
			if !strings.Contains(logText, damagedLine) {
				t.Errorf("log does not record the damaged journal:\n%s", logText)
			}
			assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-", ".tmp", dir)

			// The administrator removes the damaged file; the next offer works.
			if err := os.Remove(journalPath); err != nil {
				t.Fatalf("remove damaged journal: %v", err)
			}
			svc.state = protocol.StatePrinting
			svc.stored = nil
			svc.reports = nil
			svc.reportIDs = nil
			printer.ProcessJob(context.Background(), job)

			if sp.calls != 1 {
				t.Errorf("spooler calls after the journal was cleared = %d, want 1", sp.calls)
			}
			if len(svc.reports) != 1 || svc.reports[0].Result != protocol.ResultPrinted {
				t.Errorf("reports after the journal was cleared = %+v, want one printed report", svc.reports)
			}
			assertNoTempFiles(t, dir)
			if _, ok := printer.Journal.Lookup(job.JobID); ok {
				t.Error("journal entry was left behind after the job printed")
			}
			logger.Close()
		})
	}
}
