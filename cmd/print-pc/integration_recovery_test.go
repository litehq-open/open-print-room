package main

import (
	"context"
	"crypto/x509"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func startFakeServiceFault(t *testing.T, bin, addr, certPath, keyPath, token, fault string, pool *x509.CertPool) *fakeService {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	var lastLog string
	for {
		fs := &fakeService{addr: addr, token: token, pool: pool, out: &lockedBuffer{}}
		cmd := exec.Command(bin,
			"-mode=print-service",
			"-addr="+addr,
			"-token="+token,
			"-fault="+fault,
			"-cert="+certPath,
			"-key="+keyPath,
		)
		cmd.Stdout = fs.out
		cmd.Stderr = fs.out
		if err := cmd.Start(); err == nil {
			fs.cmd = cmd
			if fs.waitReady(1500 * time.Millisecond) {
				t.Cleanup(func() { fs.stop() })
				return fs
			}
			lastLog = fs.stop()
		} else {
			lastLog = err.Error()
		}
		if time.Now().After(deadline) {
			t.Fatalf("pretend-system did not start on %s: %s", addr, lastLog)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func integrationPrinter(t *testing.T, addr, certPath, workDir string, sp *fakeSpooler, logger *Logger) (*Client, *JobPrinter) {
	t.Helper()
	cfg := testConfig(addr, pollTestToken, certPath, workDir)
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	t.Cleanup(client.Close)
	printer := &JobPrinter{
		Client:          client,
		Logger:          logger,
		Queue:           "Harbour Front",
		TempDir:         workDir,
		Driver:          &fakeDriverVersion{version: 3},
		Spooler:         sp,
		Events:          &fakeEventLog{},
		Journal:         NewJournal(filepath.Join(workDir, "journal.json")),
		Timeout:         5 * time.Second,
		ReportRetryBase: 5 * time.Millisecond,
		ReportRetryMax:  25 * time.Millisecond,
		StateRetryBase:  5 * time.Millisecond,
		StateRetryMax:   25 * time.Millisecond,
	}
	return client, printer
}

// crashOnReportErrorService simulates the process dying as soon as the
// connection carrying a report is lost.
type crashOnReportErrorService struct {
	inner    jobService
	panicked bool
}

func (s *crashOnReportErrorService) DownloadFile(ctx context.Context, jobID string, dst io.Writer) error {
	return s.inner.DownloadFile(ctx, jobID, dst)
}

func (s *crashOnReportErrorService) JobState(ctx context.Context, jobID string) (protocol.State, error) {
	return s.inner.JobState(ctx, jobID)
}

func (s *crashOnReportErrorService) Report(ctx context.Context, jobID string, report protocol.Report) error {
	err := s.inner.Report(ctx, jobID, report)
	if err != nil && !s.panicked {
		s.panicked = true
		panic(simulatedCrash{point: "report_dropped"})
	}
	return err
}

func TestPretendDropReportRestartDoesNotRespoll(t *testing.T) {
	bin := buildPretendSystem(t)
	certPath, keyPath, pool := writeTestCert(t)
	addr := freeAddr(t)
	fake := startFakeServiceFault(t, bin, addr, certPath, keyPath, pollTestToken, "drop-report", pool)
	want := enqueueFake(t, fake, 1)

	workDir := t.TempDir()
	const plantedName = "harbour-confidential-7f3a.pdf"
	const marker = "harbour private page body"
	if err := os.WriteFile(filepath.Join(workDir, plantedName), []byte(marker), 0o600); err != nil {
		t.Fatalf("write planted file: %v", err)
	}
	logger, logPath := testLogger(t, workDir, pollTestToken)
	sp := &fakeSpooler{}
	client, printer := integrationPrinter(t, addr, certPath, workDir, sp, logger)
	printer.Client = &crashOnReportErrorService{inner: client}

	job, err := client.Claim(context.Background(), 0)
	if err != nil || job == nil {
		t.Fatalf("Claim() = (%v, %v), want a job", job, err)
	}
	if job.JobID != want.JobID {
		t.Fatalf("claimed job = %q, want %q", job.JobID, want.JobID)
	}

	point, crashed := runCrash(func() {
		printer.ProcessJob(context.Background(), *job)
	})
	if !crashed || point != "report_dropped" {
		t.Fatalf("crash = (%q, %v), want the dropped report", point, crashed)
	}
	if sp.calls != 1 {
		t.Fatalf("spooler calls = %d, want 1", sp.calls)
	}

	// Restart with a fresh printer, the same journal and the same temp folder.
	_, restart := integrationPrinter(t, addr, certPath, workDir, sp, logger)
	restart.Recover(context.Background())

	if sp.calls != 1 {
		t.Errorf("spooler calls after restart = %d, want 1", sp.calls)
	}
	state, err := client.JobState(context.Background(), job.JobID)
	if err != nil || state != protocol.StatePrinted {
		t.Errorf("service state = (%q, %v), want printed", state, err)
	}
	assertNoTempFiles(t, workDir)
	if _, ok := restart.Journal.Lookup(job.JobID); ok {
		t.Error("journal entry was left behind")
	}
	if _, err := os.Stat(filepath.Join(workDir, plantedName)); err != nil {
		t.Errorf("planted private file was removed: %v", err)
	}
	logger.Close()
	assertLogNoSecrets(t, logPath, pollTestToken, plantedName, marker, workDir, "opr-", ".tmp")
}

func TestPretendDuplicateOfferRefused(t *testing.T) {
	bin := buildPretendSystem(t)
	certPath, keyPath, pool := writeTestCert(t)
	addr := freeAddr(t)
	fake := startFakeServiceFault(t, bin, addr, certPath, keyPath, pollTestToken, "duplicate-offer", pool)
	enqueueFake(t, fake, 1)

	workDir := t.TempDir()
	logger, logPath := testLogger(t, workDir, pollTestToken)
	sp := &fakeSpooler{}
	client, printer := integrationPrinter(t, addr, certPath, workDir, sp, logger)

	first, err := client.Claim(context.Background(), 0)
	if err != nil || first == nil {
		t.Fatalf("first Claim() = (%v, %v), want a job", first, err)
	}
	printer.ProcessJob(context.Background(), *first)
	if sp.calls != 1 {
		t.Fatalf("spooler calls after first offer = %d, want 1", sp.calls)
	}

	second, err := client.Claim(context.Background(), 0)
	if err != nil || second == nil {
		t.Fatalf("second Claim() = (%v, %v), want the duplicate offer", second, err)
	}
	if second.JobID != first.JobID {
		t.Fatalf("duplicate offer job = %q, want %q", second.JobID, first.JobID)
	}
	printer.ProcessJob(context.Background(), *second)

	if sp.calls != 1 {
		t.Errorf("spooler calls = %d, want 1", sp.calls)
	}
	assertNoTempFiles(t, workDir)
	if _, ok := printer.Journal.Lookup(first.JobID); ok {
		t.Error("journal entry was left behind")
	}
	logger.Close()
	assertLogNoSecrets(t, logPath, pollTestToken, workDir, "opr-", ".tmp")
}

func TestPretendStateUnknownNotSpooled(t *testing.T) {
	bin := buildPretendSystem(t)
	certPath, keyPath, pool := writeTestCert(t)
	addr := freeAddr(t)
	fake := startFakeServiceFault(t, bin, addr, certPath, keyPath, pollTestToken, "state-unknown", pool)
	enqueueFake(t, fake, 1)

	workDir := t.TempDir()
	logger, logPath := testLogger(t, workDir, pollTestToken)
	sp := &fakeSpooler{}
	client, printer := integrationPrinter(t, addr, certPath, workDir, sp, logger)

	job, err := client.Claim(context.Background(), 0)
	if err != nil || job == nil {
		t.Fatalf("Claim() = (%v, %v), want a job", job, err)
	}
	printer.ProcessJob(context.Background(), *job)

	if sp.calls != 0 {
		t.Errorf("spooler calls = %d, want 0", sp.calls)
	}
	assertNoTempFiles(t, workDir)
	if _, ok := printer.Journal.Lookup(job.JobID); ok {
		t.Error("journal entry was left behind")
	}
	logger.Close()
	assertLogNoSecrets(t, logPath, pollTestToken, workDir, "opr-", ".tmp")
}
