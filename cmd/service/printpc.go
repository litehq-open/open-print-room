package main

import (
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func (s *Service) authenticatePrintPC(r *http.Request) (PrintPCConfig, bool) {
	var zero PrintPCConfig
	token := bearerToken(r)
	if token == "" {
		return zero, false
	}
	hash := protocol.HashToken(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, pc := range s.printPCs {
		if protocol.TokensEqual(hash, pc.TokenSHA256) {
			return pc, true
		}
	}
	return zero, false
}

func (s *Service) printPCActiveLocked(id string) bool {
	for _, pc := range s.printPCs {
		if pc.ID == id {
			return true
		}
	}
	return false
}

// validVersion checks a program version string from a request. It is capped
// in length and must not contain control characters.
func validVersion(v string) bool {
	if len(v) > 64 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] == 0x7f {
			return false
		}
	}
	return true
}

func (s *Service) handlePrintPC(w http.ResponseWriter, r *http.Request) {
	pc, ok := s.authenticatePrintPC(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, protocol.CodeUnauthorized, "Missing or wrong bearer token.")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/print-pc/v1/")
	switch {
	case rest == "claim":
		if r.Method != http.MethodPost {
			writeMethodNotAllowedAPI(w)
			return
		}
		s.handleClaim(w, r, pc)
	case rest == "heartbeat":
		if r.Method != http.MethodPost {
			writeMethodNotAllowedAPI(w)
			return
		}
		s.handleHeartbeat(w, r, pc)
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
				writeMethodNotAllowedAPI(w)
				return
			}
			s.handleFile(w, r, pc, jobID)
		case "state":
			if r.Method != http.MethodGet {
				writeMethodNotAllowedAPI(w)
				return
			}
			s.handleState(w, r, pc, jobID)
		case "report":
			if r.Method != http.MethodPost {
				writeMethodNotAllowedAPI(w)
				return
			}
			s.handleReport(w, r, pc, jobID)
		default:
			writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown job action.")
		}
	default:
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown path.")
	}
}

func (s *Service) handleClaim(w http.ResponseWriter, r *http.Request, pc PrintPCConfig) {
	var req protocol.ClaimRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The request could not be understood.")
		return
	}
	if req.PrintPC != pc.ID {
		writeError(w, http.StatusForbidden, protocol.CodeForbidden, "That print PC is not allowed.")
		return
	}
	if req.WaitSeconds < 0 || req.WaitSeconds > 30 {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "wait_seconds must be between 0 and 30.")
		return
	}
	wallDeadline := time.Now().Add(time.Duration(req.WaitSeconds) * time.Second)
	for {
		s.mu.Lock()
		if !s.printPCActiveLocked(pc.ID) {
			s.mu.Unlock()
			writeError(w, http.StatusUnauthorized, protocol.CodeUnauthorized, "Missing or wrong bearer token.")
			return
		}
		s.sweepLocked(s.now())
		var found *JobRecord
		now := s.now()
		for _, j := range s.jobs {
			if j.State != protocol.StateQueued || j.Printer != pc.Printer || j.OfferedTo != "" {
				continue
			}
			if !now.Before(j.ExpiresAt) {
				continue
			}
			if found == nil || j.CreatedAt.Before(found.CreatedAt) ||
				(j.CreatedAt.Equal(found.CreatedAt) && j.ID < found.ID) {
				found = j
			}
		}
		if found != nil {
			updated := *found
			updated.State = protocol.StatePrinting
			updated.OfferedTo = pc.ID
			offeredAt := now
			updated.OfferedAt = &offeredAt
			if err := s.saveJobLocked(&updated); err != nil {
				s.mu.Unlock()
				writeError(w, http.StatusInternalServerError, protocol.CodeInternalError, "Something went wrong.")
				return
			}
			*found = updated
			jobID := found.ID
			resp := protocol.Job{
				JobID:         jobID,
				PrinterID:     found.Printer,
				Pages:         found.Pages,
				Copies:        found.Options.Copies,
				Color:         found.Options.Color,
				Duplex:        found.Options.Duplex,
				DuplexBinding: found.Options.DuplexBinding,
				Paper:         found.Options.Paper,
				Size:          found.Size,
				SHA256:        found.SHA256,
			}
			s.mu.Unlock()
			s.logger.Printf("job %s offered", jobID)
			writeJSON(w, http.StatusOK, resp)
			return
		}
		if req.WaitSeconds == 0 || !time.Now().Before(wallDeadline) {
			s.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		ch := s.notify
		s.mu.Unlock()
		remaining := time.Until(wallDeadline)
		if remaining <= 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ch:
			timer.Stop()
		case <-timer.C:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-r.Context().Done():
			timer.Stop()
			return
		}
	}
}

