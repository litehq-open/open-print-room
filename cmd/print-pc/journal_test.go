package main

import (
	"bytes"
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

func TestJournalCorruptFileIsKeptAndDamaged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.json")
	corruptData := []byte(`{"entries":[{"job_id":"job-x","state":"abo`)
	if err := os.WriteFile(path, corruptData, 0o600); err != nil {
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
	if !j.Damaged() {
		t.Error("Damaged() = false, want true after a corrupt journal")
	}
	if len(j.Entries()) != 0 {
		t.Errorf("entries = %d, want 0 after a corrupt journal", len(j.Entries()))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("corrupt journal was removed: %v", err)
	}
	if !bytes.Equal(data, corruptData) {
		t.Errorf("corrupt journal was changed:\n got %q\nwant %q", data, corruptData)
	}
	if err := j.Put(journalEntry{JobID: "job-new", Attempt: 1, State: journalStateAboutToSend}); err == nil {
		t.Error("Put() on a damaged journal succeeded, want an error")
	}
	if err := j.RemoveJob("job-new"); err == nil {
		t.Error("RemoveJob() on a damaged journal succeeded, want an error")
	}
	if data, err = os.ReadFile(path); err != nil || !bytes.Equal(data, corruptData) {
		t.Errorf("damaged journal changed after refused writes: %q (err = %v)", data, err)
	}

	// Once an administrator removes the file, a fresh journal loads cleanly.
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove corrupt journal: %v", err)
	}
	fresh := NewJournal(path)
	if corrupt, err := fresh.Load(); err != nil || corrupt {
		t.Errorf("fresh Load() = (%v, %v), want false, nil", corrupt, err)
	}
	if fresh.Damaged() {
		t.Error("fresh journal is damaged after the corrupt file was removed")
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
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}

	j := NewJournal(path)
	corrupt, err := j.Load()
	if err != nil || corrupt {
		t.Fatalf("Load() = (%v, %v), want false, nil", corrupt, err)
	}
	if !j.Damaged() {
		t.Error("Damaged() = false after partial entries, want true")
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
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read journal after Load: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("partial journal was rewritten:\n got %s\nwant %s", after, before)
	}
}

func TestJournalDuplicateKeyKeepsAdvancedState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.json")
	job := journalTestJob("job-4f2a")
	writeJournalJSON(t, path, journalFile{Entries: []journalEntry{
		{JobID: job.JobID, Attempt: 1, State: journalStateAboutToSend},
		{JobID: job.JobID, Attempt: 1, State: journalStateNeverSent, Job: &job},
		{JobID: job.JobID, Attempt: 2, State: journalStateNeverSent, Job: &job},
		{JobID: job.JobID, Attempt: 2, State: journalStateSent},
		{JobID: job.JobID, Attempt: 3, State: journalStateSent},
		{JobID: job.JobID, Attempt: 3, State: journalStateReported, Result: protocol.ResultPrinted},
	}})

	j := NewJournal(path)
	corrupt, err := j.Load()
	if err != nil || corrupt {
		t.Fatalf("Load() = (%v, %v), want false, nil", corrupt, err)
	}
	want := map[int]string{
		1: journalStateAboutToSend,
		2: journalStateSent,
		3: journalStateReported,
	}
	entries := j.Entries()
	if len(entries) != len(want) {
		t.Fatalf("entries = %d, want %d", len(entries), len(want))
	}
	for _, e := range entries {
		if state, ok := want[e.Attempt]; !ok || e.State != state {
			t.Errorf("attempt %d state = %q, want %q", e.Attempt, e.State, state)
		}
	}
	got, ok := j.Lookup(job.JobID)
	if !ok || got.Attempt != 3 || got.State != journalStateReported {
		t.Errorf("Lookup() = (%+v, %v), want attempt 3 state reported", got, ok)
	}
}
