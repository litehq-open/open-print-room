package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"html"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const uploadTimeLimit = 5 * time.Minute

func (s *Service) handleEnter(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writePlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		writePlain(w, http.StatusForbidden, "That pass is not valid.")
		return
	}
	pass := r.PostForm.Get("pass")
	if pass == "" {
		writePlain(w, http.StatusForbidden, "That pass is not valid.")
		return
	}
	person, printers, linkID, ok := s.acceptPass(pass)
	if !ok {
		writePlain(w, http.StatusForbidden, "That pass is not valid.")
		return
	}
	value, err := s.newMemberSession(person, printers, linkID)
	if err != nil {
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	setSessionCookie(w, cookieMember, value, s.sessionTTL, s.now())
	w.Header().Set("Location", "/")
	w.WriteHeader(http.StatusSeeOther)
}

// acceptPass checks a signed pass or a personal link token. Every failure is
// the same: the caller answers 403 with one plain message and no cookie.
// It returns the personal link id when the pass came from a link.
func (s *Service) acceptPass(pass string) (string, []string, string, bool) {
	now := s.now()
	if strings.Contains(pass, ".") {
		payload, err := protocol.VerifyPass([]byte(s.cfg.PassSecret), pass, now)
		if err != nil {
			return "", nil, "", false
		}
		if payload.Exp <= now.Unix() || payload.Exp > now.Add(passMaxAhead).Unix() {
			return "", nil, "", false
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.peopleSet[payload.Person] {
			return "", nil, "", false
		}
		printers, ok := allowedPrinters(payload.Printers, s.printersSnapshotLocked())
		if !ok {
			return "", nil, "", false
		}
		if _, used := s.usedJTI[payload.JTI]; used {
			return "", nil, "", false
		}
		s.usedJTI[payload.JTI] = payload.Exp
		if err := s.saveUsedJTILocked(); err != nil {
			delete(s.usedJTI, payload.JTI)
			return "", nil, "", false
		}
		return payload.Person, printers, "", true
	}

	hash := protocol.HashToken(pass)
	s.mu.Lock()
	defer s.mu.Unlock()
	link := s.linksByHash[hash]
	if link == nil || link.Withdrawn {
		return "", nil, "", false
	}
	if !s.peopleSet[link.Person] {
		return "", nil, "", false
	}
	printers, ok := allowedPrinters(link.Printers, s.printersSnapshotLocked())
	if !ok {
		return "", nil, "", false
	}
	return link.Person, printers, link.ID, true
}

// allowedPrinters keeps the allowed printer ids in order, without duplicates.
// Every id must be in the snapshot and at least one must remain.
func allowedPrinters(ids []string, printers []protocol.Printer) ([]string, bool) {
	out := make([]string, 0, len(ids))
	seen := make(map[string]bool)
	for _, id := range ids {
		if _, ok := printerIn(printers, id); !ok {
			return nil, false
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func (s *Service) handleLinkPage(w http.ResponseWriter, r *http.Request) {
	page := `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Open Print Room</title></head>
<body>
<h1>Open Print Room</h1>
<p>Paste your personal link token to continue.</p>
<form id="enter-form" method="post" action="/enter">
<p><label>Token <input id="pass" name="pass" type="text" autocomplete="off"></label></p>
<p><button type="submit">Continue</button></p>
</form>
<script>
(function () {
  var token = window.location.hash ? window.location.hash.slice(1) : "";
  if (token) {
    document.getElementById("pass").value = token;
    if (window.history && window.history.replaceState) {
      window.history.replaceState(null, "", window.location.pathname + window.location.search);
    }
    document.getElementById("enter-form").submit();
  }
})();
</script>
</body>
</html>
`
	writeHTML(w, http.StatusOK, page)
}

func (s *Service) handleMemberPage(w http.ResponseWriter, r *http.Request) {
	ms, ok := s.readMemberSession(w, r)
	if !ok {
		writePlain(w, http.StatusUnauthorized, "Please enter with a pass.")
		return
	}
	writeHTML(w, http.StatusOK, s.renderMemberPage(ms))
}

func (s *Service) renderMemberPage(ms memberSession) string {
	s.mu.Lock()
	printers := s.printersSnapshotLocked()
	jobs := make([]JobRecord, 0)
	printedPages := 0
	for _, j := range s.jobs {
		if j.Person != ms.Person {
			continue
		}
		jobs = append(jobs, *j)
		if j.State == protocol.StatePrinted {
			printedPages += j.Pages * j.Options.Copies
		}
	}
	s.mu.Unlock()
	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].CreatedAt.Equal(jobs[j].CreatedAt) {
			return jobs[i].ID < jobs[j].ID
		}
		return jobs[i].CreatedAt.Before(jobs[j].CreatedAt)
	})

	var b strings.Builder
	b.WriteString(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Open Print Room</title></head>
<body>
<h1>Open Print Room</h1>
`)
	uploadNumber, err := randomHex(16)
	if err != nil {
		uploadNumber = ""
	}
	b.WriteString("<p>Your printed pages: " + strconv.Itoa(printedPages) + "</p>\n")
	b.WriteString(`<h2>Upload a PDF</h2>
<form method="post" action="/jobs" enctype="multipart/form-data">
<input type="hidden" name="upload_id" value="` + html.EscapeString(uploadNumber) + `">
<p><label>Printer <select name="printer">`)
	for _, id := range ms.Printers {
		printer, ok := printerIn(printers, id)
		if !ok {
			continue
		}
		b.WriteString(`<option value="` + html.EscapeString(printer.ID) + `">` + html.EscapeString(printer.Name) + `</option>`)
	}
	b.WriteString(`</select></label></p>
<p><label>PDF <input type="file" name="file" accept="application/pdf"></label></p>
<p><label>Copies <input type="number" name="copies" value="1" min="1" max="99"></label></p>
<p><label>Color <select name="color"><option value="false" selected>no</option><option value="true">yes</option></select></label></p>
<p><label>Sides <select name="sides">` +
		`<option value="one-sided">one-sided</option>` +
		`<option value="two-sided-long-edge">two-sided long edge</option>` +
		`<option value="two-sided-short-edge">two-sided short edge</option>` +
		`</select></label></p>
<p><label>Paper <select name="paper"><option value="A4">A4</option><option value="A3">A3</option></select></label></p>
<p><button type="submit">Upload</button></p>
</form>
<h2>Your jobs</h2>
`)
	if len(jobs) == 0 {
		b.WriteString("<p>No jobs yet.</p>\n")
	}
	for _, j := range jobs {
		state := j.State
		if state == protocol.StateOffered {
			state = protocol.StatePrinting
		}
		b.WriteString("<div class=\"job\">\n")
		b.WriteString("<p>Job: " + html.EscapeString(j.ID) + "</p>\n")
		b.WriteString("<p>Printer: " + html.EscapeString(j.Printer) + "</p>\n")
		b.WriteString("<p>Options: paper " + html.EscapeString(j.Options.Paper) +
			", copies " + strconv.Itoa(j.Options.Copies) +
			", color " + strconv.FormatBool(j.Options.Color) +
			", duplex " + strconv.FormatBool(j.Options.Duplex) + "</p>\n")
		b.WriteString("<p>Pages: " + strconv.Itoa(j.Pages) + "</p>\n")
		b.WriteString("<p>Total pages: " + strconv.Itoa(j.Pages*j.Options.Copies) + "</p>\n")
		b.WriteString("<p>State: " + html.EscapeString(string(state)) + "</p>\n")
		if j.State == protocol.StateUnknown {
			b.WriteString("<p>We are not sure this printed. Please look at the printer.</p>\n")
			b.WriteString("<form method=\"post\" action=\"/jobs/" + html.EscapeString(j.ID) + "/again\">")
			b.WriteString("<button type=\"submit\">Print again</button></form>\n")
		}
		b.WriteString("</div>\n")
	}
	b.WriteString("</body>\n</html>\n")
	return b.String()
}

func (s *Service) handleUpload(w http.ResponseWriter, r *http.Request) {
	ms, ok := s.readMemberSession(w, r)
	if !ok {
		writePlain(w, http.StatusUnauthorized, "Please enter with a pass.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), uploadTimeLimit)
	defer cancel()
	r = r.WithContext(ctx)
	rc := http.NewResponseController(w)
	deadline := time.Now().Add(uploadTimeLimit)
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)
	limit := s.maxPDFSize + maxFormOverhead
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writePlain(w, http.StatusRequestEntityTooLarge, "That file is too large. The limit is 50 MB.")
			return
		}
		writePlain(w, http.StatusBadRequest, "The upload could not be read.")
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	uploadNumber := r.FormValue("upload_id")
	if len(uploadNumber) > 128 {
		writePlain(w, http.StatusBadRequest, "The upload could not be read.")
		return
	}

	printerID := r.FormValue("printer")
	if printerID == "" {
		writePlain(w, http.StatusBadRequest, "Choose a printer.")
		return
	}
	if !containsString(ms.Printers, printerID) {
		writePlain(w, http.StatusUnprocessableEntity, "That printer is not allowed for you.")
		return
	}
	printers := s.printersSnapshot()
	printer, ok := printerIn(printers, printerID)
	if !ok {
		writePlain(w, http.StatusUnprocessableEntity, "That printer is not known.")
		return
	}
	if !printer.PDFDirect {
		writePlain(w, http.StatusUnprocessableEntity, "That printer does not take PDF files directly.")
		return
	}

	copies, err := strconv.Atoi(r.FormValue("copies"))
	if err != nil {
		writePlain(w, http.StatusBadRequest, "Copies must be a whole number.")
		return
	}
	color := false
	if value := r.FormValue("color"); value != "" {
		parsed, ok := parseStrictBool(value)
		if !ok {
			writePlain(w, http.StatusBadRequest, "Color must be true or false.")
			return
		}
		color = parsed
	}
	duplex, binding := false, ""
	if sides := r.FormValue("sides"); sides != "" {
		switch sides {
		case "one-sided":
		case "two-sided-long-edge":
			duplex = true
		case "two-sided-short-edge":
			duplex = true
			binding = "short-edge"
		default:
			writePlain(w, http.StatusBadRequest, "Sides must be one-sided or two-sided.")
			return
		}
	} else if value := r.FormValue("duplex"); value != "" {
		var ok bool
		duplex, ok = parseStrictBool(value)
		if !ok {
			writePlain(w, http.StatusBadRequest, "Duplex must be true or false.")
			return
		}
	}
	paper := r.FormValue("paper")
	opts := protocol.Options{
		Paper:         paper,
		Copies:        copies,
		Color:         color,
		Duplex:        duplex,
		DuplexBinding: binding,
	}
	if err := opts.Validate(); err != nil {
		writePlain(w, http.StatusBadRequest, "The job options are not valid.")
		return
	}
	if !printerSupports(printer, opts) {
		writePlain(w, http.StatusUnprocessableEntity, "That printer does not support those options.")
		return
	}

	file, _, err := r.FormFile("file")
	if err != nil {
		writePlain(w, http.StatusBadRequest, "Choose a PDF file.")
		return
	}
	defer file.Close()
	pdf, err := io.ReadAll(io.LimitReader(file, s.maxPDFSize+1))
	if err != nil {
		writePlain(w, http.StatusBadRequest, "The upload could not be read.")
		return
	}
	if int64(len(pdf)) > s.maxPDFSize {
		writePlain(w, http.StatusRequestEntityTooLarge, "That file is too large. The limit is 50 MB.")
		return
	}
	if len(pdf) == 0 {
		writePlain(w, http.StatusUnprocessableEntity, "That PDF cannot be read.")
		return
	}
	pages, err := protocol.CountPages(pdf)
	if err != nil {
		if errors.Is(err, protocol.ErrLocked) {
			writePlain(w, http.StatusUnprocessableEntity, "That PDF is locked with a password.")
		} else {
			writePlain(w, http.StatusUnprocessableEntity, "That PDF cannot be read.")
		}
		return
	}
	if _, _, err := s.createJob(ms.Person, ms.Sid, uploadNumber, printerID, opts, pages, pdf); err != nil {
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	w.Header().Set("Location", "/")
	w.WriteHeader(http.StatusSeeOther)
}

// createJob stores a new job. If the same member session sends the same
// upload number again within a short time, it creates no second job and
// reports duplicate as true.
func (s *Service) createJob(person, sessionID, uploadNumber, printerID string, opts protocol.Options, pages int, pdf []byte) (*JobRecord, bool, error) {
	sum := sha256.Sum256(pdf)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	uploadKey := ""
	if uploadNumber != "" {
		keySum := sha256.Sum256([]byte(sessionID + "\x00" + uploadNumber))
		uploadKey = hex.EncodeToString(keySum[:])
		if rec, ok := s.uploads[uploadKey]; ok && rec.Person == person && now.Before(rec.Exp) {
			return nil, true, nil
		}
	}
	jobID, err := s.generateJobIDLocked()
	if err != nil {
		return nil, false, err
	}
	fileID, err := randomHex(16)
	if err != nil {
		return nil, false, err
	}
	j := &JobRecord{
		ID:         jobID,
		Person:     person,
		Company:    s.companyFor(person),
		Printer:    printerID,
		Options:    opts,
		Pages:      pages,
		TotalPages: pages * opts.Copies,
		State:      protocol.StateQueued,
		CreatedAt:  now,
		ExpiresAt:  now.Add(s.retention),
		FileID:     fileID,
		Size:       int64(len(pdf)),
		SHA256:     hex.EncodeToString(sum[:]),
	}
	if err := atomicWriteFile(s.blobPath(fileID), pdf); err != nil {
		return nil, false, err
	}
	if err := s.saveJobLocked(j); err != nil {
		s.removeBlobLocked(fileID)
		return nil, false, err
	}
	s.jobs[jobID] = j
	if uploadKey != "" {
		s.trimUploadsLocked(now, maxUploadRecords-1)
		s.uploads[uploadKey] = uploadRecord{JobID: jobID, Person: person, Exp: now.Add(uploadNumberTTL)}
		if err := s.saveUploadsLocked(); err != nil {
			// The job itself is already stored and queued, so it is safe to
			// only log this failure. The only thing lost is the one-time
			// upload number (the dedupe record), so a replay of that same
			// form could make a second job.
			s.logger.Printf("upload records could not be saved")
		}
	}
	s.signalLocked()
	s.logger.Printf("job %s queued", jobID)
	return j, false, nil
}

func (s *Service) handleJobPath(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/jobs/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] != "again" {
		writePlain(w, http.StatusNotFound, "Not found.")
		return
	}
	if r.Method != http.MethodPost {
		writePlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	ms, ok := s.readMemberSession(w, r)
	if !ok {
		writePlain(w, http.StatusUnauthorized, "Please enter with a pass.")
		return
	}
	jobID := parts[0]
	now := s.now()
	s.mu.Lock()
	old := s.jobs[jobID]
	if old == nil || old.Person != ms.Person {
		s.mu.Unlock()
		writePlain(w, http.StatusNotFound, "That job was not found.")
		return
	}
	if !containsString(ms.Printers, old.Printer) {
		s.mu.Unlock()
		writePlain(w, http.StatusUnprocessableEntity, "That printer is not allowed for you.")
		return
	}
	if old.State == protocol.StateExpired {
		s.mu.Unlock()
		writePlain(w, http.StatusGone, "The file for that job has expired.")
		return
	}
	if old.State != protocol.StateUnknown {
		s.mu.Unlock()
		writePlain(w, http.StatusConflict, "That job cannot be printed again.")
		return
	}
	if !now.Before(old.ExpiresAt) {
		updated := *old
		updated.State = protocol.StateExpired
		deleteFileID := updated.FileID
		updated.FileID = ""
		if err := s.saveJobLocked(&updated); err != nil {
			s.mu.Unlock()
			writePlain(w, http.StatusInternalServerError, "Something went wrong.")
			return
		}
		*old = updated
		s.removeBlobLocked(deleteFileID)
		s.mu.Unlock()
		writePlain(w, http.StatusGone, "The file for that job has expired.")
		return
	}
	pdf, err := os.ReadFile(s.blobPath(old.FileID))
	if err != nil {
		s.mu.Unlock()
		writePlain(w, http.StatusGone, "The file for that job has expired.")
		return
	}
	newJobID, err := s.generateJobIDLocked()
	if err != nil {
		s.mu.Unlock()
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	newFileID, err := randomHex(16)
	if err != nil {
		s.mu.Unlock()
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	sum := sha256.Sum256(pdf)
	created := s.now()
	nj := &JobRecord{
		ID:         newJobID,
		Person:     old.Person,
		Company:    s.companyFor(old.Person),
		Printer:    old.Printer,
		Options:    old.Options,
		Pages:      old.Pages,
		TotalPages: old.TotalPages,
		State:      protocol.StateQueued,
		CreatedAt:  created,
		ExpiresAt:  created.Add(s.retention),
		FileID:     newFileID,
		Size:       int64(len(pdf)),
		SHA256:     hex.EncodeToString(sum[:]),
	}
	if err := atomicWriteFile(s.blobPath(newFileID), pdf); err != nil {
		s.mu.Unlock()
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	if err := s.saveJobLocked(nj); err != nil {
		s.removeBlobLocked(newFileID)
		s.mu.Unlock()
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	s.jobs[newJobID] = nj
	// The member has acted: the old unknown job keeps its state, but its
	// file is no longer needed now that the new job has its own copy.
	if old.FileID != "" {
		oldUpdated := *old
		oldFileID := oldUpdated.FileID
		oldUpdated.FileID = ""
		if err := s.saveJobLocked(&oldUpdated); err != nil {
			s.logger.Printf("a job record could not be saved")
		} else {
			*old = oldUpdated
			s.removeBlobLocked(oldFileID)
		}
	}
	s.signalLocked()
	s.logger.Printf("job %s queued again from %s", newJobID, old.ID)
	s.mu.Unlock()
	w.Header().Set("Location", "/")
	w.WriteHeader(http.StatusSeeOther)
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func parseStrictBool(s string) (bool, bool) {
	switch s {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

func printerSupports(p protocol.Printer, opts protocol.Options) bool {
	supportsPaper := false
	for _, paper := range p.Paper {
		if paper == opts.Paper {
			supportsPaper = true
			break
		}
	}
	if !supportsPaper {
		return false
	}
	if opts.Color && !p.Color {
		return false
	}
	if opts.Duplex && !p.Duplex {
		return false
	}
	return true
}
