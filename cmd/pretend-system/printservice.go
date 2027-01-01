package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const (
	printPCID        = "harbour-front-pc"
	printPCPrinter   = "harbour-front"
	slowDownloadWait = 300 * time.Millisecond
	maxPDFSize       = 50 << 20
)

var validFaults = map[string]bool{
	"":                true,
	"drop-report":     true,
	"duplicate-offer": true,
	"500-once":        true,
	"slow-download":   true,
	"state-unknown":   true,
}

type storedReport struct {
	result       string
	pagesPrinted int
	eventPages   *int
	mismatch     bool
}

type fakeJob struct {
	jobID     string
	printerID string
	opts      protocol.Options
	pages     int
	pdf       []byte
	sha256    string
	state     protocol.State
	offeredTo string
	report    *storedReport
}

type printService struct {
	mu           sync.Mutex
	token        string
	printPC      string
	printer      string
	fault        string
	fault500Done bool
	jobs         map[string]*fakeJob
	order        []string
	notify       chan struct{}
	duplicateJob *fakeJob
	slowDelay    time.Duration
}

func newPrintService(token, fault string) (*printService, error) {
	if token == "" {
		return nil, errors.New("print-service needs -token")
	}
	if !validFaults[fault] {
		return nil, errors.New("unknown fault")
	}
	return &printService{
		token:     token,
		printPC:   printPCID,
		printer:   printPCPrinter,
		fault:     fault,
		jobs:      make(map[string]*fakeJob),
		notify:    make(chan struct{}),
		slowDelay: slowDownloadWait,
	}, nil
}

func (s *printService) handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

func (s *printService) setFault(fault string) {
	s.mu.Lock()
	s.fault = fault
	s.mu.Unlock()
}

func (s *printService) authorized(r *http.Request) bool {
	header := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	token := strings.TrimPrefix(header, prefix)
	if token == "" {
		return false
	}
	return protocol.TokensEqual(token, s.token)
}

func (s *printService) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/pretend/v1/jobs" {
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		s.handleEnqueue(w, r)
		return
	}
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, protocol.CodeUnauthorized, "Missing or wrong bearer token.")
		return
	}
	s.mu.Lock()
	once := s.fault == "500-once" && !s.fault500Done
	if once {
		s.fault500Done = true
	}
	s.mu.Unlock()
	if once {
		writeError(w, http.StatusInternalServerError, protocol.CodeInternalError, "Something went wrong.")
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/print-pc/v1/") {
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown path.")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/print-pc/v1/")
	switch {
	case rest == "claim":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		s.handleClaim(w, r)
	case rest == "heartbeat":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		s.handleHeartbeat(w, r)
	case strings.HasPrefix(rest, "jobs/"):
		parts := strings.Split(strings.TrimPrefix(rest, "jobs/"), "/")
		if len(parts) != 2 || parts[0] == "" {
			writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown job.")
			return
		}
		jobID, action := parts[0], parts[1]
		switch action {
		case "file":
			if r.Method != http.MethodGet {
				writeMethodNotAllowed(w)
				return
			}
			s.handleFile(w, r, jobID)
		case "state":
			if r.Method != http.MethodGet {
				writeMethodNotAllowed(w)
				return
			}
			s.handleState(w, r, jobID)
		case "report":
			if r.Method != http.MethodPost {
				writeMethodNotAllowed(w)
				return
			}
			s.handleReport(w, r, jobID)
		default:
			writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown job action.")
		}
	default:
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown path.")
	}
}

type enqueueRequest struct {
	PrinterID string `json:"printer_id"`
	Pages     int    `json:"pages"`
	Copies    int    `json:"copies"`
	Color     bool   `json:"color"`
	Duplex    bool   `json:"duplex"`
	Paper     string `json:"paper"`
	PDFBase64 string `json:"pdf_base64"`
}

func decodePDFBase64(s string) ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

