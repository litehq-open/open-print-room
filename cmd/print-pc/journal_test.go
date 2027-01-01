package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func journalTestJob(jobID string) protocol.Job {
	return protocol.Job{
		JobID:     jobID,
		PrinterID: "harbour-front",
		Pages:     1,
		Copies:    1,
		Color:     true,
		Duplex:    true,
		Paper:     protocol.PaperA4,
		Size:      100,
		SHA256:    strings.Repeat("a", 64),
	}
}

func writeJournalJSON(t *testing.T, path string, file journalFile) {
	t.Helper()
	data, err := json.Marshal(file)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write journal: %v", err)
	}
}

func TestJournalPutLoadRemoveAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.json")
	j := NewJournal(path)

	job := journalTestJob("job-4f2a")
	entry := journalEntry{
		JobID:        job.JobID,
		Attempt:      1,
		State:        journalStateNeverSent,
		Job:          &job,
		PagesPrinted: 2,
	}
	if err := j.Put(entry); err != nil {
		t.Fatalf("Put() error = %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	var file journalFile
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("journal file is not valid JSON: %v", err)
	}
	if len(file.Entries) != 1 || file.Entries[0].JobID != job.JobID {
		t.Fatalf("journal file entries = %+v, want job %q", file.Entries, job.JobID)
	}
	if _, err := os.Stat(path + ".new"); !os.IsNotExist(err) {
		t.Errorf("temporary journal file left behind (err = %v)", err)
	}

	// A stale temporary file must never be read instead of the journal.
	if err := os.WriteFile(path+".new", []byte(`{"entries":[{"job_id":"stale","state":"about_to_send"}]}`), 0o600); err != nil {
		t.Fatalf("write stale journal temp: %v", err)
	}

	loaded := NewJournal(path)
	corrupt, err := loaded.Load()
	if err != nil || corrupt {
		t.Fatalf("Load() = (%v, %v), want false, nil", corrupt, err)
	}
	got, ok := loaded.Lookup(job.JobID)
	if !ok {
		t.Fatal("Lookup() did not find the job")
	}
	if got.State != journalStateNeverSent || got.PagesPrinted != 2 || got.Job == nil || got.Job.JobID != job.JobID {
		t.Errorf("loaded entry = %+v", got)
	}
	if _, ok := loaded.Lookup("stale"); ok {
		t.Error("Load() read the stale temporary file")
	}

	if err := loaded.RemoveJob(job.JobID); err != nil {
		t.Fatalf("RemoveJob() error = %v", err)
	}
	if _, ok := loaded.Lookup(job.JobID); ok {
		t.Error("job is still in the journal after RemoveJob()")
	}
	reloaded := NewJournal(path)
	if _, err := reloaded.Load(); err != nil {
		t.Fatalf("Load() after RemoveJob() error = %v", err)
	}
	if len(reloaded.Entries()) != 0 {
		t.Errorf("journal has %d entries after RemoveJob(), want 0", len(reloaded.Entries()))
	}
}

func TestJournalKeyedByJobAndAttempt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.json")
	j := NewJournal(path)
	job := journalTestJob("job-4f2a")
	first := journalEntry{JobID: job.JobID, Attempt: 1, State: journalStateAboutToSend, Job: &job}
	second := journalEntry{JobID: job.JobID, Attempt: 2, State: journalStateSent, Job: &job}
	if err := j.Put(first); err != nil {
		t.Fatalf("Put(first) error = %v", err)
	}
	if err := j.Put(second); err != nil {
		t.Fatalf("Put(second) error = %v", err)
	}
	if len(j.Entries()) != 2 {
		t.Fatalf("entries = %d, want 2 (one per attempt)", len(j.Entries()))
	}
	got, ok := j.Lookup(job.JobID)
	if !ok || got.Attempt != 2 || got.State != journalStateSent {
		t.Errorf("Lookup() = (%+v, %v), want attempt 2 state sent", got, ok)
	}
	if err := j.RemoveJob(job.JobID); err != nil {
		t.Fatalf("RemoveJob() error = %v", err)
	}
	if len(j.Entries()) != 0 {
		t.Errorf("entries = %d after RemoveJob(), want 0", len(j.Entries()))
	}
}

func TestJournalCorruptFileIsClearedSafely(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.json")
	if err := os.WriteFile(path, []byte(`{"entries":[{"job_id":"job-x","state":"abo`), 0o600); err != nil {
		t.Fatalf("write corrupt journal: %v", err)
	}
	j := NewJournal(path)
	corrupt, err := j.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !corrupt {
		t.Error("Load() corrupt = false, want true")
	}
	if len(j.Entries()) != 0 {
		t.Errorf("entries = %d, want 0 after a corrupt journal", len(j.Entries()))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read cleared journal: %v", err)
	}
	var file journalFile
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("cleared journal is not valid JSON: %v", err)
	}
	if len(file.Entries) != 0 {
		t.Errorf("cleared journal has %d entries, want 0", len(file.Entries))
	}
}

func TestJournalSkipsPartialEntries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.json")
	goodJob := journalTestJob("job-good")
	writeJournalJSON(t, path, journalFile{Entries: []journalEntry{
		{JobID: goodJob.JobID, Attempt: 1, State: journalStateNeverSent, Job: &goodJob},
		{JobID: "job-missing-offer", Attempt: 1, State: journalStateNeverSent},
		{JobID: "job-mystery", Attempt: 1, State: "mystery"},
		{JobID: "job-bad-result", Attempt: 1, State: journalStateReported, Result: "done"},
		{JobID: "", Attempt: 1, State: journalStateAboutToSend},
		{JobID: "job-zero-attempt", Attempt: 0, State: journalStateAboutToSend},
	}})

	j := NewJournal(path)
	corrupt, err := j.Load()
	if err != nil || corrupt {
		t.Fatalf("Load() = (%v, %v), want false, nil", corrupt, err)
	}
	if len(j.Entries()) != 1 {
		t.Fatalf("entries = %d, want only the valid entry", len(j.Entries()))
	}
	if _, ok := j.Lookup(goodJob.JobID); !ok {
		t.Error("valid entry was dropped")
	}
	for _, bad := range []string{"job-missing-offer", "job-mystery", "job-bad-result", "job-zero-attempt"} {
		if _, ok := j.Lookup(bad); ok {
			t.Errorf("invalid entry %q was kept", bad)
		}
	}
}
