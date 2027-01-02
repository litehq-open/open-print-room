package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/litehq-open/open-print-room/internal/ipp"
	"github.com/litehq-open/open-print-room/internal/protocol"
	"github.com/litehq-open/open-print-room/internal/pwgraster"
)

// IPP endpoint limits. They are small on purpose: the service is one print
// PC's queue, not an internet print service.
const (
	// ippRateLimit is the number of Print-Job and Create-Job requests one address may make per
	// ippRateWindow.
	ippRateLimit = 60
	// ippRateWindow is the fixed window for ippRateLimit.
	ippRateWindow = time.Minute
	// Print-Job retries are remembered briefly because request-ids restart.
	ippReplayTTL = 60 * time.Second
	// Completed Send-Document retries are bound to their job-id and retained
	// for the same period as the former completed-job memory.
	ippSendReplayTTL = 24 * time.Hour
	// ippMaxReplays bounds the replay store.
	ippMaxReplays = 1024
	// ippMaxPendingPerAddress bounds open Create-Job jobs per address.
	ippMaxPendingPerAddress = 30
	// ippPendingTTL is how long a Create-Job job waits for Send-Document.
	ippPendingTTL = 5 * time.Minute
	// ippTempPrefix names the temporary files documents are streamed into
	// before validation. They are removed on every path.
	ippTempPrefix = ".ipp-"

	// maxIPPJobID is the largest IPP job-id (a positive 32-bit integer).
	maxIPPJobID = int32(2147483647)
)

// ippReplayRecord remembers one successful job request so a retry with the
// same token, operation, request-id and content returns the same job instead
// of printing twice. It holds hashes only, never the token or document.
type ippReplayRecord struct {
	Identity string           `json:"identity"`
	Key      string           `json:"key"`
	JobID    int32            `json:"job_id"`
	RecordID string           `json:"record_id,omitempty"`
	Options  protocol.Options `json:"options"`
	Format   string           `json:"format"`
	Exp      time.Time        `json:"exp"`
}

// ippPendingJob is a Create-Job job that is waiting for its one document.
// Pending jobs are not queued and have no stored document.
type ippPendingJob struct {
	JobID     int32            `json:"job_id"`
	Person    string           `json:"person"`
	PrinterID string           `json:"printer_id"`
	TokenHash string           `json:"token_hash"`
	Options   protocol.Options `json:"options"`
	Format    string           `json:"format"`
	ExpiresAt time.Time        `json:"expires_at"`
	CreatedAt time.Time        `json:"created_at"`
}

// ippRateCounter is one fixed-window counter per address token hash.
type ippRateCounter struct {
	Start time.Time
	Count int
}

// ippStoredState is the on-disk IPP state: the next job id, job-id mappings,
// replay records and pending reservations. It never holds a token, document
// name or document content.
type ippStoredState struct {
	NextJobID int32              `json:"next_job_id"`
	JobIDs    map[string]int32   `json:"job_ids"`
	Replays   []*ippReplayRecord `json:"replays"`
	Pending   []*ippPendingJob   `json:"pending,omitempty"`
}

// ippReply is an IPP response under construction. It is written after all
// locks are released.
type ippReply struct {
	status ipp.StatusCode
	groups []*ipp.Group
}

// ippRequestContext carries the resolved address and request identity.
type ippRequestContext struct {
	version     ipp.Version
	requestID   int32
	tokenHash   string
	person      string
	printer     protocol.Printer
	printerURI  string
	addressKind string
	addressID   string
}

// handleIPP serves POST /print/<token>: one personal printer address speaking
// IPP over HTTP. A bad token (missing, unknown, withdrawn, or pointing at a
// person or printer that is no longer in the settings) always gets the same
// not-authorized answer, computed after the same hash work.
func (s *Service) handleIPP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writePlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/ipp" {
		writePlain(w, http.StatusBadRequest, "That is not an IPP request.")
		return
	}
	token := strings.TrimPrefix(r.URL.Path, "/print/")
	tokenHash := protocol.HashToken(token)

	req, doc, hdr, err := ipp.ReadRequestWithHeader(r.Body)
	if err != nil {
		status := ipp.StatusClientErrorBadRequest
		if errors.Is(err, ipp.ErrUnsupportedVersion) {
			status = ipp.StatusServerErrorVersionNotSupported
		} else if errors.Is(err, ipp.ErrSectionTooLarge) {
			status = ipp.StatusClientErrorRequestEntityTooLarge
		}
		s.writeIPPReply(w, ippResponseVersion(hdr), ippHeaderRequestID(hdr), ippErrorReply(status))
		return
	}

	addr, printer, ok := s.ippLookupAddress(tokenHash)
	if !ok {
		s.writeIPPReply(w, req.Version, req.RequestID, ippErrorReply(ipp.StatusClientErrorNotAuthorized))
		return
	}
	if addr.Kind != "color" {
		printer.Color = false
	}
	if !ippVersionAccepted(req.Version) {
		s.writeIPPReply(w, ipp.Version{Major: 1, Minor: 1}, req.RequestID, ippErrorReply(ipp.StatusServerErrorVersionNotSupported))
		return
	}

	switch req.Operation {
	case ipp.OpGetPrinterAttributes, ipp.OpValidateJob, ipp.OpPrintJob,
		ipp.OpCreateJob, ipp.OpSendDocument, ipp.OpGetJobAttributes,
		ipp.OpGetJobs, ipp.OpCancelJob:
	default:
		s.writeIPPReply(w, req.Version, req.RequestID, ippErrorReply(ipp.StatusServerErrorOperationNotSupported))
		return
	}

	ctx := &ippRequestContext{
		version:     req.Version,
		requestID:   req.RequestID,
		tokenHash:   tokenHash,
		person:      addr.Person,
		printer:     printer,
		printerURI:  s.publicURL + "/print/" + token,
		addressKind: addr.Kind,
		addressID:   addr.ID,
	}

	now := s.now()
	switch req.Operation {
	case ipp.OpPrintJob, ipp.OpCreateJob:
		s.ippMu.Lock()
		s.sweepIPPStateLocked(now)
		allowed := s.ippRateAllowedLocked(tokenHash, now)
		s.ippMu.Unlock()
		if !allowed {
			s.writeIPPReply(w, ctx.version, ctx.requestID, ippErrorReply(ipp.StatusServerErrorBusy))
			return
		}
	}

	var reply ippReply
	switch req.Operation {
	case ipp.OpGetPrinterAttributes:
		reply = s.ippGetPrinterAttributes(req, ctx)
	case ipp.OpValidateJob:
		reply = s.ippValidateJob(req, ctx)
	case ipp.OpPrintJob:
		reply = s.ippPrintJob(req, doc, ctx)
	case ipp.OpCreateJob:
		reply = s.ippCreateJob(req, ctx)
	case ipp.OpSendDocument:
		reply = s.ippSendDocument(req, doc, ctx)
	case ipp.OpGetJobAttributes:
		reply = s.ippGetJobAttributes(req, ctx)
	case ipp.OpGetJobs:
		reply = s.ippGetJobs(req, ctx)
	case ipp.OpCancelJob:
		reply = s.ippCancelJob(req, ctx)
	}
	s.writeIPPReply(w, ctx.version, ctx.requestID, reply)
}

func ippVersionAccepted(v ipp.Version) bool {
	return (v.Major == 1 && v.Minor == 1) || (v.Major == 2 && v.Minor == 0)
}

func ippResponseVersion(hdr ipp.Header) ipp.Version {
	if hdr.Valid && ippVersionAccepted(hdr.Version) {
		return hdr.Version
	}
	return ipp.Version{Major: 1, Minor: 1}
}

func ippHeaderRequestID(hdr ipp.Header) int32 {
	if hdr.Valid && hdr.RequestID > 0 {
		return hdr.RequestID
	}
	return 1
}

// ippLookupAddress finds the active address record for a token hash. It
// compares every stored hash in constant time so an unknown, withdrawn or
// broken address costs the same work and gets the same answer.
func (s *Service) ippLookupAddress(tokenHash string) (*PrintAddressRecord, protocol.Printer, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found *PrintAddressRecord
	want := []byte(tokenHash)
	for _, a := range s.addrByHash {
		if subtle.ConstantTimeCompare([]byte(a.TokenHash), want) == 1 {
			found = a
		}
	}
	if found == nil || found.Withdrawn {
		return nil, protocol.Printer{}, false
	}
	if !s.peopleSet[found.Person] {
		return nil, protocol.Printer{}, false
	}
	printer, ok := s.printersByID[found.Printer]
	if !ok {
		return nil, protocol.Printer{}, false
	}
	now := s.now()
	if found.LastUsedAt == nil || now.Sub(*found.LastUsedAt) >= time.Minute {
		old := found.LastUsedAt
		used := now
		found.LastUsedAt = &used
		if err := s.savePrintAddressesLocked(); err != nil {
			found.LastUsedAt = old
			s.logger.Printf("printer address last-used time could not be saved")
		}
	}
	return found, printer, true
}

// handlePrintAddressPage serves GET /print/<token>: the "Add the printer"
// page for the person who holds that address. An unknown, withdrawn,
// person-removed or printer-removed token gets the same plain 404 answer and
// no-store, and the token is never logged.
func (s *Service) handlePrintAddressPage(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.URL.Path, "/print/")
	rec, printer, ok := s.ippLookupAddress(protocol.HashToken(token))
	if !ok {
		writePlain(w, http.StatusNotFound, "That printer address was not found.")
		return
	}
	kind := addressKind(rec.Kind)
	page := renderAddPrinterPage(addPrinterPageData{
		Title:       "Add the printer",
		PrinterName: addressPrinterName(printer.Name, kind),
		AddressName: addressDisplayName(rec.Name),
		KindLabel:   addressKindLabel(kind),
		Address:     s.publicURL + "/print/" + token,
	})
	writeHTML(w, http.StatusOK, page)
}

