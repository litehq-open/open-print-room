package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

// Journal states for one claimed job. A job moves from never_sent to
// about_to_send before the spooler call, then to sent after the spooler call,
// then to reported before the report is sent. Every change is written with
// fsync and an atomic rename so a crash leaves either the old or the new entry.
const (
	journalStateNeverSent   = "never_sent"
	journalStateAboutToSend = "about_to_send"
	journalStateSent        = "sent"
	journalStateReported    = "reported"
)

// journalEntry is the local record of one job attempt. TempFile is the base
// name of the downloaded PDF in TempDir, never a path from outside and never
// logged.
type journalEntry struct {
	JobID        string        `json:"job_id"`
	Attempt      int           `json:"attempt"`
	State        string        `json:"state"`
	Job          *protocol.Job `json:"job,omitempty"`
	TempFile     string        `json:"temp_file,omitempty"`
	Result       string        `json:"result,omitempty"`
	PagesPrinted int           `json:"pages_printed,omitempty"`
	EventPages   *int          `json:"event_pages,omitempty"`
	Detail       string        `json:"detail,omitempty"`
}

type journalFile struct {
	Entries []journalEntry `json:"entries"`
}

// Journal is the local record of jobs the print PC has claimed, keyed by job
// id and attempt number. A journal that cannot be read in full is marked
// damaged: its file is kept untouched and nothing may be printed until an
// administrator fixes or removes it.
type Journal struct {
	mu      sync.Mutex
	path    string
	entries map[string]journalEntry
	loaded  bool
	damaged bool
}

// NewJournal returns an empty journal that reads and writes path.
func NewJournal(path string) *Journal {
	return &Journal{path: path, entries: make(map[string]journalEntry)}
}

func journalKey(jobID string, attempt int) string {
	return jobID + "#" + strconv.Itoa(attempt)
}

