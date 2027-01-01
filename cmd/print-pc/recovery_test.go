package main

import (
	"context"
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
		svc := &fakeJobService{pdf: pdf, reportErr: &apiStatusError{status: 409, code: protocol.CodeConflict}}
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
		if _, ok := printer.Journal.Lookup(job.JobID); ok {
			t.Error("journal entry was left behind")
		}
		logger.Close()
		assertLogNoSecrets(t, logPath, recoveryTestToken, "opr-", ".tmp", dir)
	})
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
		printer.Timeout = 100 * time.Millisecond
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

	t.Run("after spool reports unknown", func(t *testing.T) {
		dir := t.TempDir()
		svc := &fakeJobService{pdf: pdf}
		drv := &fakeDriverVersion{version: 3}
		sp := &fakeSpooler{}
		ev := &fakeEventLog{hang: true}
		logger, logPath := testLogger(t, dir, recoveryTestToken)
		printer := newTestPrinter(svc, dir, drv, sp, ev)
		printer.Logger = logger
		printer.Timeout = 100 * time.Millisecond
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
		if len(svc.reports) != 1 {
			t.Fatalf("reports = %d, want 1", len(svc.reports))
		}
		rep := svc.reports[0]
		if rep.Result != protocol.ResultUnknown {
			t.Errorf("result = %q, want unknown", rep.Result)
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
		if err := os.WriteFile(journalPath, []byte(`{"entries":[{"job_id":"job-x","state":"abo`), 0o600); err != nil {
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
		reloaded := NewJournal(journalPath)
		if corrupt, err := reloaded.Load(); err != nil || corrupt {
			t.Errorf("cleared journal Load() = (%v, %v), want false, nil", corrupt, err)
		}
		if len(reloaded.Entries()) != 0 {
			t.Errorf("cleared journal has %d entries, want 0", len(reloaded.Entries()))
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
		if len(printer.Journal.Entries()) != 0 {
			t.Errorf("journal has %d entries after Load(), want 0", len(printer.Journal.Entries()))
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