func (s *printService) handleEnqueue(w http.ResponseWriter, r *http.Request) {
	var req enqueueRequest
	if err := decodeJSONLimit(r, &req, maxEnqueueBody); err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The request could not be understood.")
		return
	}
	if req.Copies == 0 {
		req.Copies = 1
	}
	if req.Paper == "" {
		req.Paper = protocol.PaperA4
	}
	opts := protocol.Options{
		Paper:  req.Paper,
		Copies: req.Copies,
		Color:  req.Color,
		Duplex: req.Duplex,
	}
	if err := opts.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The job options are not valid.")
		return
	}
	var pdf []byte
	if req.PDFBase64 != "" {
		b, err := decodePDFBase64(req.PDFBase64)
		if err != nil {
			writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The PDF is not valid base64.")
			return
		}
		pdf = b
	}
	if req.Pages <= 0 {
		if len(pdf) == 0 {
			writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "pages is required when no PDF is given.")
			return
		}
		n, err := protocol.CountPages(pdf)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, protocol.CodeUnprocessable, "The PDF cannot be read.")
			return
		}
		req.Pages = n
	}
	if len(pdf) == 0 {
		if req.Pages > 1000 {
			writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "pages is too large.")
			return
		}
		pdf = makePDF(req.Pages)
	}
	job, err := s.enqueue(req.PrinterID, req.Pages, opts, pdf)
	if err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The job could not be queued.")
		return
	}
	writeJSON(w, http.StatusCreated, job)
}

func (s *printService) enqueue(printerID string, pages int, opts protocol.Options, pdf []byte) (protocol.Job, error) {
	if err := opts.Validate(); err != nil {
		return protocol.Job{}, err
	}
	if pages <= 0 {
		return protocol.Job{}, errors.New("pages must be positive")
	}
	if len(pdf) == 0 || len(pdf) > maxPDFSize {
		return protocol.Job{}, errors.New("invalid PDF size")
	}
	if printerID == "" {
		printerID = s.printer
	}
	id, err := randomJobID()
	if err != nil {
		return protocol.Job{}, err
	}
	sum := sha256.Sum256(pdf)
	cp := append([]byte(nil), pdf...)
	j := &fakeJob{
		jobID:     id,
		printerID: printerID,
		opts:      opts,
		pages:     pages,
		pdf:       cp,
		sha256:    hex.EncodeToString(sum[:]),
		state:     protocol.StateQueued,
	}
	s.mu.Lock()
	s.jobs[id] = j
	s.order = append(s.order, id)
	s.signalLocked()
	s.mu.Unlock()
	return protocol.Job{
		JobID:     id,
		PrinterID: printerID,
		Pages:     pages,
		Copies:    opts.Copies,
		Color:     opts.Color,
		Duplex:    opts.Duplex,
		Paper:     opts.Paper,
		Size:      int64(len(cp)),
		SHA256:    j.sha256,
	}, nil
}

func randomJobID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "job-" + hex.EncodeToString(b[:]), nil
}

func (s *printService) signalLocked() {
	close(s.notify)
	s.notify = make(chan struct{})
}

func (s *printService) snapshotJob(j *fakeJob) *fakeJob {
	cp := *j
	if j.report != nil {
		r := *j.report
		cp.report = &r
	}
	if j.pdf != nil {
		cp.pdf = append([]byte(nil), j.pdf...)
	}
	return &cp
}

func (s *printService) handleClaim(w http.ResponseWriter, r *http.Request) {
	var req protocol.ClaimRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The request could not be understood.")
		return
	}
	if req.PrintPC != s.printPC {
		writeError(w, http.StatusForbidden, protocol.CodeForbidden, "That print PC is not allowed.")
		return
	}
	if req.WaitSeconds < 0 || req.WaitSeconds > 30 {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "wait_seconds must be between 0 and 30.")
		return
	}
	job, ok := s.claimJob(req.WaitSeconds, r)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, protocol.Job{
		JobID:     job.jobID,
		PrinterID: job.printerID,
		Pages:     job.pages,
		Copies:    job.opts.Copies,
		Color:     job.opts.Color,
		Duplex:    job.opts.Duplex,
		Paper:     job.opts.Paper,
		Size:      int64(len(job.pdf)),
		SHA256:    job.sha256,
	})
}

func (s *printService) claimJob(waitSeconds int, r *http.Request) (*fakeJob, bool) {
	deadline := time.Now().Add(time.Duration(waitSeconds) * time.Second)
	for {
		s.mu.Lock()
		if s.fault == "duplicate-offer" && s.duplicateJob != nil {
			dup := s.duplicateJob
			s.duplicateJob = nil
			job := s.snapshotJob(dup)
			s.mu.Unlock()
			return job, true
		}
		var found *fakeJob
		for _, id := range s.order {
			j := s.jobs[id]
			if j == nil {
				continue
			}
			if j.state == protocol.StateQueued && j.printerID == s.printer {
				found = j
				break
			}
		}
		if found != nil {
			found.state = protocol.StatePrinting
			found.offeredTo = s.printPC
			if s.fault == "duplicate-offer" {
				s.duplicateJob = found
			}
			job := s.snapshotJob(found)
			s.mu.Unlock()
			return job, true
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			s.mu.Unlock()
			return nil, false
		}
		ch := s.notify
		s.mu.Unlock()
		timer := time.NewTimer(remaining)
		select {
		case <-ch:
			timer.Stop()
		case <-timer.C:
			return nil, false
		case <-r.Context().Done():
			timer.Stop()
			return nil, false
		}
	}
}