func (s *Service) writeIPPReply(w http.ResponseWriter, ver ipp.Version, requestID int32, reply ippReply) {
	if !ippVersionAccepted(ver) {
		ver = ipp.Version{Major: 1, Minor: 1}
	}
	if requestID <= 0 {
		requestID = 1
	}
	groups := reply.groups
	if len(groups) == 0 {
		groups = []*ipp.Group{ippOperationGroup()}
	}
	resp := &ipp.Response{
		Message: ipp.Message{Version: ver, RequestID: requestID, Groups: groups},
		Status:  reply.status,
	}
	var buf bytes.Buffer
	if err := ipp.WriteResponse(&buf, resp); err != nil {
		buf.Reset()
		fallback := &ipp.Response{
			Message: ipp.Message{
				Version:   ipp.Version{Major: 1, Minor: 1},
				RequestID: 1,
				Groups:    []*ipp.Group{ippOperationGroup()},
			},
			Status: ipp.StatusServerErrorInternalError,
		}
		_ = ipp.WriteResponse(&buf, fallback)
	}
	w.Header().Set("Content-Type", "application/ipp")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func ippErrorReply(status ipp.StatusCode) ippReply {
	return ippReply{status: status, groups: []*ipp.Group{ippOperationGroup()}}
}

func ippJobReply(status ipp.StatusCode, jobID int32, printerURI string) ippReply {
	return ippReply{
		status: status,
		groups: []*ipp.Group{ippOperationGroup(), ippJobResponseGroup(jobID, printerURI)},
	}
}

// --- IPP state (ippMu) -----------------------------------------------------

// withIPPLock runs fn under ippMu after sweeping the IPP state, and returns
// fn's reply. The lock is released before the caller writes the response.
func (s *Service) withIPPLock(fn func(now time.Time) ippReply) ippReply {
	s.ippMu.Lock()
	defer s.ippMu.Unlock()
	now := s.now()
	s.sweepIPPStateLocked(now)
	return fn(now)
}

func (s *Service) ippStatePath() string {
	return filepath.Join(s.dataDir, "ipp_state.json")
}

// loadIPPState reads the stored IPP job-id counter, job-id mapping and replay
// records at start.
func (s *Service) loadIPPState() error {
	data, err := os.ReadFile(s.ippStatePath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var state ippStoredState
	if err := json.Unmarshal(data, &state); err != nil {
		return err
	}
	if state.NextJobID < 1 {
		state.NextJobID = 1
	}
	if state.NextJobID > s.ippNextJobID {
		s.ippNextJobID = state.NextJobID
	}
	for recID, id := range state.JobIDs {
		if id <= 0 {
			continue
		}
		if id >= s.ippNextJobID {
			s.ippNextJobID = id + 1
		}
		if recID == "" {
			continue
		}
		if _, ok := s.jobs[recID]; !ok {
			continue
		}
		if _, dup := s.ippIDToRec[id]; dup {
			continue
		}
		s.ippJobIDs[recID] = id
		s.ippIDToRec[id] = recID
	}
	now := s.now()
	for _, p := range state.Pending {
		if p == nil || p.JobID <= 0 || p.Person == "" || p.PrinterID == "" || p.TokenHash == "" || !now.Before(p.ExpiresAt) {
			continue
		}
		if _, exists := s.ippPending[p.JobID]; !exists {
			cp := *p
			s.ippPending[p.JobID] = &cp
		}
		if p.JobID >= s.ippNextJobID {
			s.ippNextJobID = p.JobID + 1
		}
	}
	for id := range s.ippPending {
		if _, completed := s.ippIDToRec[id]; completed {
			delete(s.ippPending, id)
		}
	}
	for _, r := range state.Replays {
		if r == nil || r.Identity == "" || r.JobID <= 0 || !now.Before(r.Exp) {
			continue
		}
		if r.JobID >= s.ippNextJobID {
			s.ippNextJobID = r.JobID + 1
		}
		if r.RecordID != "" {
			if _, ok := s.jobs[r.RecordID]; !ok {
				continue
			}
		} else if _, ok := s.ippPending[r.JobID]; !ok {
			continue
		}
		if _, dup := s.ippReplays[r.Identity]; dup {
			continue
		}
		s.ippReplays[r.Identity] = r
	}
	s.trimIPPReplaysLocked(now)
	return nil
}

func (s *Service) saveIPPStateLocked() error {
	if s.saveIPPStateHook != nil {
		if err := s.saveIPPStateHook(); err != nil {
			return err
		}
	}
	state := ippStoredState{
		NextJobID: s.ippNextJobID,
		JobIDs:    make(map[string]int32, len(s.ippJobIDs)),
	}
	for recID, id := range s.ippJobIDs {
		state.JobIDs[recID] = id
	}
	state.Replays = make([]*ippReplayRecord, 0, len(s.ippReplays))
	for _, r := range s.ippReplays {
		state.Replays = append(state.Replays, r)
	}
	state.Pending = make([]*ippPendingJob, 0, len(s.ippPending))
	for _, p := range s.ippPending {
		cp := *p
		state.Pending = append(state.Pending, &cp)
	}
	sort.Slice(state.Replays, func(i, j int) bool {
		return state.Replays[i].Identity < state.Replays[j].Identity
	})
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(s.ippStatePath(), data)
}

// sweepIPPStateLocked drops expired replay records, expired pending
// Create-Job jobs and old rate-limit windows. It only touches IPP state; it
// never takes s.mu, so the lock order stays ippMu then s.mu.
func (s *Service) sweepIPPStateLocked(now time.Time) {
	for id, p := range s.ippPending {
		if !now.Before(p.ExpiresAt) {
			delete(s.ippPending, id)
			for identity, replay := range s.ippReplays {
				if replay != nil && replay.RecordID == "" && replay.JobID == id {
					delete(s.ippReplays, identity)
				}
			}
		}
	}
	for key, w := range s.ippRate {
		if w == nil || now.Sub(w.Start) >= ippRateWindow || now.Before(w.Start) {
			delete(s.ippRate, key)
		}
	}
	s.trimIPPReplaysLocked(now)
}

// trimIPPReplaysLocked removes expired replay records and keeps the newest
// ippMaxReplays. It reports whether anything was removed.
func (s *Service) trimIPPReplaysLocked(now time.Time) bool {
	changed := false
	for key, r := range s.ippReplays {
		if r == nil || !now.Before(r.Exp) {
			delete(s.ippReplays, key)
			changed = true
		}
	}
	for len(s.ippReplays) > ippMaxReplays {
		var oldestKey string
		var oldestExp time.Time
		first := true
		for key, r := range s.ippReplays {
			if first || r.Exp.Before(oldestExp) ||
				(r.Exp.Equal(oldestExp) && key < oldestKey) {
				oldestKey, oldestExp, first = key, r.Exp, false
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.ippReplays, oldestKey)
		changed = true
	}
	return changed
}

// ippRateAllowedLocked counts one job request for the address. It returns
// false once ippRateLimit requests have been made in the current window.
func (s *Service) ippRateAllowedLocked(tokenHash string, now time.Time) bool {
	w := s.ippRate[tokenHash]
	if w == nil || now.Sub(w.Start) >= ippRateWindow || now.Before(w.Start) {
		s.ippRate[tokenHash] = &ippRateCounter{Start: now, Count: 1}
		return true
	}
	if w.Count >= ippRateLimit {
		return false
	}
	w.Count++
	return true
}

func (s *Service) pendingCountLocked(tokenHash string) int {
	n := 0
	for _, p := range s.ippPending {
		if p.TokenHash == tokenHash {
			n++
		}
	}
	return n
}

func (s *Service) nextIPPJobIDLocked() (int32, error) {
	id := s.ippNextJobID
	if id < 1 {
		id = 1
	}
	if id >= maxIPPJobID {
		return 0, errors.New("no IPP job ids left")
	}
	s.ippNextJobID = id + 1
	return id, nil
}

// findIPPReplayLocked returns a live replay record for the identity, or nil.
func (s *Service) findIPPReplayLocked(identity string, now time.Time) *ippReplayRecord {
	r := s.ippReplays[identity]
	if r == nil {
		return nil
	}
	if !now.Before(r.Exp) {
		delete(s.ippReplays, identity)
		return nil
	}
	return r
}

func (s *Service) addIPPReplayLocked(rec *ippReplayRecord, now time.Time) {
	s.ippReplays[rec.Identity] = rec
	s.trimIPPReplaysLocked(now)
}

// ippReplayIdentity identifies one logical request by address, operation and
// request-id. Request content and job-id belong in the replay key.
func ippReplayIdentity(op ipp.OperationID, tokenHash string, requestID int32) string {
	h := sha256.New()
	h.Write([]byte("open-print-room-ipp-replay\x00"))
	h.Write([]byte{byte(op >> 8), byte(op), 0})
	h.Write([]byte(tokenHash))
	h.Write([]byte{0})
	h.Write([]byte(strconv.FormatInt(int64(requestID), 10)))
	h.Write([]byte{0})
	return hex.EncodeToString(h.Sum(nil))
}

// ippSendIdentity deliberately excludes request-id. The owned job-id is the
// durable identity for a Send-Document retry.
func ippSendIdentity(tokenHash string, jobID int32) string {
	h := sha256.Sum256([]byte("open-print-room-ipp-send\x00" + tokenHash + "\x00" + strconv.FormatInt(int64(jobID), 10)))
	return hex.EncodeToString(h[:])
}

// ippReplayKey identifies the content of one logical request: the identity
// plus the document digest, the resolved options and the document format.
func ippReplayKey(identity string, docSum []byte, opts protocol.Options, format, extra string) string {
	h := sha256.New()
	h.Write([]byte("open-print-room-ipp-key\x00"))
	h.Write([]byte(identity))
	h.Write([]byte{0})
	h.Write(docSum)
	h.Write([]byte{0})
	h.Write([]byte(format))
	h.Write([]byte{0})
	h.Write([]byte(extra))
	h.Write([]byte{0})
	h.Write([]byte(opts.Paper))
	h.Write([]byte{0})
	h.Write([]byte(strconv.Itoa(opts.Copies)))
	h.Write([]byte{0})
	if opts.Color {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	if opts.Duplex {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	h.Write([]byte{0})
	h.Write([]byte(opts.DuplexBinding))
	return hex.EncodeToString(h.Sum(nil))
}

// --- Operations ------------------------------------------------------------

func (s *Service) ippValidateJob(req *ipp.Request, ctx *ippRequestContext) ippReply {
	op := req.Group(ipp.DelimiterOperation)
	job := req.Group(ipp.DelimiterJob)
	if _, st := resolveIPPJob(op, job, ctx.printer, protocol.Options{}, ""); st != ipp.StatusSuccessfulOK {
		return ippErrorReply(st)
	}
	return ippErrorReply(ipp.StatusSuccessfulOK)
}

func (s *Service) ippPrintJob(req *ipp.Request, doc io.Reader, ctx *ippRequestContext) ippReply {
	op := req.Group(ipp.DelimiterOperation)
	job := req.Group(ipp.DelimiterJob)
	resolved, st := resolveIPPJob(op, job, ctx.printer, protocol.Options{}, "")
	if st != ipp.StatusSuccessfulOK {
		return ippErrorReply(st)
	}
	tmpPath, docSum, st := s.readIPPDocumentToTemp(doc)
	if st != ipp.StatusSuccessfulOK {
		return ippErrorReply(st)
	}
	defer os.Remove(tmpPath)
	raw, err := os.ReadFile(tmpPath)
	if err != nil {
		return ippErrorReply(ipp.StatusServerErrorInternalError)
	}
	pdf, pages, st := s.prepareIPPDocument(resolved.Format, raw)
	raw = nil
	if st != ipp.StatusSuccessfulOK {
		return ippErrorReply(st)
	}
	identity := ippReplayIdentity(req.Operation, ctx.tokenHash, req.RequestID)
	key := ippReplayKey(identity, docSum, resolved.Options, resolved.Format, "")

	return s.withIPPLock(func(now time.Time) ippReply {
		if rec := s.findIPPReplayLocked(identity, now); rec != nil {
			if rec.Key == key {
				return ippJobReply(ipp.StatusSuccessfulOK, rec.JobID, ctx.printerURI)
			}
		}
		id, err := s.nextIPPJobIDLocked()
		if err != nil {
			return ippErrorReply(ipp.StatusServerErrorInternalError)
		}
		replay := &ippReplayRecord{
			Identity: identity,
			Key:      key,
			JobID:    id,
			Options:  resolved.Options,
			Format:   resolved.Format,
			Exp:      now.Add(ippReplayTTL),
		}
		if err := s.createIPPQueuedJobLocked(ctx.person, ctx.printer.ID, resolved.Options, resolved.Format, pages, pdf, replay, nil); err != nil {
			return ippErrorReply(ipp.StatusServerErrorInternalError)
		}
		return ippJobReply(ipp.StatusSuccessfulOK, id, ctx.printerURI)
	})
}

func (s *Service) ippCreateJob(req *ipp.Request, ctx *ippRequestContext) ippReply {
	op := req.Group(ipp.DelimiterOperation)
	job := req.Group(ipp.DelimiterJob)
	resolved, st := resolveIPPJob(op, job, ctx.printer, protocol.Options{}, "")
	if st != ipp.StatusSuccessfulOK {
		return ippErrorReply(st)
	}
	return s.withIPPLock(func(now time.Time) ippReply {
		if s.pendingCountLocked(ctx.tokenHash) >= ippMaxPendingPerAddress {
			return ippErrorReply(ipp.StatusServerErrorBusy)
		}
		id, err := s.nextIPPJobIDLocked()
		if err != nil {
			return ippErrorReply(ipp.StatusServerErrorInternalError)
		}
		pending := &ippPendingJob{
			JobID:     id,
			Person:    ctx.person,
			PrinterID: ctx.printer.ID,
			TokenHash: ctx.tokenHash,
			Options:   resolved.Options,
			Format:    resolved.Format,
			ExpiresAt: now.Add(ippPendingTTL),
			CreatedAt: now,
		}
		s.ippPending[id] = pending
		if err := s.saveIPPStateLocked(); err != nil {
			delete(s.ippPending, id)
			s.ippNextJobID = id
			return ippErrorReply(ipp.StatusServerErrorInternalError)
		}
		return ippJobReply(ipp.StatusSuccessfulOK, id, ctx.printerURI)
	})
}

func (s *Service) ippSendDocument(req *ipp.Request, doc io.Reader, ctx *ippRequestContext) ippReply {
	op := req.Group(ipp.DelimiterOperation)
	job := req.Group(ipp.DelimiterJob)
	if op == nil {
		return ippErrorReply(ipp.StatusClientErrorBadRequest)
	}
	jobID, st := ippJobIDFromOperation(op, ctx.printerURI)
	if st != ipp.StatusSuccessfulOK {
		return ippErrorReply(st)
	}
	identity := ippSendIdentity(ctx.tokenHash, jobID)
	s.ippMu.Lock()
	s.sweepIPPStateLocked(s.now())
	s.ippMu.Unlock()

	// last-document must be present and true: this service accepts one
	// document per job.
	lastAttr := op.Get("last-document")
	if lastAttr == nil {
		s.dropOwnPending(jobID, ctx)
		return ippErrorReply(ipp.StatusClientErrorAttributesOrValuesNotSupported)
	}
	if len(lastAttr.Values) != 1 || lastAttr.Tag != ipp.TagBoolean {
		s.dropOwnPending(jobID, ctx)
		return ippErrorReply(ipp.StatusClientErrorBadRequest)
	}
	last, ok := lastAttr.Bool()
	if !ok {
		s.dropOwnPending(jobID, ctx)
		return ippErrorReply(ipp.StatusClientErrorBadRequest)
	}
	if !last {
		s.dropOwnPending(jobID, ctx)
		return ippErrorReply(ipp.StatusClientErrorAttributesOrValuesNotSupported)
	}

	// Find the base options: a retry of a successful Send-Document uses the
	// stored resolved options, a fresh one uses the pending Create-Job job.
	var base protocol.Options
	baseFormat := ""
	s.ippMu.Lock()
	s.sweepIPPStateLocked(s.now())
	replay := s.findIPPReplayLocked(identity, s.now())
	pending := s.ippPending[jobID]
	var pendingCopy *ippPendingJob
	if pending != nil {
		cp := *pending
		pendingCopy = &cp
	}
	if replay != nil && replay.JobID == jobID {
		base = replay.Options
		baseFormat = replay.Format
	} else if pendingCopy != nil {
		base = pendingCopy.Options
		baseFormat = pendingCopy.Format
	}
	s.ippMu.Unlock()

	if replay == nil {
		if pendingCopy == nil || pendingCopy.TokenHash != ctx.tokenHash ||
			pendingCopy.Person != ctx.person || pendingCopy.PrinterID != ctx.printer.ID {
			return ippErrorReply(ipp.StatusClientErrorNotFound)
		}
	}

	var resolved ippResolved
	if replay != nil {
		resolved = ippResolved{Options: replay.Options, Format: replay.Format}
	} else {
		var st ipp.StatusCode
		resolved, st = resolveIPPJob(op, job, ctx.printer, base, baseFormat)
		if st != ipp.StatusSuccessfulOK {
			s.dropOwnPending(jobID, ctx)
			return ippErrorReply(st)
		}
	}
	tmpPath, docSum, st := s.readIPPDocumentToTemp(doc)
	if st != ipp.StatusSuccessfulOK {
		s.dropOwnPending(jobID, ctx)
		return ippErrorReply(st)
	}
	defer os.Remove(tmpPath)
	if replay != nil {
		key := ippReplayKey(identity, docSum, replay.Options, replay.Format, strconv.FormatInt(int64(jobID), 10))
		return s.withIPPLock(func(now time.Time) ippReply {
			rec := s.findIPPReplayLocked(identity, now)
			if rec == nil {
				return ippErrorReply(ipp.StatusClientErrorNotFound)
			}
			if rec.Key != key {
				return ippErrorReply(ipp.StatusClientErrorNotPossible)
			}
			return ippJobReply(ipp.StatusSuccessfulOK, rec.JobID, ctx.printerURI)
		})
	}
	raw, err := os.ReadFile(tmpPath)
	if err != nil {
		s.dropOwnPending(jobID, ctx)
		return ippErrorReply(ipp.StatusServerErrorInternalError)
	}
	pdf, pages, st := s.prepareIPPDocument(resolved.Format, raw)
	raw = nil
	if st != ipp.StatusSuccessfulOK {
		s.dropOwnPending(jobID, ctx)
		return ippErrorReply(st)
	}
	key := ippReplayKey(identity, docSum, resolved.Options, resolved.Format, strconv.FormatInt(int64(jobID), 10))

	return s.withIPPLock(func(now time.Time) ippReply {
		if rec := s.findIPPReplayLocked(identity, now); rec != nil {
			if rec.Key != key {
				return ippErrorReply(ipp.StatusClientErrorNotPossible)
			}
			return ippJobReply(ipp.StatusSuccessfulOK, rec.JobID, ctx.printerURI)
		}
		p := s.ippPending[jobID]
		if p == nil || p.TokenHash != ctx.tokenHash || p.Person != ctx.person || p.PrinterID != ctx.printer.ID {
			return ippErrorReply(ipp.StatusClientErrorNotFound)
		}
		replay := &ippReplayRecord{
			Identity: identity,
			Key:      key,
			JobID:    jobID,
			Options:  resolved.Options,
			Format:   resolved.Format,
			Exp:      now.Add(ippSendReplayTTL),
		}
		if err := s.createIPPQueuedJobLocked(ctx.person, ctx.printer.ID, resolved.Options, resolved.Format, pages, pdf, replay, p); err != nil {
			return ippErrorReply(ipp.StatusServerErrorInternalError)
		}
		return ippJobReply(ipp.StatusSuccessfulOK, jobID, ctx.printerURI)
	})
}

// createIPPQueuedJobLocked persists replay identity before exposing the job to
// the print PC. ippMu is held by the caller throughout this transaction.
func (s *Service) createIPPQueuedJobLocked(person, printerID string, opts protocol.Options, format string, pages int, pdf []byte, replay *ippReplayRecord, pending *ippPendingJob) error {
	jobID := replay.JobID
	oldReplay := s.ippReplays[replay.Identity]
	oldNext := s.ippNextJobID
	if pending == nil {
		oldNext = jobID
	}
	recordID, err := randomHex(16)
	if err != nil {
		s.ippNextJobID = oldNext
		return err
	}
	replay.RecordID = "job-" + recordID
	s.ippJobIDs[replay.RecordID] = jobID
	s.ippIDToRec[jobID] = replay.RecordID
	s.ippReplays[replay.Identity] = replay
	if err := s.saveIPPStateLocked(); err != nil {
		delete(s.ippJobIDs, replay.RecordID)
		delete(s.ippIDToRec, jobID)
		if oldReplay == nil {
			delete(s.ippReplays, replay.Identity)
		} else {
			s.ippReplays[replay.Identity] = oldReplay
		}
		s.ippNextJobID = oldNext
		return err
	}

	sum := sha256.Sum256(pdf)
	now := s.now()
	j := &JobRecord{
		ID: replay.RecordID, Person: person, Printer: printerID, Options: opts,
		Pages: pages, TotalPages: pages * opts.Copies, State: protocol.StateQueued,
		CreatedAt: now, ExpiresAt: now.Add(s.retention), FileID: recordID,
		Size: int64(len(pdf)), SHA256: hex.EncodeToString(sum[:]),
	}
	s.mu.Lock()
	j.Company = s.companyFor(person)
	if err := atomicWriteFile(s.blobPath(recordID), pdf); err != nil {
		s.mu.Unlock()
		s.rollbackIPPQueuedJobLocked(replay, pending, oldNext, oldReplay)
		return err
	}
	if err := s.saveJobLocked(j); err != nil {
		s.removeBlobLocked(recordID)
		s.mu.Unlock()
		s.rollbackIPPQueuedJobLocked(replay, pending, oldNext, oldReplay)
		return err
	}
	s.jobs[j.ID] = j
	if pending != nil {
		delete(s.ippPending, pending.JobID)
	}
	if err := s.saveIPPStateLocked(); err != nil {
		delete(s.jobs, j.ID)
		_ = os.Remove(s.jobPath(j.ID))
		s.removeBlobLocked(recordID)
		if pending != nil {
			s.ippPending[pending.JobID] = pending
		}
		s.mu.Unlock()
		s.rollbackIPPQueuedJobLocked(replay, pending, oldNext, oldReplay)
		return err
	}
	s.signalLocked()
	s.mu.Unlock()
	return nil
}

func (s *Service) rollbackIPPQueuedJobLocked(replay *ippReplayRecord, pending *ippPendingJob, oldNext int32, oldReplay *ippReplayRecord) {
	delete(s.ippJobIDs, replay.RecordID)
	delete(s.ippIDToRec, replay.JobID)
	if oldReplay == nil {
		delete(s.ippReplays, replay.Identity)
	} else {
		s.ippReplays[replay.Identity] = oldReplay
	}
	if pending != nil {
		s.ippPending[pending.JobID] = pending
	}
	s.ippNextJobID = oldNext
	_ = s.saveIPPStateLocked()
}

// dropOwnPending removes a pending Create-Job job if it belongs to this
// address. A failed Send-Document leaves nothing behind.
func (s *Service) dropOwnPending(jobID int32, ctx *ippRequestContext) {
	s.ippMu.Lock()
	defer s.ippMu.Unlock()
	p := s.ippPending[jobID]
	if p != nil && p.TokenHash == ctx.tokenHash && p.Person == ctx.person && p.PrinterID == ctx.printer.ID {
		delete(s.ippPending, jobID)
		if err := s.saveIPPStateLocked(); err != nil {
			s.ippPending[jobID] = p
		}
	}
}

func (s *Service) ippGetJobAttributes(req *ipp.Request, ctx *ippRequestContext) ippReply {
	op := req.Group(ipp.DelimiterOperation)
	id, st := ippJobIDFromOperation(op, ctx.printerURI)
	if st != ipp.StatusSuccessfulOK {
		return ippErrorReply(st)
	}
	var job *JobRecord
	waiting := false
	s.ippMu.Lock()
	s.sweepIPPStateLocked(s.now())
	if p := s.ippPending[id]; p != nil && p.TokenHash == ctx.tokenHash && p.Person == ctx.person && p.PrinterID == ctx.printer.ID {
		waiting = true
		job = &JobRecord{CreatedAt: p.CreatedAt, State: protocol.StateQueued}
	}
	if job == nil {
		if recID, ok := s.ippIDToRec[id]; ok {
			s.mu.Lock()
			if j := s.jobs[recID]; j != nil && j.Person == ctx.person && j.Printer == ctx.printer.ID && ippJobVisible(j) {
				cp := *j
				job = &cp
			}
			s.mu.Unlock()
		}
	}
	s.ippMu.Unlock()
	if job == nil {
		return ippErrorReply(ipp.StatusClientErrorNotFound)
	}
	group := ippJobDescriptionGroup(id, ctx.printerURI, job, true)
	if waiting {
		for i := range group.Attributes {
			if group.Attributes[i].Name == "job-state-reasons" {
				group.Attributes[i] = ippAttrKeyword("job-state-reasons", "job-incoming")
			}
		}
	}
	return ippReply{
		status: ipp.StatusSuccessfulOK,
		groups: []*ipp.Group{ippOperationGroup(), group},
	}
}

func (s *Service) ippGetJobs(req *ipp.Request, ctx *ippRequestContext) ippReply {
	op := req.Group(ipp.DelimiterOperation)
	which := "all"
	if op != nil {
		if a := op.Get("which-jobs"); a != nil {
			if len(a.Values) != 1 || a.Tag != ipp.TagKeyword {
				return ippErrorReply(ipp.StatusClientErrorBadRequest)
			}
			which = string(a.Values[0])
			switch which {
			case "not-completed", "completed", "all":
			default:
				return ippErrorReply(ipp.StatusClientErrorAttributesOrValuesNotSupported)
			}
		}
	}
	type entry struct {
		id  int32
		job JobRecord
	}
	var entries []entry
	pendingIDs := make(map[int32]bool)
	s.ippMu.Lock()
	s.sweepIPPStateLocked(s.now())
	s.mu.Lock()
	for id, recID := range s.ippIDToRec {
		j := s.jobs[recID]
		if j == nil || j.Person != ctx.person || j.Printer != ctx.printer.ID || !ippJobVisible(j) {
			continue
		}
		state, _ := ippJobState(j.State)
		completed := state == 7 || state == 8 || state == 9
		if which == "completed" && !completed {
			continue
		}
		if which == "not-completed" && completed {
			continue
		}
		entries = append(entries, entry{id: id, job: *j})
	}
	for id, p := range s.ippPending {
		if p.TokenHash != ctx.tokenHash || p.Person != ctx.person || p.PrinterID != ctx.printer.ID || which == "completed" {
			continue
		}
		j := &JobRecord{CreatedAt: p.CreatedAt, State: protocol.StateQueued}
		entries = append(entries, entry{id: id, job: *j})
		pendingIDs[id] = true
	}
	s.mu.Unlock()
	s.ippMu.Unlock()
	// Newest first, by IPP job-id descending.
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].id > entries[j].id
	})
	groups := []*ipp.Group{ippOperationGroup()}
	for i := range entries {
		g := ippJobDescriptionGroup(entries[i].id, ctx.printerURI, &entries[i].job, false)
		if pendingIDs[entries[i].id] {
			for j := range g.Attributes {
				if g.Attributes[j].Name == "job-state-reasons" {
					g.Attributes[j] = ippAttrKeyword("job-state-reasons", "job-incoming")
				}
			}
		}
		groups = append(groups, g)
	}
	return ippReply{status: ipp.StatusSuccessfulOK, groups: groups}
}

func (s *Service) ippCancelJob(req *ipp.Request, ctx *ippRequestContext) ippReply {
	op := req.Group(ipp.DelimiterOperation)
	id, st := ippJobIDFromOperation(op, ctx.printerURI)
	if st != ipp.StatusSuccessfulOK {
		return ippErrorReply(st)
	}
	return s.withIPPLock(func(now time.Time) ippReply {
		if p := s.ippPending[id]; p != nil {
			if p.TokenHash == ctx.tokenHash && p.Person == ctx.person && p.PrinterID == ctx.printer.ID {
				delete(s.ippPending, id)
				if err := s.saveIPPStateLocked(); err != nil {
					s.ippPending[id] = p
					return ippErrorReply(ipp.StatusServerErrorInternalError)
				}
				return ippErrorReply(ipp.StatusSuccessfulOK)
			}
			return ippErrorReply(ipp.StatusClientErrorNotFound)
		}
		recID, ok := s.ippIDToRec[id]
		if !ok {
			return ippErrorReply(ipp.StatusClientErrorNotFound)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		j := s.jobs[recID]
		if j == nil || j.Person != ctx.person || j.Printer != ctx.printer.ID {
			return ippErrorReply(ipp.StatusClientErrorNotFound)
		}
		switch j.State {
		case protocol.StateQueued, protocol.StateOffered:
			updated := *j
			updated.State = protocol.StateFailed
			updated.Detail = "canceled"
			fileID := updated.FileID
			updated.FileID = ""
			if err := s.saveJobLocked(&updated); err != nil {
				return ippErrorReply(ipp.StatusServerErrorInternalError)
			}
			*j = updated
			if fileID != "" {
				s.removeBlobLocked(fileID)
			}
			s.signalLocked()
			s.logger.Printf("job %s canceled", j.ID)
			return ippErrorReply(ipp.StatusSuccessfulOK)
		case protocol.StatePrinted:
			// RFC 8011 section 4.3.3 permits Cancel-Job only for non-terminal jobs;
			// Windows' Microsoft IPP Class Driver uses Get-Jobs/Get-Job-Attributes
			// for job management (Microsoft Learn, "Using Microsoft IPP Class Driver
			// with the Universal Print connector"). Treat a late purge cancel as
			// successful without altering the durable job record or accounting.
			return ippErrorReply(ipp.StatusSuccessfulOK)
		case protocol.StatePrinting, protocol.StateUnknown:
			return ippErrorReply(ipp.StatusClientErrorNotPossible)
		case protocol.StateFailed, protocol.StateExpired:
			return ippErrorReply(ipp.StatusSuccessfulOK)
		}
		return ippErrorReply(ipp.StatusClientErrorNotPossible)
	})
}

// --- Job attributes --------------------------------------------------------

func ippJobState(state protocol.State) (int, string) {
	switch state {
	case protocol.StateQueued, protocol.StateOffered:
		return 3, "none" // pending
	case protocol.StatePrinting:
		return 5, "none" // processing
	case protocol.StatePrinted:
		return 9, "none" // completed
	case protocol.StateFailed:
		return 8, "none" // aborted
	case protocol.StateUnknown:
		return 6, "none" // processing-stopped
	case protocol.StateExpired:
		return 7, "none" // canceled
	}
	return 6, "none"
}

// RFC 8011 section 5.3.7.2 permits zero-second Job Retention and Job Removal
// phases. No job-retention-period attribute is advertised. Terminal print
// records stay durable for counts and the admin queue, while their IPP view is
// removed immediately. The Microsoft IPP Class Driver's documented
// job-management operations include Get-Jobs/Get-Job-Attributes; this endpoint
// therefore ends that view by returning no job after completion.
func ippJobVisible(j *JobRecord) bool {
	if j == nil {
		return false
	}
	switch j.State {
	case protocol.StatePrinted, protocol.StateFailed, protocol.StateExpired:
		return false
	default:
		return true
	}
}

func ippJobURI(printerURI string, id int32) string {
	return printerURI + "/" + strconv.FormatInt(int64(id), 10)
}

func ippJobResponseGroup(jobID int32, printerURI string) *ipp.Group {
	state, reasons := ippJobState(protocol.StateQueued)
	return &ipp.Group{
		Tag: ipp.DelimiterJob,
		Attributes: []ipp.Attribute{
			ippAttrURI("job-uri", ippJobURI(printerURI, jobID)),
			ippAttrInteger("job-id", jobID),
			ippAttrEnum("job-state", int32(state)),
			ippAttrKeyword("job-state-reasons", reasons),
		},
	}
}

func ippJobDescriptionGroup(id int32, printerURI string, j *JobRecord, detailed bool) *ipp.Group {
	state, reasons := ippJobState(j.State)
	attrs := []ipp.Attribute{
		ippAttrInteger("job-id", id),
		ippAttrURI("job-uri", ippJobURI(printerURI, id)),
		ippAttrURI("job-printer-uri", printerURI),
		ippAttrEnum("job-state", int32(state)),
		ippAttrKeyword("job-state-reasons", reasons),
		ippAttrInteger("time-at-creation", int32(j.CreatedAt.Unix())),
		ippAttrName("job-name", "job"),
	}
	if detailed {
		if t := ippJobProcessingTime(j); t != nil {
			attrs = append(attrs, ippAttrInteger("time-at-processing", int32(t.Unix())))
		}
		if n, ok := ippJobImpressionsCompleted(j); ok {
			attrs = append(attrs, ippAttrInteger("job-impressions-completed", n))
		}
	}
	return &ipp.Group{Tag: ipp.DelimiterJob, Attributes: attrs}
}

func ippJobProcessingTime(j *JobRecord) *time.Time {
	if j.OfferedAt != nil {
		return j.OfferedAt
	}
	return j.PrintedAt
}

func ippJobImpressionsCompleted(j *JobRecord) (int32, bool) {
	switch j.State {
	case protocol.StatePrinted:
		n := j.PagesPrinted
		if n <= 0 {
			n = j.TotalPages
		}
		return int32(n), true
	case protocol.StateFailed, protocol.StateExpired:
		n := j.PagesPrinted
		if n < 0 {
			n = 0
		}
		return int32(n), true
	}
	return 0, false
}

// ippJobIDFromOperation reads the job-id attribute, or falls back to a
// job-uri whose prefix is this address's printer-uri. It returns
// client-error-bad-request when neither is usable.
func ippJobIDFromOperation(op *ipp.Group, printerURI string) (int32, ipp.StatusCode) {
	if op == nil {
		return 0, ipp.StatusClientErrorBadRequest
	}
	var id int32
	haveID := false
	if a := op.Get("job-id"); a != nil {
		if len(a.Values) != 1 || a.Tag != ipp.TagInteger {
			return 0, ipp.StatusClientErrorBadRequest
		}
		v, ok := a.Int()
		if !ok || v <= 0 || v > int(maxIPPJobID) {
			return 0, ipp.StatusClientErrorBadRequest
		}
		id = int32(v)
		haveID = true
	}
	if a := op.Get("job-uri"); a != nil {
		if len(a.Values) != 1 || a.Tag != ipp.TagURI {
			return 0, ipp.StatusClientErrorBadRequest
		}
		parsed, ok := ippJobIDFromURI(printerURI, string(a.Values[0]))
		if !ok {
			return 0, ipp.StatusClientErrorBadRequest
		}
		if haveID && parsed != id {
			return 0, ipp.StatusClientErrorBadRequest
		}
		id = parsed
		haveID = true
	}
	if !haveID {
		return 0, ipp.StatusClientErrorBadRequest
	}
	return id, ipp.StatusSuccessfulOK
}

func ippJobIDFromURI(printerURI, uri string) (int32, bool) {
	prefix := printerURI + "/"
	if !strings.HasPrefix(uri, prefix) {
		return 0, false
	}
	suffix := uri[len(prefix):]
	if suffix == "" || len(suffix) > 10 {
		return 0, false
	}
	if len(suffix) > 1 && suffix[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(suffix, 10, 32)
	if err != nil || v <= 0 {
		return 0, false
	}
	return int32(v), true
}

// --- Document intake -------------------------------------------------------

// readIPPDocumentToTemp streams the document part of the request into a
// temporary file under the data folder, hashing as it goes. It never buffers
// more than the size limit in memory and removes the file on every failure.
func (s *Service) readIPPDocumentToTemp(doc io.Reader) (string, []byte, ipp.StatusCode) {
	if doc == nil {
		return "", nil, ipp.StatusClientErrorBadRequest
	}
	f, err := os.CreateTemp(s.dataDir, ippTempPrefix+"*")
	if err != nil {
		return "", nil, ipp.StatusServerErrorInternalError
	}
	path := f.Name()
	remove := true
	defer func() {
		if remove {
			_ = f.Close()
			_ = os.Remove(path)
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(doc, s.maxPDFSize+1))
	if err != nil {
		return "", nil, ipp.StatusClientErrorBadRequest
	}
	if n > s.maxPDFSize {
		return "", nil, ipp.StatusClientErrorRequestEntityTooLarge
	}
	if err := f.Sync(); err != nil {
		return "", nil, ipp.StatusServerErrorInternalError
	}
	if err := f.Close(); err != nil {
		return "", nil, ipp.StatusServerErrorInternalError
	}
	remove = false
	return path, h.Sum(nil), ipp.StatusSuccessfulOK
}

// prepareIPPDocument validates the document and turns it into the PDF the
// print PC receives. A PWG Raster job is converted and checked against the
// same size limit as an uploaded PDF.
func (s *Service) prepareIPPDocument(format string, raw []byte) ([]byte, int, ipp.StatusCode) {
	if format == "image/pwg-raster" {
		pdf, pages, err := pwgraster.Convert(raw)
		if err != nil || pages < 1 {
			return nil, 0, ipp.StatusClientErrorDocumentFormatError
		}
		if pages > protocol.MaxPages || int64(len(pdf)) > s.maxPDFSize {
			return nil, 0, ipp.StatusClientErrorRequestEntityTooLarge
		}
		return pdf, pages, ipp.StatusSuccessfulOK
	}
	pages, err := protocol.CountPages(raw)
	if err != nil || pages < 1 || pages > protocol.MaxPages {
		return nil, 0, ipp.StatusClientErrorDocumentFormatError
	}
	return raw, pages, ipp.StatusSuccessfulOK
}

// --- Job option resolution -------------------------------------------------

type ippResolved struct {
	Options protocol.Options
	Format  string
}

func defaultPaperFor(p protocol.Printer) string {
	for _, paper := range p.Paper {
		if paper == protocol.PaperA4 {
			return protocol.PaperA4
		}
	}
	if len(p.Paper) > 0 {
		return p.Paper[0]
	}
	return ""
}

// resolveIPPJob reads the document-format operation attribute and the job
// template attributes and checks them against the printer. base carries the
// options already chosen by Create-Job when Send-Document finishes the job; a
// zero base means defaults from the printer.
func resolveIPPJob(op, job *ipp.Group, printer protocol.Printer, base protocol.Options, baseFormat string) (ippResolved, ipp.StatusCode) {
	var res ippResolved
	format := baseFormat
	if format == "" {
		format = "application/pdf"
	}
	if op != nil {
		if a := op.Get("document-format"); a != nil {
			if len(a.Values) != 1 || a.Tag != ipp.TagMimeMediaType {
				return res, ipp.StatusClientErrorBadRequest
			}
			format = strings.ToLower(string(a.Values[0]))
		}
	}
	switch format {
	case "application/pdf", "image/pwg-raster":
	default:
		return res, ipp.StatusClientErrorDocumentFormatNotSupported
	}
	res.Format = format

	hasBase := base.Copies != 0
	var opts protocol.Options
	if hasBase {
		opts = base
	} else {
		opts = protocol.Options{
			Paper:  defaultPaperFor(printer),
			Copies: 1,
			// Missing print-color-mode means monochrome until the service
			// can tell whether a page has colour on it.
			Color: false,
		}
	}
	if opts.Copies == 0 {
		opts.Copies = 1
	}
	if opts.Paper == "" {
		opts.Paper = defaultPaperFor(printer)
	}
	if opts.Paper == "" {
		return res, ipp.StatusClientErrorAttributesOrValuesNotSupported
	}

	if job != nil {
		if a := job.Get("copies"); a != nil {
			if len(a.Values) != 1 || a.Tag != ipp.TagInteger {
				return res, ipp.StatusClientErrorBadRequest
			}
			v, ok := a.Int()
			if !ok {
				return res, ipp.StatusClientErrorBadRequest
			}
			if v < 1 || v > protocol.MaxCopies {
				return res, ipp.StatusClientErrorAttributesOrValuesNotSupported
			}
			opts.Copies = v
		}
		if a := job.Get("sides"); a != nil {
			if len(a.Values) != 1 || a.Tag != ipp.TagKeyword {
				return res, ipp.StatusClientErrorBadRequest
			}
			switch string(a.Values[0]) {
			case "one-sided":
				opts.Duplex = false
				opts.DuplexBinding = ""
			case "two-sided-long-edge":
				opts.Duplex = true
				opts.DuplexBinding = ""
			case "two-sided-short-edge":
				opts.Duplex = true
				opts.DuplexBinding = "short-edge"
			default:
				return res, ipp.StatusClientErrorAttributesOrValuesNotSupported
			}
		}
		if a := job.Get("print-color-mode"); a != nil {
			if len(a.Values) != 1 || a.Tag != ipp.TagKeyword {
				return res, ipp.StatusClientErrorBadRequest
			}
			switch string(a.Values[0]) {
			case "color":
				opts.Color = printer.Color
			case "monochrome", "auto":
				// "auto" is not advertised; a client that sends it gets
				// monochrome until colour detection exists.
				opts.Color = false
			default:
				return res, ipp.StatusClientErrorAttributesOrValuesNotSupported
			}
		}
		if a := job.Get("media"); a != nil {
			if len(a.Values) != 1 || (a.Tag != ipp.TagKeyword && a.Tag != ipp.TagNameWithoutLanguage) {
				return res, ipp.StatusClientErrorBadRequest
			}
			paper := string(a.Values[0])
			if mapped, ok := paperFromMediaName(paper); ok {
				paper = mapped
			} else {
				return res, ipp.StatusClientErrorAttributesOrValuesNotSupported
			}
			opts.Paper = paper
		} else if a := job.Get("media-col"); a != nil {
			if a.Tag != ipp.TagBegCollection || len(a.Values) != 1 {
				return res, ipp.StatusClientErrorBadRequest
			}
			paper, ok := parseMediaColPaper(a.Raw())
			if !ok {
				return res, ipp.StatusClientErrorAttributesOrValuesNotSupported
			}
			if paper == "" {
				paper = defaultPaperFor(printer)
			}
			opts.Paper = paper
		}
	}

	if opts.Paper != protocol.PaperA4 && opts.Paper != protocol.PaperA3 {
		return res, ipp.StatusClientErrorAttributesOrValuesNotSupported
	}
	if !printerSupports(printer, opts) {
		return res, ipp.StatusClientErrorAttributesOrValuesNotSupported
	}
	if err := opts.Validate(); err != nil {
		return res, ipp.StatusClientErrorAttributesOrValuesNotSupported
	}
	res.Options = opts
	return res, ipp.StatusSuccessfulOK
}

// ippColMember is one parsed member of an IPP collection value.
type ippColMember struct {
	tag  ipp.ValueTag
	name string
	val  []byte
	col  []ippColMember
}

func parseIPPCollection(body []byte) ([]ippColMember, bool) {
	members, rest, ok := parseIPPCollectionMembers(body)
	if !ok || len(rest) != 0 {
		return nil, false
	}
	return members, true
}

func parseIPPCollectionMembers(b []byte) ([]ippColMember, []byte, bool) {
	return parseIPPCollectionMembersDepth(b, 0)
}

func parseIPPCollectionMembersDepth(b []byte, depth int) ([]ippColMember, []byte, bool) {
	if depth > 16 {
		return nil, nil, false
	}
	var out []ippColMember
	for len(b) > 0 {
		if len(out) >= 64 || len(b) < 5 {
			return nil, nil, false
		}
		tag := ipp.ValueTag(b[0])
		b = b[1:]
		nameLen := int(binary.BigEndian.Uint16(b[:2]))
		b = b[2:]
		if nameLen > len(b) {
			return nil, nil, false
		}
		b = b[nameLen:]
		if len(b) < 2 {
			return nil, nil, false
		}
		valLen := int(binary.BigEndian.Uint16(b[:2]))
		b = b[2:]
		if valLen > len(b) {
			return nil, nil, false
		}
		val := b[:valLen]
		b = b[valLen:]
		if tag == ipp.TagEndCollection {
			if nameLen != 0 || valLen != 0 {
				return nil, nil, false
			}
			return out, b, true
		}
		if tag != 0x4A || nameLen != 0 || valLen == 0 || len(b) < 5 {
			return nil, nil, false
		}
		memberName := string(val)
		valueTag := ipp.ValueTag(b[0])
		b = b[1:]
		if valueTag < 0x10 || valueTag == ipp.TagEndCollection {
			return nil, nil, false
		}
		valueNameLen := int(binary.BigEndian.Uint16(b[:2]))
		b = b[2:]
		if valueNameLen != 0 || len(b) < 2 {
			return nil, nil, false
		}
		valueLen := int(binary.BigEndian.Uint16(b[:2]))
		b = b[2:]
		if valueLen > len(b) {
			return nil, nil, false
		}
		value := b[:valueLen]
		b = b[valueLen:]
		m := ippColMember{tag: valueTag, name: memberName, val: value}
		if valueTag == ipp.TagBegCollection {
			if valueLen != 0 {
				return nil, nil, false
			}
			inner, rest, ok := parseIPPCollectionMembersDepth(b, depth+1)
			if !ok {
				return nil, nil, false
			}
			m.col, b = inner, rest
		}
		out = append(out, m)
	}
	return nil, nil, false
}

// parseMediaColPaper reads media-col's media-size-name keyword or its
// media-size collection (x-dimension and y-dimension in hundredths of a
// millimetre) and maps it to A4 or A3.
func parseMediaColPaper(body []byte) (string, bool) {
	members, ok := parseIPPCollection(body)
	if !ok {
		return "", false
	}
	hasPaper := false
	for _, m := range members {
		switch {
		case m.name == "media-size-name" && (m.tag == ipp.TagKeyword || m.tag == ipp.TagNameWithoutLanguage):
			hasPaper = true
			if paper, ok := paperFromMediaName(string(m.val)); ok {
				return paper, true
			}
		case m.name == "media-size" && m.tag == ipp.TagBegCollection:
			hasPaper = true
			var x, y int32
			haveX, haveY := false, false
			for _, inner := range m.col {
				if inner.tag != ipp.TagInteger || len(inner.val) != 4 {
					continue
				}
				v := int32(binary.BigEndian.Uint32(inner.val))
				if inner.name == "x-dimension" {
					x, haveX = v, true
				} else if inner.name == "y-dimension" {
					y, haveY = v, true
				}
			}
			if haveX && haveY {
				if paper, ok := paperFromDimensions(x, y); ok {
					return paper, true
				}
			}
		}
	}
	return "", !hasPaper
}

func paperFromMediaName(name string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "iso_a4_210x297mm", "a4":
		return protocol.PaperA4, true
	case "iso_a3_297x420mm", "a3":
		return protocol.PaperA3, true
	}
	return "", false
}

func standardMediaName(paper string) string {
	if paper == protocol.PaperA3 {
		return "iso_a3_297x420mm"
	}
	return "iso_a4_210x297mm"
}

func paperFromDimensions(x, y int32) (string, bool) {
	switch {
	case x == 21000 && y == 29700:
		return protocol.PaperA4, true
	case x == 29700 && y == 42000:
		return protocol.PaperA3, true
	}
	return "", false
}

// --- Get-Printer-Attributes ------------------------------------------------

func (s *Service) ippGetPrinterAttributes(req *ipp.Request, ctx *ippRequestContext) ippReply {
	op := req.Group(ipp.DelimiterOperation)
	hasRequested := false
	var requested []string
	if op != nil {
		if a := op.Get("requested-attributes"); a != nil {
			vals, ok := a.Strings()
			if !ok {
				return ippErrorReply(ipp.StatusClientErrorBadRequest)
			}
			hasRequested = true
			requested = vals
		}
	}
	printer := ctx.printer
	if ctx.addressKind != "color" {
		printer.Color = false
	} else {
		printer.Name += " color"
	}
	all := s.ippPrinterAttributes(ctx.person, printer, ctx.printerURI, ctx.addressID)
	selected := selectIPPPrinterAttributes(all, hasRequested, requested)
	return ippReply{
		status: ipp.StatusSuccessfulOK,
		groups: []*ipp.Group{
			ippOperationGroup(),
			{Tag: ipp.DelimiterPrinter, Attributes: selected},
		},
	}
}

// ippJobTemplateAttrNames marks which printer attributes describe job
// templates (the "job-template" requested-attributes group). Everything else
// is part of "printer-description".
var ippJobTemplateAttrNames = map[string]bool{
	"copies-default":                      true,
	"copies-supported":                    true,
	"finishings-default":                  true,
	"finishings-supported":                true,
	"job-hold-until-default":              true,
	"job-hold-until-supported":            true,
	"job-priority-default":                true,
	"job-priority-supported":              true,
	"job-sheets-default":                  true,
	"job-sheets-supported":                true,
	"media-default":                       true,
	"media-supported":                     true,
	"media-col-default":                   true,
	"media-col-supported":                 true,
	"multiple-document-handling-default":  true,
	"multiple-document-handling-supported": true,
	"number-up-default":                   true,
	"number-up-supported":                 true,
	"orientation-requested-default":       true,
	"orientation-requested-supported":     true,
	"output-bin-default":                  true,
	"output-bin-supported":                true,
	"overrides-supported":                 true,
	"page-ranges-supported":               true,
	"print-color-mode-default":            true,
	"print-color-mode-supported":          true,
	"print-content-optimize-default":      true,
	"print-content-optimize-supported":    true,
	"print-rendering-intent-default":      true,
	"print-rendering-intent-supported":    true,
	"print-quality-default":               true,
	"print-quality-supported":             true,
	"print-scaling-default":               true,
	"print-scaling-supported":             true,
	"printer-resolution-default":          true,
	"printer-resolution-supported":        true,
	"sides-default":                       true,
	"sides-supported":                     true,
}

func selectIPPPrinterAttributes(all []ipp.Attribute, hasRequested bool, requested []string) []ipp.Attribute {
	if !hasRequested {
		return all
	}
	wantAll := false
	wantDescription := false
	wantTemplate := false
	want := make(map[string]bool)
	for _, name := range requested {
		switch name {
		case "all":
			wantAll = true
		case "printer-description":
			wantDescription = true
		case "job-template":
			wantTemplate = true
		default:
			want[name] = true
		}
	}
	if wantAll {
		return all
	}
	out := make([]ipp.Attribute, 0, len(all))
	for _, a := range all {
		if want[a.Name] {
			out = append(out, a)
			continue
		}
		template := ippJobTemplateAttrNames[a.Name]
		if wantTemplate && template {
			out = append(out, a)
			continue
		}
		if wantDescription && !template {
			out = append(out, a)
		}
	}
	return out
}

// ippPrinterAttributes returns every printer description attribute the
// service answers with. The names cover PWG 5100.14-2013 Table 6 (Required
// Printer Description Attributes) and Table 8 (Required Job Template
// Attributes), plus the IPP Everywhere 1.1 additions (print-scaling,
// job-hold-until, job-priority, job-sheets, number-up, pdl-override-supported
// and printer-current-time). The service names only the attributes it
// implements: Table 6 attributes without a real value are omitted, except
// where a standard out-of-band answer exists (no-value for the required
// collection attributes, zero for document-password-supported, and the
// keyword none for ipp-features-supported because the service does not claim
// the IPP Everywhere profile). Required names answered:
//
//	charset-configured, charset-supported, color-supported,
//	compression-supported, copies-default, copies-supported,
//	document-format-default, document-format-supported,
//	document-password-supported, finishings-default, finishings-supported,
//	generated-natural-language-supported, identify-actions-default,
//	identify-actions-supported, ipp-features-supported,
//	ipp-versions-supported, job-constraints-supported,
//	job-creation-attributes-supported, job-ids-supported,
//	job-preferred-attributes-supported, job-resolvers-supported,
//	media-bottom-margin-supported, media-col-database, media-col-default,
//	media-col-ready, media-col-supported, media-default,
//	media-left-margin-supported, media-ready, media-right-margin-supported,
//	media-size-supported, media-source-supported, media-supported,
//	media-top-margin-supported, media-type-supported,
//	multiple-document-jobs-supported, multiple-operation-timeout,
//	multiple-operation-timeout-action, natural-language-configured,
//	operations-supported, orientation-requested-default,
//	orientation-requested-supported, output-bin-default,
//	output-bin-supported, overrides-supported, page-ranges-supported,
//	pages-per-minute, pages-per-minute-color, print-color-mode-default,
//	print-color-mode-supported, print-content-optimize-default,
//	print-content-optimize-supported, print-rendering-intent-default,
//	print-rendering-intent-supported, print-quality-default,
//	print-quality-supported, printer-alert, printer-alert-description,
//	printer-config-change-date-time, printer-config-change-time,
//	printer-device-id, printer-geo-location, printer-get-attributes-supported,
//	printer-icc-profiles, printer-icons, printer-info,
//	printer-is-accepting-jobs, printer-location, printer-make-and-model,
//	printer-more-info, printer-name, printer-organization,
//	printer-organizational-unit, printer-resolution-default,
//	printer-resolution-supported, printer-state, printer-state-change-date-time,
//	printer-state-change-time, printer-state-message, printer-state-reasons,
//	printer-supply, printer-supply-description, printer-supply-info-uri,
//	printer-up-time, printer-uri-supported, printer-uuid,
//	pwg-raster-document-resolution-supported, pwg-raster-document-sheet-back,
//	pwg-raster-document-type-supported, queued-job-count, sides-default,
//	sides-supported, uri-security-supported, uri-authentication-supported,
//	which-jobs-supported.
func (s *Service) ippPrinterAttributes(person string, printer protocol.Printer, printerURI, addressID string) []ipp.Attribute {
	now := s.now()
	up := now.Unix()
	defPaper := defaultPaperFor(printer)
	colorSupported := []string{"monochrome"}
	if printer.Color {
		colorSupported = append(colorSupported, "color")
	}
	rasterTypes := []string{"sgray_8"}
	if printer.Color {
		rasterTypes = append(rasterTypes, "srgb_8", "cmyk_8")
	}
	sides := []string{"one-sided"}
	if printer.Duplex {
		sides = append(sides, "two-sided-long-edge", "two-sided-short-edge")
	}
	mediaSizes := make([][]byte, 0, len(printer.Paper))
	mediaCols := make([][]byte, 0, len(printer.Paper))
	mediaNames := make([]string, 0, len(printer.Paper))
	for _, paper := range printer.Paper {
		mediaSizes = append(mediaSizes, ippMediaSizeBody(paper))
		mediaCols = append(mediaCols, ippMediaColBody(paper))
		mediaNames = append(mediaNames, standardMediaName(paper))
	}
	attrs := []ipp.Attribute{
		ippAttrCharset("charset-configured", "utf-8"),
		ippAttrCharset("charset-supported", "utf-8"),
		ippAttrBool("color-supported", printer.Color),
		ippAttrKeyword("compression-supported", "none"),
		ippAttrInteger("copies-default", 1),
		ippAttrRange("copies-supported", 1, protocol.MaxCopies),
		ippAttrMime("document-format-default", "application/pdf"),
		ippAttrMime("document-format-supported", "application/pdf", "image/pwg-raster"),
		ippAttrInteger("document-password-supported", 0),
		ippAttrEnum("finishings-default", 3),
		ippAttrEnum("finishings-supported", 3),
		ippAttrNaturalLanguage("generated-natural-language-supported", "en"),
		ippAttrKeyword("identify-actions-default", "none"),
		ippAttrKeyword("identify-actions-supported", "none"),
		// PWG 5100.14 Table 6 requires the attribute, but the service does
		// not claim the IPP Everywhere profile; the keyword none is the
		// real "no feature" value, without ipp-everywhere.
		ippAttrKeyword("ipp-features-supported", "none"),
		ippAttrKeyword("ipp-versions-supported", "1.1", "2.0"),
		ippAttrNoValue("job-constraints-supported"),
		ippAttrKeyword("job-creation-attributes-supported",
			"copies", "media", "media-col", "sides", "print-color-mode",
			"print-quality", "printer-resolution", "orientation-requested",
			"document-format", "job-name", "document-name"),
		ippAttrBool("job-ids-supported", true),
		ippAttrNoValue("job-preferred-attributes-supported"),
		ippAttrNoValue("job-resolvers-supported"),
		ippAttrInteger("media-bottom-margin-supported", 423),
		ippAttrCollections("media-col-database", mediaCols...),
		ippAttrCollection("media-col-default", ippMediaColBody(defPaper)),
		ippAttrCollections("media-col-ready", mediaCols...),
		ippAttrKeyword("media-col-supported",
			"media-bottom-margin", "media-left-margin", "media-right-margin",
			"media-size", "media-size-name", "media-source",
			"media-top-margin", "media-type"),
		ippAttrKeyword("media-default", standardMediaName(defPaper)),
		ippAttrInteger("media-left-margin-supported", 423),
		ippAttrKeyword("media-ready", mediaNames...),
		ippAttrInteger("media-right-margin-supported", 423),
		ippAttrCollections("media-size-supported", mediaSizes...),
		ippAttrKeyword("media-source-supported", "auto", "main"),
		ippAttrKeyword("media-supported", mediaNames...),
		ippAttrInteger("media-top-margin-supported", 423),
		ippAttrKeyword("media-type-supported", "stationery"),
		ippAttrBool("multiple-document-jobs-supported", false),
		ippAttrInteger("multiple-operation-timeout", 120),
		ippAttrInteger("multiple-operation-time-out", 120),
		ippAttrKeyword("multiple-operation-timeout-action", "abort-job"),
		ippAttrNaturalLanguage("natural-language-configured", "en"),
		ippAttrEnum("operations-supported",
			int32(ipp.OpPrintJob), int32(ipp.OpValidateJob), int32(ipp.OpCreateJob),
			int32(ipp.OpSendDocument), int32(ipp.OpCancelJob),
			int32(ipp.OpGetJobAttributes), int32(ipp.OpGetJobs),
			int32(ipp.OpGetPrinterAttributes)),
		ippAttrEnum("orientation-requested-default", 3),
		ippAttrEnum("orientation-requested-supported", 3, 4, 5, 6),
		ippAttrKeyword("output-bin-default", "auto"),
		ippAttrKeyword("output-bin-supported", "auto"),
		ippAttrNoValue("overrides-supported"),
		ippAttrBool("page-ranges-supported", false),
		ippAttrInteger("pages-per-minute", 1),
	}
	if printer.Color {
		// RFC 8011 section 5.4.37: a monochrome printer MUST NOT support
		// pages-per-minute-color.
		attrs = append(attrs, ippAttrInteger("pages-per-minute-color", 1))
	}
	attrs = append(attrs,
		ippAttrKeyword("print-color-mode-default", "monochrome"),
		ippAttrKeyword("print-color-mode-supported", colorSupported...),
		ippAttrKeyword("print-content-optimize-default", "auto"),
		ippAttrKeyword("print-content-optimize-supported", "auto", "text", "text-and-graphics", "graphic", "photo"),
		ippAttrKeyword("print-rendering-intent-default", "auto"),
		ippAttrKeyword("print-rendering-intent-supported", "auto", "perceptual", "relative", "saturation", "absolute"),
		ippAttrEnum("print-quality-default", 4),
		ippAttrEnum("print-quality-supported", 3, 4, 5),
		ippAttrNoValue("printer-alert"),
		ippAttrNoValue("printer-alert-description"),
		ippAttrDateTime("printer-config-change-date-time", s.startedAt),
		ippAttrInteger("printer-config-change-time", int32(s.startedAt.Unix())),
		ippAttrText("printer-device-id", "MANUFACTURER:Open Print Room;COMMAND SET:application/pdf,image/pwg-raster;MODEL:Open Print Room;"),
		ippAttrNoValue("printer-geo-location"),
		ippAttrKeyword("printer-get-attributes-supported", "none"),
		ippAttrNoValue("printer-icc-profiles"),
		ippAttrNoValue("printer-icons"),
		ippAttrText("printer-info", printer.Name),
		ippAttrBool("printer-is-accepting-jobs", true),
		ippAttrText("printer-location", ""),
		ippAttrText("printer-make-and-model", printer.Name),
		ippAttrURI("printer-more-info", s.publicURL),
		ippAttrName("printer-name", printer.Name),
		ippAttrText("printer-organization", ""),
		ippAttrText("printer-organizational-unit", ""),
		ippAttrResolution("printer-resolution-default", 600, 600, 3),
		ippAttrResolutions("printer-resolution-supported", 3, 300, 600),
		ippAttrEnum("printer-state", 3),
		ippAttrDateTime("printer-state-change-date-time", s.startedAt),
		ippAttrInteger("printer-state-change-time", int32(s.startedAt.Unix())),
		ippAttrText("printer-state-message", ""),
		ippAttrKeyword("printer-state-reasons", "none"),
		ippAttrNoValue("printer-supply"),
		ippAttrNoValue("printer-supply-description"),
		ippAttrNoValue("printer-supply-info-uri"),
		ippAttrInteger("printer-up-time", int32(up)),
		ippAttrURI("printer-uri-supported", printerURI),
		ippAttrURI("printer-uuid", ippPrinterUUID(addressID)),
		ippAttrResolutions("pwg-raster-document-resolution-supported", 3, 300, 600),
		ippAttrKeyword("pwg-raster-document-sheet-back", "normal"),
		ippAttrKeyword("pwg-raster-document-type-supported", rasterTypes...),
		ippAttrInteger("queued-job-count", int32(s.ippQueuedJobCount(person, printer.ID))),
		ippAttrKeyword("sides-default", "one-sided"),
		ippAttrKeyword("sides-supported", sides...),
		ippAttrURIScheme("uri-security-supported", "tls"),
		ippAttrURIScheme("uri-authentication-supported", "none"),
		ippAttrKeyword("which-jobs-supported", "completed", "not-completed", "all"),
		// RFC 8011 and IPP Everywhere 1.1 additions.
		ippAttrKeyword("pdl-override-supported", "attempted"),
		ippAttrDateTime("printer-current-time", now),
		ippAttrKeyword("job-hold-until-default", "no-hold"),
		ippAttrKeyword("job-hold-until-supported", "no-hold"),
		ippAttrInteger("job-priority-default", 50),
		ippAttrInteger("job-priority-supported", 100),
		ippAttrKeyword("job-sheets-default", "none"),
		ippAttrKeyword("job-sheets-supported", "none"),
		ippAttrKeyword("multiple-document-handling-default", "separate-documents-collated-copies"),
		ippAttrKeyword("multiple-document-handling-supported", "separate-documents-collated-copies"),
		ippAttrInteger("number-up-default", 1),
		ippAttrInteger("number-up-supported", 1),
		ippAttrKeyword("print-scaling-default", "auto"),
		ippAttrKeyword("print-scaling-supported", "auto", "auto-fit", "fill", "fit", "none"),
	)
	return attrs
}

func (s *Service) ippQueuedJobCount(person, printerID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, j := range s.jobs {
		if j.Person != person || j.Printer != printerID {
			continue
		}
		switch j.State {
		case protocol.StateQueued, protocol.StateOffered, protocol.StatePrinting:
			n++
		}
	}
	return n
}

// --- IPP encoding helpers --------------------------------------------------

func ippOperationGroup() *ipp.Group {
	return &ipp.Group{
		Tag: ipp.DelimiterOperation,
		Attributes: []ipp.Attribute{
			ippAttrCharset("attributes-charset", "utf-8"),
			ippAttrNaturalLanguage("attributes-natural-language", "en"),
		},
	}
}

func ippIntValue(v int32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(v))
	return b
}

func ippRangeValue(lo, hi int32) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint32(b[0:4], uint32(lo))
	binary.BigEndian.PutUint32(b[4:8], uint32(hi))
	return b
}

func ippResolutionValue(x, y int32, units byte) []byte {
	b := make([]byte, 9)
	binary.BigEndian.PutUint32(b[0:4], uint32(x))
	binary.BigEndian.PutUint32(b[4:8], uint32(y))
	b[8] = units
	return b
}

func ippDateTimeValue(t time.Time) []byte {
	t = t.UTC()
	b := make([]byte, 11)
	year := t.Year()
	if year < 0 {
		year = 0
	}
	if year > 65535 {
		year = 65535
	}
	binary.BigEndian.PutUint16(b[0:2], uint16(year))
	b[2] = byte(t.Month())
	b[3] = byte(t.Day())
	b[4] = byte(t.Hour())
	b[5] = byte(t.Minute())
	b[6] = byte(t.Second())
	b[7] = byte(t.Nanosecond() / 100_000_000)
	b[8] = '+'
	b[9] = 0
	b[10] = 0
	return b
}

func ippAttrInteger(name string, v int32) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagInteger, Name: name, Values: [][]byte{ippIntValue(v)}}
}

