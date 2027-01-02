package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const (
	maxPDFBytes = 50 << 20

	dataTypeRAW     = "RAW"
	dataTypeXPSPass = "XPS_PASS"

	defaultJobTimeout = 30 * time.Minute
	defaultRetryBase  = time.Second
	defaultRetryMax   = 30 * time.Second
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
	// Enable switches the print service operational log on and reports
	// whether it actually switched it on (false when it was already on).
	Enable(ctx context.Context) (bool, error)
	PagesForJob(ctx context.Context, docName string) (*int, error)
}

// jobService is the part of Client that JobPrinter needs. Tests use a fake so
// no socket is opened.
type jobService interface {
	DownloadFile(ctx context.Context, jobID string, dst io.Writer) error
	Report(ctx context.Context, jobID string, report protocol.Report) error
	JobState(ctx context.Context, jobID string) (protocol.State, error)
}

// JobPrinter downloads one claimed job, verifies it, sends it to the spooler
// with the PJL head and reports the result once. A local journal makes sure a
// job is never sent to the spooler twice, even after a crash or a restart.
type JobPrinter struct {
	Client  jobService
	Logger  *Logger
	Queue   string
	TempDir string
	Driver  driverVersion
	Spooler spooler
	Events  eventLog
	Journal *Journal
	// Timeout bounds one job's print phase. Zero means 30 minutes.
	Timeout time.Duration
	// Retry settings are short in tests. Zero means one second doubling to
	// thirty seconds.
	ReportRetryBase time.Duration
	ReportRetryMax  time.Duration
	StateRetryBase  time.Duration
	StateRetryMax   time.Duration
	// crashAt lets tests stop the process at a named boundary. It is never set
	// in production.
	crashAt func(point string) bool
}

// simulatedCrash is the panic value used by tests to simulate a power loss at
// a journal or spool boundary.
type simulatedCrash struct {
	point string
}

func (p *JobPrinter) maybeCrash(point string) {
	if p.crashAt != nil && p.crashAt(point) {
		panic(simulatedCrash{point: point})
	}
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

func (p *JobPrinter) jobTimeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return defaultJobTimeout
}

func (p *JobPrinter) reportRetryBase() time.Duration {
	if p.ReportRetryBase > 0 {
		return p.ReportRetryBase
	}
	return defaultRetryBase
}

func (p *JobPrinter) reportRetryMax() time.Duration {
	if p.ReportRetryMax > 0 {
		return p.ReportRetryMax
	}
	return defaultRetryMax
}

func (p *JobPrinter) stateRetryBase() time.Duration {
	if p.StateRetryBase > 0 {
		return p.StateRetryBase
	}
	return defaultRetryBase
}

func (p *JobPrinter) stateRetryMax() time.Duration {
	if p.StateRetryMax > 0 {
		return p.StateRetryMax
	}
	return defaultRetryMax
}

func nextBackoff(current, max time.Duration) time.Duration {
	if max < current {
		max = current
	}
	next := current * 2
	if next > max {
		next = max
	}
	return next
}

func (p *JobPrinter) ensureJournal() *Journal {
	if p.Journal != nil {
		return p.Journal
	}
	if p.TempDir == "" {
		return nil
	}
	p.Journal = NewJournal(filepath.Join(p.TempDir, "journal.json"))
	return p.Journal
}

// Recover cleans orphan job files and handles every unfinished job in the
// journal before the poller starts. Before acting on a job it asks the service
// for the job state. A damaged journal is kept and no job is acted on until an
// administrator fixes or removes it.
func (p *JobPrinter) Recover(ctx context.Context) {
	journal := p.ensureJournal()
	if journal == nil {
		return
	}
	if _, err := journal.Load(); err != nil {
		p.logWarn("journal could not be read")
	}
	if journal.Damaged() {
		p.logWarn("journal file is damaged; not printing until an administrator looks at it")
	}
	p.cleanupOrphans()
	if journal.Damaged() || p.Client == nil {
		return
	}
	for _, entry := range journal.Entries() {
		if ctx.Err() != nil {
			return
		}
		p.recoverEntry(ctx, entry)
	}
}