func (s *Service) handleFile(w http.ResponseWriter, r *http.Request, pc PrintPCConfig, jobID string) {
	s.mu.Lock()
	if !s.printPCActiveLocked(pc.ID) {
		s.mu.Unlock()
		writeError(w, http.StatusUnauthorized, protocol.CodeUnauthorized, "Missing or wrong bearer token.")
		return
	}
	j := s.jobs[jobID]
	if j == nil {
		s.mu.Unlock()
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown job.")
		return
	}
	if j.OfferedTo == "" {
		if j.State == protocol.StateQueued {
			s.mu.Unlock()
			writeError(w, http.StatusConflict, protocol.CodeConflict, "The job has not been offered yet.")
			return
		}
		s.mu.Unlock()
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown job.")
		return
	}
	if j.OfferedTo != pc.ID {
		s.mu.Unlock()
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown job.")
		return
	}
	if j.State == protocol.StateExpired || j.State == protocol.StatePrinted || j.State == protocol.StateFailed {
		s.mu.Unlock()
		writeError(w, http.StatusGone, protocol.CodeGone, "The file is no longer available.")
		return
	}
	pdf, err := os.ReadFile(s.blobPath(j.FileID))
	if err != nil {
		s.mu.Unlock()
		writeError(w, http.StatusGone, protocol.CodeGone, "The file is no longer available.")
		return
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Length", strconv.Itoa(len(pdf)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdf)
}

func (s *Service) handleState(w http.ResponseWriter, r *http.Request, pc PrintPCConfig, jobID string) {
	s.mu.Lock()
	if !s.printPCActiveLocked(pc.ID) {
		s.mu.Unlock()
		writeError(w, http.StatusUnauthorized, protocol.CodeUnauthorized, "Missing or wrong bearer token.")
		return
	}
	j := s.jobs[jobID]
	if j == nil || j.OfferedTo != pc.ID {
		s.mu.Unlock()
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown job.")
		return
	}
	state := j.State
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, protocol.JobState{JobID: jobID, State: state})
}

func (s *Service) handleReport(w http.ResponseWriter, r *http.Request, pc PrintPCConfig, jobID string) {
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
	if rep.EventPages != nil && *rep.EventPages < 0 {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "event_pages must not be negative.")
		return
	}

	s.mu.Lock()
	if !s.printPCActiveLocked(pc.ID) {
		s.mu.Unlock()
		writeError(w, http.StatusUnauthorized, protocol.CodeUnauthorized, "Missing or wrong bearer token.")
		return
	}
	j := s.jobs[jobID]
	if j == nil || j.OfferedTo != pc.ID {
		s.mu.Unlock()
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown job.")
		return
	}
	if j.Reported {
		resp := protocol.ReportResult{
			JobID:        j.ID,
			Result:       j.Result,
			PagesPrinted: j.PagesPrinted,
			EventPages:   j.EventPages,
			Mismatch:     j.Mismatch,
		}
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if j.State != protocol.StatePrinting && j.State != protocol.StateOffered &&
		j.State != protocol.StateUnknown && j.State != protocol.StateExpired {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, protocol.CodeConflict, "The job is not being printed.")
		return
	}
	updated := *j
	expectedPages := updated.Pages * updated.Options.Copies
	mismatch := rep.PagesPrinted != expectedPages
	if rep.EventPages != nil && *rep.EventPages != rep.PagesPrinted {
		mismatch = true
	}
	updated.Reported = true
	updated.Result = rep.Result
	updated.PagesPrinted = rep.PagesPrinted
	if rep.EventPages != nil {
		v := *rep.EventPages
		updated.EventPages = &v
	} else {
		updated.EventPages = nil
	}
	updated.Mismatch = mismatch
	updated.Detail = rep.Detail
	deleteFileID := ""
	switch rep.Result {
	case protocol.ResultPrinted:
		updated.State = protocol.StatePrinted
		t := s.now().UTC()
		updated.PrintedAt = &t
		// Fix the local date now, in the building time zone set at this
		// moment, so a later zone change never moves this job to another day,
		// week or month. When no zone is set yet it stays empty until the
		// first zone is set.
		if s.location != nil {
			updated.PrintedLocalDate = t.In(s.location).Format("2006-01-02")
		} else {
			updated.PrintedLocalDate = ""
		}
		deleteFileID = updated.FileID
		updated.FileID = ""
	case protocol.ResultFailed:
		updated.State = protocol.StateFailed
		deleteFileID = updated.FileID
		updated.FileID = ""
	case protocol.ResultUnknown:
		updated.State = protocol.StateUnknown
	}
	if err := s.saveJobLocked(&updated); err != nil {
		s.mu.Unlock()
		writeError(w, http.StatusInternalServerError, protocol.CodeInternalError, "Something went wrong.")
		return
	}
	*j = updated
	if deleteFileID != "" {
		s.removeBlobLocked(deleteFileID)
	}
	resp := protocol.ReportResult{
		JobID:        j.ID,
		Result:       j.Result,
		PagesPrinted: j.PagesPrinted,
		EventPages:   j.EventPages,
		Mismatch:     j.Mismatch,
	}
	s.mu.Unlock()
	s.logger.Printf("job %s reported %s", jobID, rep.Result)
	writeJSON(w, http.StatusOK, resp)
}

func (s *Service) handleHeartbeat(w http.ResponseWriter, r *http.Request, pc PrintPCConfig) {
	var req protocol.HeartbeatRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The request could not be understood.")
		return
	}
	if req.PrintPC != pc.ID {
		writeError(w, http.StatusForbidden, protocol.CodeForbidden, "That print PC is not allowed.")
		return
	}
	if !validVersion(req.Version) {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, "The version is not valid.")
		return
	}
	s.mu.Lock()
	if !s.printPCActiveLocked(pc.ID) {
		s.mu.Unlock()
		writeError(w, http.StatusUnauthorized, protocol.CodeUnauthorized, "Missing or wrong bearer token.")
		return
	}
	for i := range s.printPCs {
		current := &s.printPCs[i]
		if current.ID != pc.ID {
			continue
		}
		now := s.now()
		current.Version = req.Version
		if current.LastSeen.IsZero() || now.Sub(current.LastSeen) >= time.Minute {
			current.LastSeen = now
			_ = s.savePrintPCsLocked()
		}
		break
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, protocol.Heartbeat{PrintPC: pc.ID, OK: true})
}