func ippAttrEnum(name string, vals ...int32) ipp.Attribute {
	values := make([][]byte, 0, len(vals))
	for _, v := range vals {
		values = append(values, ippIntValue(v))
	}
	return ipp.Attribute{Tag: ipp.TagEnum, Name: name, Values: values}
}

func ippAttrBool(name string, v bool) ipp.Attribute {
	b := byte(0)
	if v {
		b = 1
	}
	return ipp.Attribute{Tag: ipp.TagBoolean, Name: name, Values: [][]byte{{b}}}
}

func ippAttrRange(name string, lo, hi int32) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagRangeOfInteger, Name: name, Values: [][]byte{ippRangeValue(lo, hi)}}
}

func ippAttrResolution(name string, x, y int32, units byte) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagResolution, Name: name, Values: [][]byte{ippResolutionValue(x, y, units)}}
}

func ippAttrResolutions(name string, units byte, values ...int32) ipp.Attribute {
	list := make([][]byte, 0, len(values))
	for _, v := range values {
		list = append(list, ippResolutionValue(v, v, units))
	}
	return ipp.Attribute{Tag: ipp.TagResolution, Name: name, Values: list}
}

func ippAttrDateTime(name string, t time.Time) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagDateTime, Name: name, Values: [][]byte{ippDateTimeValue(t)}}
}

