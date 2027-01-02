// Package protocol holds the message shapes, option rules and helpers shared
// by the print service, the print PC and the pretend system. It follows
// guide/protocol.md and uses the standard library only.
package protocol

import (
	"errors"
	"fmt"
)

// PassVersion is the protocol version carried by member passes.
const PassVersion = 1

// Job states. See section 4.6 of the protocol guide.
const (
	StateQueued   State = "queued"
	StateOffered  State = "offered"
	StatePrinting State = "printing"
	StatePrinted  State = "printed"
	StateFailed   State = "failed"
	StateUnknown  State = "unknown"
	StateExpired  State = "expired"
)

// Report results. A print PC reports one of these.
const (
	ResultPrinted = "printed"
	ResultFailed  = "failed"
	ResultUnknown = "unknown"
)

// Paper sizes.
const (
	PaperA4 = "A4"
	PaperA3 = "A3"
)

// MaxCopies is the largest number of copies a job may ask for.
const MaxCopies = 99

// Error codes used in API error bodies. See section 1.4 of the guide.
const (
	CodeBadRequest       = "bad_request"
	CodeUnauthorized     = "unauthorized"
	CodeForbidden        = "forbidden"
	CodeNotFound         = "not_found"
	CodeMethodNotAllowed = "method_not_allowed"
	CodeConflict         = "conflict"
	CodeGone             = "gone"
	CodePayloadTooLarge  = "payload_too_large"
	CodeUnprocessable    = "unprocessable"
	CodeInternalError    = "internal_error"
)

// State is the state of a job.
type State string

// Valid reports whether s is one of the seven job states.
func (s State) Valid() bool {
	switch s {
	case StateQueued, StateOffered, StatePrinting, StatePrinted,
		StateFailed, StateUnknown, StateExpired:
		return true
	}
	return false
}

// Options are the print options for one job. Each value comes from a fixed
// list so that nothing from outside can reach a printer command.
type Options struct {
	Paper         string `json:"paper"`
	Copies        int    `json:"copies"`
	Color         bool   `json:"color"`
	Duplex        bool   `json:"duplex"`
	DuplexBinding string `json:"duplex_binding,omitempty"`
}

// Validate checks the option values.
func (o Options) Validate() error {
	if o.Paper != PaperA4 && o.Paper != PaperA3 {
		return errors.New("paper must be A4 or A3")
	}
	if o.Copies < 1 || o.Copies > MaxCopies {
		return fmt.Errorf("copies must be between 1 and %d", MaxCopies)
	}
	if o.DuplexBinding != "" && o.DuplexBinding != "long-edge" && o.DuplexBinding != "short-edge" {
		return errors.New("duplex binding must be long-edge or short-edge")
	}
	if !o.Duplex && o.DuplexBinding == "short-edge" {
		return errors.New("short-edge binding requires duplex")
	}
	return nil
}

// Job is the job offer returned by POST /print-pc/v1/claim.
type Job struct {
	JobID         string `json:"job_id"`
	PrinterID     string `json:"printer_id"`
	Pages         int    `json:"pages"`
	Copies        int    `json:"copies"`
	Color         bool   `json:"color"`
	Duplex        bool   `json:"duplex"`
	DuplexBinding string `json:"duplex_binding,omitempty"`
	Paper         string `json:"paper"`
	Size          int64  `json:"size"`
	SHA256        string `json:"sha256"`
}

// ClaimRequest is the body of POST /print-pc/v1/claim.
type ClaimRequest struct {
	PrintPC     string `json:"print_pc"`
	WaitSeconds int    `json:"wait_seconds"`
}

// Report is the body of POST /print-pc/v1/jobs/{job_id}/report.
type Report struct {
	Result       string `json:"result"`
	PagesPrinted int    `json:"pages_printed"`
	EventPages   *int   `json:"event_pages"`
	Detail       string `json:"detail"`
}

// ReportResult is the response to a report, stored for the job.
type ReportResult struct {
	JobID        string `json:"job_id"`
	Result       string `json:"result"`
	PagesPrinted int    `json:"pages_printed"`
	EventPages   *int   `json:"event_pages"`
	Mismatch     bool   `json:"mismatch"`
}

// JobState is the response to GET /print-pc/v1/jobs/{job_id}/state.
type JobState struct {
	JobID string `json:"job_id"`
	State State  `json:"state"`
}

// HeartbeatRequest is the body of POST /print-pc/v1/heartbeat.
type HeartbeatRequest struct {
	PrintPC string `json:"print_pc"`
	Version string `json:"version"`
}

// Heartbeat is the response to a heartbeat.
type Heartbeat struct {
	PrintPC string `json:"print_pc"`
	OK      bool   `json:"ok"`
}

// Person is a person number. Never a name or an email.
type Person struct {
	Person  string `json:"person"`
	Company string `json:"company"`
}

// Printer describes a printer a connected system may offer.
type Printer struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Paper     []string `json:"paper"`
	Color     bool     `json:"color"`
	Duplex    bool     `json:"duplex"`
	PDFDirect bool     `json:"pdf_direct"`
}

// PageCount is one person's printed total for a period.
type PageCount struct {
	Person string `json:"person"`
	Pages  int    `json:"pages"`
	Jobs   int    `json:"jobs"`
}

// ErrorBody is the "error" object inside an API error body.
type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Error is the API error body: {"error":{"code":"...","message":"..."}}.
type Error struct {
	Error ErrorBody `json:"error"`
}

// NewError builds an API error body with a plain-word message.
func NewError(code, message string) Error {
	return Error{Error: ErrorBody{Code: code, Message: message}}
}