func (p *JobPrinter) recoverEntry(ctx context.Context, entry journalEntry) {
	jobCtx, cancel := context.WithTimeout(ctx, p.jobTimeout())
	defer cancel()

	state, err := p.queryState(jobCtx, entry.JobID)
	if err != nil {
		p.handleStateError(ctx, jobCtx, entry.JobID, entry, err)
		return
	}
	job := protocol.Job{JobID: entry.JobID}
	if entry.Job != nil {
		job = *entry.Job
	}
	p.actOnState(jobCtx, ctx, job, entry, state)
}

// ProcessJob prints one claimed job and sends the one report for it. It asks
// the service for the job state first so a duplicate offer is refused.
func (p *JobPrinter) ProcessJob(ctx context.Context, job protocol.Job) {
	journal := p.ensureJournal()
	if journal == nil {
		p.logWarn("job could not be recorded job_id=" + job.JobID)
		return
	}
	if _, err := journal.EnsureLoaded(); err != nil {
		p.logWarn("journal could not be read job_id=" + job.JobID)
	}
	if journal.Damaged() {
		p.logWarn("journal file is damaged; not printing until an administrator looks at it")
		p.reportJournalDamaged(ctx, job.JobID)
		return
	}
	entry, ok := journal.Lookup(job.JobID)
	if !ok {
		offer := job
		entry = journalEntry{
			JobID:   job.JobID,
			Attempt: 1,
			State:   journalStateNeverSent,
			Job:     &offer,
		}
		if err := journal.Put(entry); err != nil {
			p.logWarn("journal could not be written job_id=" + job.JobID)
			p.reportWithoutJournal(ctx, job.JobID, "The print PC could not record the job safely.")
			return
		}
	}
	if p.Client == nil {
		p.logWarn("service is not configured job_id=" + job.JobID)
		return
	}

	jobCtx, cancel := context.WithTimeout(ctx, p.jobTimeout())
	defer cancel()

	state, err := p.queryState(jobCtx, job.JobID)
	if err != nil {
		p.handleStateError(ctx, jobCtx, job.JobID, entry, err)
		return
	}
	p.actOnState(jobCtx, ctx, job, entry, state)
}