func ippAttrKeyword(name string, vals ...string) ipp.Attribute {
	values := make([][]byte, 0, len(vals))
	for _, v := range vals {
		values = append(values, []byte(v))
	}
	return ipp.Attribute{Tag: ipp.TagKeyword, Name: name, Values: values}
}

func ippAttrName(name, v string) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagNameWithoutLanguage, Name: name, Values: [][]byte{[]byte(v)}}
}

func ippAttrText(name, v string) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagTextWithoutLanguage, Name: name, Values: [][]byte{[]byte(v)}}
}

func ippAttrURI(name, v string) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagURI, Name: name, Values: [][]byte{[]byte(v)}}
}

func ippAttrURIScheme(name, v string) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagURIScheme, Name: name, Values: [][]byte{[]byte(v)}}
}

func ippAttrCharset(name, v string) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagCharset, Name: name, Values: [][]byte{[]byte(v)}}
}

func ippAttrNaturalLanguage(name, v string) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagNaturalLanguage, Name: name, Values: [][]byte{[]byte(v)}}
}

func ippAttrMime(name string, vals ...string) ipp.Attribute {
	values := make([][]byte, 0, len(vals))
	for _, v := range vals {
		values = append(values, []byte(v))
	}
	return ipp.Attribute{Tag: ipp.TagMimeMediaType, Name: name, Values: values}
}