func (s *printService) handleFile(w http.ResponseWriter, r *http.Request, jobID string) {
	s.mu.Lock()
	j := s.jobs[jobID]
	if j == nil {
		s.mu.Unlock()
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown job.")
		return
	}
	if j.offeredTo == "" && j.state == protocol.StateQueued {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, protocol.CodeConflict, "The job has not been offered yet.")
		return
	}
	if j.offeredTo != s.printPC {
		s.mu.Unlock()
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown job.")
		return
	}
	if j.state == protocol.StateExpired || len(j.pdf) == 0 {
		s.mu.Unlock()
		writeError(w, http.StatusGone, protocol.CodeGone, "The file is no longer available.")
		return
	}
	pdf := append([]byte(nil), j.pdf...)
	slow := s.fault == "slow-download"
	delay := s.slowDelay
	s.mu.Unlock()
	if slow {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Length", strconv.Itoa(len(pdf)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdf)
}

func (s *printService) handleState(w http.ResponseWriter, r *http.Request, jobID string) {
	s.mu.Lock()
	j := s.jobs[jobID]
	if j == nil || j.offeredTo != s.printPC {
		s.mu.Unlock()
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown job.")
		return
	}
	state := j.state
	fault := s.fault
	s.mu.Unlock()
	if fault == "state-unknown" {
		state = protocol.StateUnknown
	}
	writeJSON(w, http.StatusOK, protocol.JobState{JobID: jobID, State: state})
}

func (s *printService) handleReport(w http.ResponseWriter, r *http.Request, jobID string) {
	var rep protocol.Report
	if err := decodeJSON(r, &rep); err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The request could not be understood.")
		return
	}
	switch rep.Result {
	case protocol.ResultPrinted, protocol.ResultFailed, protocol.ResultUnknown:
	default:
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "result must be printed, failed or unknown.")
		return
	}
	if rep.PagesPrinted < 0 {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "pages_printed must not be negative.")
		return
	}
	s.mu.Lock()
	j := s.jobs[jobID]
	if j == nil || j.offeredTo != s.printPC {
		s.mu.Unlock()
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown job.")
		return
	}
	if j.state == protocol.StateExpired {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, protocol.CodeConflict, "The job has expired.")
		return
	}
	var resp protocol.ReportResult
	if j.report != nil {
		resp = protocol.ReportResult{
			JobID:        jobID,
			Result:       j.report.result,
			PagesPrinted: j.report.pagesPrinted,
			EventPages:   j.report.eventPages,
			Mismatch:     j.report.mismatch,
		}
	} else {
		mismatch := rep.EventPages != nil && *rep.EventPages != rep.PagesPrinted
		j.report = &storedReport{
			result:       rep.Result,
			pagesPrinted: rep.PagesPrinted,
			eventPages:   rep.EventPages,
			mismatch:     mismatch,
		}
		switch rep.Result {
		case protocol.ResultPrinted:
			j.state = protocol.StatePrinted
			j.pdf = nil
		case protocol.ResultFailed:
			j.state = protocol.StateFailed
			j.pdf = nil
		case protocol.ResultUnknown:
			j.state = protocol.StateUnknown
		}
		resp = protocol.ReportResult{
			JobID:        jobID,
			Result:       rep.Result,
			PagesPrinted: rep.PagesPrinted,
			EventPages:   rep.EventPages,
			Mismatch:     mismatch,
		}
	}
	drop := s.fault == "drop-report"
	s.mu.Unlock()
	if drop {
		panic(http.ErrAbortHandler)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *printService) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	var req protocol.HeartbeatRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The request could not be understood.")
		return
	}
	if req.PrintPC != s.printPC {
		writeError(w, http.StatusForbidden, protocol.CodeForbidden, "That print PC is not allowed.")
		return
	}
	writeJSON(w, http.StatusOK, protocol.Heartbeat{PrintPC: s.printPC, OK: true})
}

func (s *printService) expireJob(jobID string) {
	s.mu.Lock()
	if j := s.jobs[jobID]; j != nil {
		j.state = protocol.StateExpired
		j.pdf = nil
	}
	s.mu.Unlock()
}