// validJournalEntry accepts only entries that are safe to act on. An entry
// that cannot be understood is skipped by Load so a partial or corrupt record
// can never cause a job to be spooled.
func validJournalEntry(e journalEntry) bool {
	if e.JobID == "" || e.Attempt <= 0 {
		return false
	}
	if strings.ContainsAny(e.JobID, `/\`) || e.JobID == "." || e.JobID == ".." {
		return false
	}
	switch e.State {
	case journalStateNeverSent:
		if e.Job == nil || e.Job.JobID != e.JobID {
			return false
		}
		opts := protocol.Options{
			Paper:         e.Job.Paper,
			Copies:        e.Job.Copies,
			Color:         e.Job.Color,
			Duplex:        e.Job.Duplex,
			DuplexBinding: e.Job.DuplexBinding,
		}
		if opts.Validate() != nil {
			return false
		}
		if e.Job.Size <= 0 || e.Job.Size > maxPDFBytes {
			return false
		}
		if strings.TrimSpace(e.Job.SHA256) == "" {
			return false
		}
		return true
	case journalStateAboutToSend, journalStateSent:
		return true
	case journalStateReported:
		switch e.Result {
		case protocol.ResultPrinted, protocol.ResultFailed, protocol.ResultUnknown:
			return true
		}
		return false
	}
	return false
}

// Load reads the journal file into memory. A missing file is an empty journal.
// A file that cannot be parsed, or that holds an entry that cannot be
// understood, is reported as damaged. A damaged journal is never cleared or
// rewritten: the file is kept and no job may be spooled until an administrator
// fixes or removes it.
func (j *Journal) Load() (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.loadLocked()
}

func (j *Journal) loadLocked() (bool, error) {
	j.loaded = true
	j.damaged = false

	data, err := os.ReadFile(j.path)
	if errors.Is(err, os.ErrNotExist) {
		j.entries = make(map[string]journalEntry)
		return false, nil
	}
	if err != nil {
		j.entries = make(map[string]journalEntry)
		j.damaged = true
		return true, err
	}

	var file journalFile
	if err := json.Unmarshal(data, &file); err != nil {
		j.entries = make(map[string]journalEntry)
		j.damaged = true
		return true, nil
	}

	entries := make(map[string]journalEntry)
	skipped := false
	for _, e := range file.Entries {
		if !validJournalEntry(e) {
			skipped = true
			continue
		}
		key := journalKey(e.JobID, e.Attempt)
		if old, ok := entries[key]; ok && journalStateRank(old.State) >= journalStateRank(e.State) {
			continue
		}
		entries[key] = e
	}
	j.entries = entries
	if skipped {
		j.damaged = true
	}
	return false, nil
}

// journalStateRank orders journal states so that a duplicate key in the file
// keeps the most advanced state: never_sent < about_to_send < sent < reported.
func journalStateRank(state string) int {
	switch state {
	case journalStateNeverSent:
		return 1
	case journalStateAboutToSend:
		return 2
	case journalStateSent:
		return 3
	case journalStateReported:
		return 4
	default:
		return 0
	}
}

// Damaged reports whether the last load found the journal file unreadable or
// partial. While damaged, no job may be spooled and the file is not rewritten.
func (j *Journal) Damaged() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.damaged
}

// EnsureLoaded reads the journal once when the caller has not loaded it yet.
// A damaged journal is read again on every call so that an administrator can
// fix or remove the file while the service is running.
func (j *Journal) EnsureLoaded() (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.loaded && !j.damaged {
		return false, nil
	}
	return j.loadLocked()
}

// Lookup returns the newest attempt recorded for jobID.
func (j *Journal) Lookup(jobID string) (journalEntry, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var best journalEntry
	found := false
	for _, e := range j.entries {
		if e.JobID != jobID {
			continue
		}
		if !found || e.Attempt > best.Attempt {
			best = e
			found = true
		}
	}
	return best, found
}

// Put stores entry and writes the journal with fsync and an atomic rename. It
// refuses to write a damaged journal so the damaged file is kept for an
// administrator.
func (j *Journal) Put(entry journalEntry) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.damaged {
		return errors.New("journal file is damaged")
	}
	if entry.Attempt <= 0 {
		entry.Attempt = 1
	}
	key := journalKey(entry.JobID, entry.Attempt)
	old, hadOld := j.entries[key]
	j.entries[key] = entry
	if err := j.saveLocked(); err != nil {
		if hadOld {
			j.entries[key] = old
		} else {
			delete(j.entries, key)
		}
		return err
	}
	return nil
}

// RemoveJob deletes every attempt for jobID and writes the journal. It refuses
// to write a damaged journal so the damaged file is kept for an administrator.
func (j *Journal) RemoveJob(jobID string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.damaged {
		return errors.New("journal file is damaged")
	}
	removed := make(map[string]journalEntry)
	for key, e := range j.entries {
		if e.JobID == jobID {
			removed[key] = e
			delete(j.entries, key)
		}
	}
	if len(removed) == 0 {
		return nil
	}
	if err := j.saveLocked(); err != nil {
		for key, e := range removed {
			j.entries[key] = e
		}
		return err
	}
	return nil
}

// Entries returns a sorted copy of every entry.
func (j *Journal) Entries() []journalEntry {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.sortedLocked()
}

func (j *Journal) sortedLocked() []journalEntry {
	out := make([]journalEntry, 0, len(j.entries))
	for _, e := range j.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].JobID != out[b].JobID {
			return out[a].JobID < out[b].JobID
		}
		return out[a].Attempt < out[b].Attempt
	})
	return out
}

// saveLocked writes the whole journal to a new file, fsyncs it, renames it
// over the journal and fsyncs the folder when the system allows it.
func (j *Journal) saveLocked() error {
	if j.path == "" {
		return errors.New("journal path is empty")
	}
	dir := filepath.Dir(j.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file := journalFile{Entries: j.sortedLocked()}
	data, err := json.Marshal(file)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp := j.path + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, j.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	syncDir(dir)
	return nil
}

// syncDir flushes the folder entry after a rename. It is best effort because
// some systems do not allow a folder to be opened for syncing.
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	defer d.Close()
	_ = d.Sync()
}