func (p *JobPrinter) queryState(ctx context.Context, jobID string) (protocol.State, error) {
	backoff := p.stateRetryBase()
	maxBackoff := p.stateRetryMax()
	if maxBackoff < backoff {
		maxBackoff = backoff
	}
	for {
		state, err := p.Client.JobState(ctx, jobID)
		if err == nil {
			return state, nil
		}
		if isPermanentAPIError(err) {
			return "", err
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		p.logWarn("job state request failed job_id=" + jobID + ": " + err.Error())
		if !sleepContext(ctx, backoff) {
			return "", ctx.Err()
		}
		backoff = nextBackoff(backoff, maxBackoff)
	}
}

func (p *JobPrinter) handleStateError(parentCtx, jobCtx context.Context, jobID string, entry journalEntry, err error) {
	if status, ok := statusCode(err); ok && status == 404 {
		p.logInfo("job is not known to the service job_id=" + jobID + " action=cleaned_up")
		p.cleanupEntry(jobID, entry.TempFile)
		return
	}
	if isPermanentAPIError(err) {
		p.logWarn("job state was refused job_id=" + jobID + ": " + err.Error())
		return
	}
	if parentCtx.Err() != nil {
		p.logWarn("job state was not read before stop job_id=" + jobID)
		return
	}
	if jobCtx.Err() != nil {
		switch entry.State {
		case journalStateAboutToSend, journalStateSent:
			p.reportUnknown(parentCtx, jobID, entry)
		case journalStateReported:
			p.resendReport(parentCtx, jobID, entry)
		default:
			p.failNeverSent(parentCtx, jobID, entry, "The job ran out of time before it was sent to the printer.", 0, "")
		}
		return
	}
	p.logWarn("job state could not be read job_id=" + jobID + ": " + err.Error())
}

// actOnState applies the lost-connection rules to the service's answer.
func (p *JobPrinter) actOnState(jobCtx, parentCtx context.Context, job protocol.Job, entry journalEntry, state protocol.State) {
	switch state {
	case protocol.StatePrinted:
		p.logInfo("job already printed job_id=" + job.JobID + " action=cleaned_up")
		p.cleanupEntry(job.JobID, entry.TempFile)
	case protocol.StateFailed:
		p.logInfo("job already failed job_id=" + job.JobID + " action=cleaned_up")
		p.cleanupEntry(job.JobID, entry.TempFile)
	case protocol.StateExpired:
		p.logInfo("job expired job_id=" + job.JobID + " action=cleaned_up")
		p.cleanupEntry(job.JobID, entry.TempFile)
	case protocol.StateUnknown:
		p.logInfo("job outcome is unknown job_id=" + job.JobID + " action=left_to_member")
		p.cleanupEntry(job.JobID, entry.TempFile)
	case protocol.StateQueued, protocol.StateOffered, protocol.StatePrinting:
		switch entry.State {
		case journalStateNeverSent:
			if entry.Job == nil {
				p.cleanupEntry(job.JobID, entry.TempFile)
				return
			}
			p.printAndReport(jobCtx, parentCtx, *entry.Job, entry)
		case journalStateAboutToSend, journalStateSent:
			p.reportUnknown(parentCtx, job.JobID, entry)
		case journalStateReported:
			p.resendReport(parentCtx, job.JobID, entry)
		default:
			p.cleanupEntry(job.JobID, entry.TempFile)
		}
	default:
		p.logWarn("job has an unexpected state job_id=" + job.JobID)
		p.cleanupEntry(job.JobID, entry.TempFile)
	}
}

func (p *JobPrinter) printAndReport(jobCtx, parentCtx context.Context, job protocol.Job, entry journalEntry) {
	journal := p.ensureJournal()
	if journal == nil {
		return
	}
	failed := func(detail string, pages int, tempBase string) {
		p.failNeverSent(parentCtx, job.JobID, entry, detail, pages, tempBase)
	}

	opts := protocol.Options{
		Paper:         job.Paper,
		Copies:        job.Copies,
		Color:         job.Color,
		Duplex:        job.Duplex,
		DuplexBinding: job.DuplexBinding,
	}
	if err := opts.Validate(); err != nil {
		failed("The job options are not valid.", 0, "")
		return
	}
	if job.Size <= 0 || job.Size > maxPDFBytes || strings.TrimSpace(job.SHA256) == "" {
		failed("The job file details are not valid.", 0, "")
		return
	}
	if p.TempDir == "" {
		failed("The print PC could not prepare the job file.", 0, "")
		return
	}
	if p.Driver == nil || p.Spooler == nil {
		failed("The print PC cannot reach the printer.", 0, "")
		return
	}
	if err := os.MkdirAll(p.TempDir, 0o700); err != nil {
		failed("The print PC could not prepare the job file.", 0, "")
		return
	}

	tempName, pdf, failure := p.fetchPDF(jobCtx, job)
	if failure != "" {
		if parentCtx.Err() != nil {
			p.logWarn("job stopped before sending job_id=" + job.JobID)
			return
		}
		if jobCtx.Err() != nil {
			failed("The job ran out of time before it was sent to the printer.", 0, "")
			return
		}
		failed(failure, 0, "")
		return
	}
	tempBase := filepath.Base(tempName)

	pageCount, err := protocol.CountPages(pdf)
	if err != nil {
		failed("The PDF cannot be read.", 0, tempBase)
		return
	}
	pagesPrinted := pageCount * job.Copies

	head, err := protocol.BuildPJLHead(opts)
	if err != nil {
		failed("The job options are not valid.", 0, tempBase)
		return
	}
	data := make([]byte, 0, len(head)+len(pdf))
	data = append(data, head...)
	data = append(data, pdf...)

	version, err := p.Driver.DriverVersion(p.Queue)
	if err != nil {
		failed("The printer driver version could not be read.", pagesPrinted, tempBase)
		return
	}
	dataType, err := dataTypeForDriverVersion(version)
	if err != nil {
		failed("The printer driver version is not supported.", pagesPrinted, tempBase)
		return
	}

	if parentCtx.Err() != nil {
		p.removeTemp(tempBase)
		p.logWarn("job stopped before sending job_id=" + job.JobID)
		return
	}

	about := entry
	about.State = journalStateAboutToSend
	about.TempFile = tempBase
	about.PagesPrinted = pagesPrinted
	about.Job = &job
	if err := journal.Put(about); err != nil {
		p.logWarn("journal could not be written job_id=" + job.JobID)
		failed("The print PC could not record the job safely.", pagesPrinted, tempBase)
		return
	}
	p.maybeCrash("about_to_send")

	spoolErr := p.Spooler.Spool(p.Queue, job.JobID, dataType, data)
	p.maybeCrash("after_spool")

	if parentCtx.Err() != nil {
		p.removeTemp(tempBase)
		p.logWarn("job stopped while sending job_id=" + job.JobID)
		return
	}

	if spoolErr != nil {
		sent := about
		sent.State = journalStateSent
		if err := journal.Put(sent); err != nil {
			p.logWarn("journal could not be written job_id=" + job.JobID)
		}
		p.finishReport(parentCtx, job.JobID, tempBase, protocol.Report{
			Result:       protocol.ResultFailed,
			PagesPrinted: pagesPrinted,
			EventPages:   nil,
			Detail:       "The job could not be sent to the printer.",
		})
		return
	}

	sent := about
	sent.State = journalStateSent
	if err := journal.Put(sent); err != nil {
		p.logWarn("journal could not be written job_id=" + job.JobID)
	}
	p.maybeCrash("sent")

	if jobCtx.Err() != nil {
		p.reportUnknownWithDetail(parentCtx, job.JobID, sent, "The print PC ran out of time and cannot tell whether the page came out.")
		return
	}

	var eventPages *int
	if p.Events != nil {
		eventPages, err = p.Events.PagesForJob(jobCtx, job.JobID)
		if err != nil {
			eventPages = nil
			if jobCtx.Err() != nil {
				p.reportUnknownWithDetail(parentCtx, job.JobID, sent, "The print PC ran out of time and cannot tell whether the page came out.")
				return
			}
			p.logInfo("event 307 was not readable job_id=" + job.JobID)
		}
	}
	if parentCtx.Err() != nil {
		p.removeTemp(tempBase)
		p.logWarn("job stopped before report job_id=" + job.JobID)
		return
	}

	detail := "Printed on the configured printer."
	if eventPages != nil && *eventPages != pagesPrinted {
		detail = "Printed, but the printer reported a different page count."
		p.logInfo(fmt.Sprintf(
			"page count differs job_id=%s pages_printed=%d event_pages=%d",
			job.JobID, pagesPrinted, *eventPages,
		))
	}
	p.finishReport(parentCtx, job.JobID, tempBase, protocol.Report{
		Result:       protocol.ResultPrinted,
		PagesPrinted: pagesPrinted,
		EventPages:   eventPages,
		Detail:       detail,
	})
}

// finishReport records the one report, sends it with retry until the service
// confirms it, and only then deletes the job file and the journal entry. If
// the report is not confirmed, the journal entry is kept as reported so a
// later offer resends the same report instead of spooling the job again.
func (p *JobPrinter) finishReport(parentCtx context.Context, jobID, tempBase string, report protocol.Report) {
	journal := p.ensureJournal()
	if journal != nil {
		entry, ok := journal.Lookup(jobID)
		if !ok {
			entry = journalEntry{JobID: jobID, Attempt: 1}
		}
		entry.State = journalStateReported
		entry.TempFile = tempBase
		entry.Result = report.Result
		entry.PagesPrinted = report.PagesPrinted
		entry.EventPages = report.EventPages
		entry.Detail = report.Detail
		if err := journal.Put(entry); err != nil {
			p.logWarn("journal could not be written job_id=" + jobID)
		}
	}

	err := p.reportWithRetry(parentCtx, jobID, report)
	if err != nil {
		p.removeTemp(tempBase)
		if parentCtx.Err() != nil {
			p.logWarn("report was not confirmed before stop job_id=" + jobID)
			return
		}
		p.logWarn("report was refused job_id=" + jobID + ": " + err.Error())
		return
	}

	p.maybeCrash("after_report")
	p.logFinished(jobID, report)
	p.removeTemp(tempBase)
	if journal != nil {
		if err := journal.RemoveJob(jobID); err != nil {
			p.logWarn("journal could not be cleared job_id=" + jobID)
		}
	}
}

func (p *JobPrinter) failNeverSent(parentCtx context.Context, jobID string, entry journalEntry, detail string, pages int, tempBase string) {
	p.removeTemp(tempBase)
	if entry.TempFile != tempBase {
		p.removeTemp(entry.TempFile)
	}
	report := protocol.Report{
		Result:       protocol.ResultFailed,
		PagesPrinted: pages,
		EventPages:   nil,
		Detail:       detail,
	}
	p.logInfo(fmt.Sprintf("job failed job_id=%s pages_printed=%d reason=%s", jobID, pages, detail))
	p.finishReport(parentCtx, jobID, "", report)
}

func (p *JobPrinter) reportWithoutJournal(ctx context.Context, jobID, detail string) {
	if p.Client == nil {
		p.logWarn("report was not sent job_id=" + jobID)
		return
	}
	report := protocol.Report{
		Result:       protocol.ResultFailed,
		PagesPrinted: 0,
		EventPages:   nil,
		Detail:       detail,
	}
	if err := p.reportWithRetry(ctx, jobID, report); err != nil {
		p.logWarn("report was not confirmed job_id=" + jobID + ": " + err.Error())
	}
}

// reportJournalDamaged tells the service that an offered job's outcome is
// unknown because the local journal is damaged, so the job is never printed
// twice.
func (p *JobPrinter) reportJournalDamaged(ctx context.Context, jobID string) {
	if p.Client == nil {
		p.logWarn("report was not sent job_id=" + jobID)
		return
	}
	report := protocol.Report{
		Result:       protocol.ResultUnknown,
		PagesPrinted: 0,
		EventPages:   nil,
		Detail:       "The print PC could not read its job record and cannot tell whether the page came out.",
	}
	if err := p.reportWithRetry(ctx, jobID, report); err != nil {
		p.logWarn("report was not confirmed job_id=" + jobID + ": " + err.Error())
	}
}

func (p *JobPrinter) reportUnknown(parentCtx context.Context, jobID string, entry journalEntry) {
	p.reportUnknownWithDetail(parentCtx, jobID, entry, "The print PC cannot tell whether the page came out.")
}

func (p *JobPrinter) reportUnknownWithDetail(parentCtx context.Context, jobID string, entry journalEntry, detail string) {
	report := protocol.Report{
		Result:       protocol.ResultUnknown,
		PagesPrinted: entry.PagesPrinted,
		EventPages:   nil,
		Detail:       detail,
	}
	p.logInfo(fmt.Sprintf("job outcome unknown job_id=%s pages_printed=%d", jobID, entry.PagesPrinted))
	p.finishReport(parentCtx, jobID, entry.TempFile, report)
}

func (p *JobPrinter) resendReport(ctx context.Context, jobID string, entry journalEntry) {
	result := entry.Result
	switch result {
	case protocol.ResultPrinted, protocol.ResultFailed, protocol.ResultUnknown:
	default:
		result = protocol.ResultUnknown
	}
	detail := entry.Detail
	if detail == "" {
		detail = "The print PC cannot tell whether the page came out."
	}
	report := protocol.Report{
		Result:       result,
		PagesPrinted: entry.PagesPrinted,
		EventPages:   entry.EventPages,
		Detail:       detail,
	}
	err := p.reportWithRetry(ctx, jobID, report)
	if err != nil {
		p.removeTemp(entry.TempFile)
		if ctx.Err() != nil {
			p.logWarn("report was not confirmed before stop job_id=" + jobID)
			return
		}
		p.logWarn("report was refused job_id=" + jobID + ": " + err.Error())
		return
	}
	p.logFinished(jobID, report)
	p.removeTemp(entry.TempFile)
	if journal := p.ensureJournal(); journal != nil {
		if err := journal.RemoveJob(jobID); err != nil {
			p.logWarn("journal could not be cleared job_id=" + jobID)
		}
	}
}

// reportWithRetry sends the same report until the service confirms it. A
// permanent refusal is not retried. A retry always carries the same values.
func (p *JobPrinter) reportWithRetry(ctx context.Context, jobID string, report protocol.Report) error {
	if p.Client == nil {
		return errors.New("service is not configured")
	}
	backoff := p.reportRetryBase()
	maxBackoff := p.reportRetryMax()
	if maxBackoff < backoff {
		maxBackoff = backoff
	}
	for {
		err := p.Client.Report(ctx, jobID, report)
		if err == nil {
			return nil
		}
		if isPermanentAPIError(err) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		p.logWarn("report failed job_id=" + jobID + ": " + err.Error())
		if !sleepContext(ctx, backoff) {
			return ctx.Err()
		}
		backoff = nextBackoff(backoff, maxBackoff)
	}
}

func (p *JobPrinter) cleanupEntry(jobID, tempBase string) {
	p.removeTemp(tempBase)
	if journal := p.ensureJournal(); journal != nil {
		if err := journal.RemoveJob(jobID); err != nil {
			p.logWarn("journal could not be cleared job_id=" + jobID)
		}
	}
}

func (p *JobPrinter) removeTemp(base string) {
	if base == "" || p.TempDir == "" {
		return
	}
	if !isTempName(base) {
		return
	}
	_ = os.Remove(filepath.Join(p.TempDir, base))
}

func isTempName(name string) bool {
	if filepath.Base(name) != name {
		return false
	}
	return strings.HasPrefix(name, "opr-") && strings.HasSuffix(name, ".tmp")
}

// cleanupOrphans deletes job files left in TempDir by a previous run. Only
// files with the job temp name pattern are touched.
func (p *JobPrinter) cleanupOrphans() {
	if p.TempDir == "" {
		return
	}
	entries, err := os.ReadDir(p.TempDir)
	if err != nil {
		return
	}
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		if isTempName(de.Name()) {
			_ = os.Remove(filepath.Join(p.TempDir, de.Name()))
		}
	}
}

