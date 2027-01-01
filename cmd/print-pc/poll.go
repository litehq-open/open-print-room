package main

import (
	"context"
	"fmt"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

// Poller long-polls the print service for jobs and sends heartbeats. It
// reconnects with exponential backoff after any request error.
type Poller struct {
	Client      *Client
	Logger      *Logger
	WaitSeconds int
	BackoffBase time.Duration
	BackoffMax  time.Duration
	// OnJob is called for each claimed job. It is used by tests to observe
	// claims without reading the log.
	OnJob func(protocol.Job)
	// Handle prints a claimed job. When nil, the poller only records the
	// claim, which keeps the poll tests independent of printing.
	Handle func(context.Context, protocol.Job)
}

// Run polls until ctx is cancelled. A cancelled context is a clean stop and
// returns nil.
func (p *Poller) Run(ctx context.Context) error {
	base := p.BackoffBase
	if base <= 0 {
		base = time.Second
	}
	maxBackoff := p.BackoffMax
	if maxBackoff < base {
		maxBackoff = base
	}
	backoff := base

	for {
		if ctx.Err() != nil {
			return nil
		}
		err := p.cycle(ctx)
		if err == nil {
			backoff = base
			continue
		}
		if ctx.Err() != nil {
			return nil
		}
		if p.Logger != nil {
			p.Logger.Warn("request failed: " + err.Error())
		}
		if !sleepContext(ctx, backoff) {
			return nil
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (p *Poller) cycle(ctx context.Context) error {
	if err := p.Client.Heartbeat(ctx); err != nil {
		return fmt.Errorf("heartbeat: %w", err)
	}
	job, err := p.Client.Claim(ctx, p.WaitSeconds)
	if err != nil {
		return fmt.Errorf("claim: %w", err)
	}
	if job != nil {
		p.handleJob(ctx, *job)
	}
	return nil
}

// handleJob records the claim and hands the job to the printer when one is
// wired. The log line carries the opaque job id and counts only, never a file
// name or file contents.
func (p *Poller) handleJob(ctx context.Context, job protocol.Job) {
	if p.Logger != nil {
		p.Logger.Info(fmt.Sprintf(
			"job claimed job_id=%s printer_id=%s pages=%d copies=%d",
			job.JobID, job.PrinterID, job.Pages, job.Copies,
		))
	}
	if p.OnJob != nil {
		p.OnJob(job)
	}
	if p.Handle != nil {
		p.Handle(ctx, job)
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