func ippAttrNoValue(name string) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagNoValue, Name: name, Values: [][]byte{{}}}
}

func ippAttrCollection(name string, body []byte) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagBegCollection, Name: name, Values: [][]byte{body}}
}

func ippAttrCollections(name string, bodies ...[]byte) ipp.Attribute {
	values := make([][]byte, 0, len(bodies))
	values = append(values, bodies...)
	return ipp.Attribute{Tag: ipp.TagBegCollection, Name: name, Values: values}
}

func ippCollectionBody(parts ...[]byte) []byte {
	var b []byte
	for _, p := range parts {
		b = append(b, p...)
	}
	b = append(b, byte(ipp.TagEndCollection), 0, 0, 0, 0)
	return b
}

func ippCollectionMember(tag ipp.ValueTag, name string, value []byte) []byte {
	b := make([]byte, 0, 1+2+len(name)+1+2+2+len(value))
	b = append(b, 0x4A, 0, 0, byte(len(name)>>8), byte(len(name)))
	b = append(b, name...)
	b = append(b, byte(tag), 0, 0, byte(len(value)>>8), byte(len(value)))
	b = append(b, value...)
	return b
}

func ippCollectionMemberCollection(name string, body []byte) []byte {
	b := make([]byte, 0, 1+2+len(name)+1+4+len(body))
	b = append(b, 0x4A, 0, 0, byte(len(name)>>8), byte(len(name)))
	b = append(b, name...)
	b = append(b, byte(ipp.TagBegCollection), 0, 0, 0, 0)
	b = append(b, body...)
	return b
}

