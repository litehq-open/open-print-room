package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const (
	maxPDFBytes = 50 << 20

	dataTypeRAW     = "RAW"
	dataTypeXPSPass = "XPS_PASS"
)

// driverVersion reads the configured queue's driver version from the spooler.
// The real Windows implementation calls GetPrinterDriver; tests use a fake.
type driverVersion interface {
	DriverVersion(queue string) (uint32, error)
}

// spooler sends the final bytes to a print queue. The fake in tests records
// calls and bytes so the exact data sent can be checked.
type spooler interface {
	Spool(queue, docName, dataType string, data []byte) error
}

// eventLog reads page counts from the Windows print service event log.
type eventLog interface {
	Enable(ctx context.Context) error
	PagesForJob(ctx context.Context, docName string) (*int, error)
}

// jobService is the part of Client that JobPrinter needs. Tests use a fake so
// no socket is opened.
type jobService interface {
	DownloadFile(ctx context.Context, jobID string, dst io.Writer) error
	Report(ctx context.Context, jobID string, report protocol.Report) error
}

// JobPrinter downloads one claimed job, verifies it, sends it to the spooler
// with the PJL head and reports the result once.
type JobPrinter struct {
	Client  jobService
	Logger  *Logger
	Queue   string
	TempDir string
	Driver  driverVersion
	Spooler spooler
	Events  eventLog
}

// dataTypeForDriverVersion maps the spooler's driver version to the measured
// data type: version 3 takes RAW, version 4 takes XPS_PASS. Any other version
// is refused rather than guessed.
func dataTypeForDriverVersion(version uint32) (string, error) {
	switch version {
	case 3:
		return dataTypeRAW, nil
	case 4:
		return dataTypeXPSPass, nil
	default:
		return "", fmt.Errorf("printer driver version %d is not supported", version)
	}
}

// ProcessJob prints one claimed job and sends the one report for it. The
// report itself is not retried here; that is the next ticket.
func (p *JobPrinter) ProcessJob(ctx context.Context, job protocol.Job) {
	report := p.printJob(ctx, job)

	eventText := "null"
	if report.EventPages != nil {
		eventText = strconv.Itoa(*report.EventPages)
	}
	p.logInfo(fmt.Sprintf(
		"job finished job_id=%s result=%s pages_printed=%d event_pages=%s",
		job.JobID, report.Result, report.PagesPrinted, eventText,
	))

	if p.Client == nil {
		return
	}
	if err := p.Client.Report(ctx, job.JobID, report); err != nil {
		p.logWarn("report failed job_id=" + job.JobID + ": " + err.Error())
	}
}

func (p *JobPrinter) printJob(ctx context.Context, job protocol.Job) protocol.Report {
	failed := func(detail string, pages int) protocol.Report {
		p.logInfo(fmt.Sprintf("job failed job_id=%s pages_printed=%d reason=%s", job.JobID, pages, detail))
		return protocol.Report{
			Result:       protocol.ResultFailed,
			PagesPrinted: pages,
			EventPages:   nil,
			Detail:       detail,
		}
	}

	opts := protocol.Options{
		Paper:  job.Paper,
		Copies: job.Copies,
		Color:  job.Color,
		Duplex: job.Duplex,
	}
	if err := opts.Validate(); err != nil {
		return failed("The job options are not valid.", 0)
	}
	if job.Size <= 0 || job.Size > maxPDFBytes || strings.TrimSpace(job.SHA256) == "" {
		return failed("The job file details are not valid.", 0)
	}
	if p.TempDir == "" {
		return failed("The print PC could not prepare the job file.", 0)
	}
	if p.Driver == nil || p.Spooler == nil {
		return failed("The print PC cannot reach the printer.", 0)
	}
	if err := os.MkdirAll(p.TempDir, 0o700); err != nil {
		return failed("The print PC could not prepare the job file.", 0)
	}

	pdf, failure := p.fetchPDF(ctx, job)
	if failure != "" {
		return failed(failure, 0)
	}

	pageCount, err := protocol.CountPages(pdf)
	if err != nil {
		return failed("The PDF cannot be read.", 0)
	}
	pagesPrinted := pageCount * job.Copies

	head, err := protocol.BuildPJLHead(opts)
	if err != nil {
		return failed("The job options are not valid.", 0)
	}
	data := make([]byte, 0, len(head)+len(pdf))
	data = append(data, head...)
	data = append(data, pdf...)

	version, err := p.Driver.DriverVersion(p.Queue)
	if err != nil {
		return failed("The printer driver version could not be read.", pagesPrinted)
	}
	dataType, err := dataTypeForDriverVersion(version)
	if err != nil {
		return failed("The printer driver version is not supported.", pagesPrinted)
	}

	if err := p.Spooler.Spool(p.Queue, job.JobID, dataType, data); err != nil {
		return failed("The job could not be sent to the printer.", pagesPrinted)
	}

	var eventPages *int
	if p.Events != nil {
		eventPages, err = p.Events.PagesForJob(ctx, job.JobID)
		if err != nil {
			eventPages = nil
			p.logInfo("event 307 was not readable job_id=" + job.JobID)
		}
	}

	detail := "Printed on the configured printer."
	if eventPages != nil && *eventPages != pagesPrinted {
		detail = "Printed, but the printer reported a different page count."
		p.logInfo(fmt.Sprintf(
			"page count differs job_id=%s pages_printed=%d event_pages=%d",
			job.JobID, pagesPrinted, *eventPages,
		))
	}
	return protocol.Report{
		Result:       protocol.ResultPrinted,
		PagesPrinted: pagesPrinted,
		EventPages:   eventPages,
		Detail:       detail,
	}
}

// fetchPDF streams the job file to a private random temp file in TempDir,
// checks the size and sha256 from the claim, and reads it back. The temp file
// is deleted on every exit path.
func (p *JobPrinter) fetchPDF(ctx context.Context, job protocol.Job) ([]byte, string) {
	if p.Client == nil {
		return nil, "The print PC cannot reach the service."
	}
	tmp, err := os.CreateTemp(p.TempDir, "opr-*.tmp")
	if err != nil {
		return nil, "The print PC could not prepare the job file."
	}
	name := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(name)
	}()

	lw := &limitWriter{w: tmp, remaining: maxPDFBytes + 1}
	if err := p.Client.DownloadFile(ctx, job.JobID, lw); err != nil {
		return nil, "The job file could not be downloaded."
	}
	if err := tmp.Close(); err != nil {
		return nil, "The print PC could not prepare the job file."
	}

	pdf, err := os.ReadFile(name)
	if err != nil {
		return nil, "The print PC could not read the job file."
	}
	if int64(len(pdf)) != job.Size {
		return nil, "The job file did not match the job details."
	}
	sum := sha256.Sum256(pdf)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), strings.TrimSpace(job.SHA256)) {
		return nil, "The job file did not match the job details."
	}
	return pdf, ""
}

type limitWriter struct {
	w         io.Writer
	remaining int64
}

var errFileTooLarge = errors.New("file is too large")

func (l *limitWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > l.remaining {
		return 0, errFileTooLarge
	}
	n, err := l.w.Write(p)
	l.remaining -= int64(n)
	return n, err
}

func (p *JobPrinter) logInfo(msg string) {
	if p.Logger != nil {
		p.Logger.Info(msg)
	}
}

func (p *JobPrinter) logWarn(msg string) {
	if p.Logger != nil {
		p.Logger.Warn(msg)
	}
}