func (p *JobPrinter) logFinished(jobID string, report protocol.Report) {
	eventText := "null"
	if report.EventPages != nil {
		eventText = strconv.Itoa(*report.EventPages)
	}
	p.logInfo(fmt.Sprintf(
		"job finished job_id=%s result=%s pages_printed=%d event_pages=%s",
		jobID, report.Result, report.PagesPrinted, eventText,
	))
}

// fetchPDF streams the job file to a private random temp file in TempDir,
// checks the size and sha256 from the claim, and reads it back. On failure the
// temp file is deleted; on success the caller owns it and must delete it.
func (p *JobPrinter) fetchPDF(ctx context.Context, job protocol.Job) (string, []byte, string) {
	if p.Client == nil {
		return "", nil, "The print PC cannot reach the service."
	}
	tmp, err := os.CreateTemp(p.TempDir, "opr-*.tmp")
	if err != nil {
		return "", nil, "The print PC could not prepare the job file."
	}
	name := tmp.Name()
	keep := false
	defer func() {
		_ = tmp.Close()
		if !keep {
			_ = os.Remove(name)
		}
	}()

	lw := &limitWriter{w: tmp, remaining: maxPDFBytes + 1}
	if err := p.Client.DownloadFile(ctx, job.JobID, lw); err != nil {
		return "", nil, "The job file could not be downloaded."
	}
	if err := tmp.Close(); err != nil {
		return "", nil, "The print PC could not prepare the job file."
	}

	pdf, err := os.ReadFile(name)
	if err != nil {
		return "", nil, "The print PC could not read the job file."
	}
	if int64(len(pdf)) != job.Size {
		return "", nil, "The job file did not match the job details."
	}
	sum := sha256.Sum256(pdf)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), strings.TrimSpace(job.SHA256)) {
		return "", nil, "The job file did not match the job details."
	}
	keep = true
	return name, pdf, ""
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