func ippMediaSizeBody(paper string) []byte {
	x, y := int32(21000), int32(29700)
	if paper == protocol.PaperA3 {
		x, y = 29700, 42000
	}
	return ippCollectionBody(
		ippCollectionMember(ipp.TagInteger, "x-dimension", ippIntValue(x)),
		ippCollectionMember(ipp.TagInteger, "y-dimension", ippIntValue(y)),
	)
}

func ippMediaColBody(paper string) []byte {
	return ippCollectionBody(
		ippCollectionMemberCollection("media-size", ippMediaSizeBody(paper)),
		ippCollectionMember(ipp.TagKeyword, "media-size-name", []byte(standardMediaName(paper))),
		ippCollectionMember(ipp.TagInteger, "media-bottom-margin", ippIntValue(423)),
		ippCollectionMember(ipp.TagInteger, "media-left-margin", ippIntValue(423)),
		ippCollectionMember(ipp.TagInteger, "media-right-margin", ippIntValue(423)),
		ippCollectionMember(ipp.TagInteger, "media-top-margin", ippIntValue(423)),
		ippCollectionMember(ipp.TagKeyword, "media-source", []byte("auto")),
		ippCollectionMember(ipp.TagKeyword, "media-type", []byte("stationery")),
	)
}

// ippPrinterUUID returns the printer-uuid for a personal printer address. It
// is derived deterministically from the address record id, never from the
// printer id or the token, so the same address always gets the same uuid
// (including after a restart), two addresses of one printer get different
// uuids, and the uuid cannot be computed from the address or the token.
func ippPrinterUUID(addressID string) string {
	sum := sha256.Sum256([]byte("open-print-room-printer\x00" + addressID))
	var b [16]byte
	copy(b[:], sum[:16])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return "urn:uuid:" + h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
