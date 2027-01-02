package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

// JobRecord is one stored job. It never holds the uploaded file name or the
// file contents: the PDF lives in a separate blob under a random id.
// PrintedLocalDate is the local calendar date (YYYY-MM-DD) of PrintedAt in
// the building time zone that was set when the job was printed. It fixes the
// job's day, week and month so a later zone change never moves it.
type JobRecord struct {
	ID               string           `json:"id"`
	Person           string           `json:"person"`
	Company          string           `json:"company,omitempty"`
	Printer          string           `json:"printer"`
	Options          protocol.Options `json:"options"`
	Pages            int              `json:"pages"`
	TotalPages       int              `json:"total_pages"`
	State            protocol.State   `json:"state"`
	CreatedAt        time.Time        `json:"created_at"`
	ExpiresAt        time.Time        `json:"expires_at"`
	OfferedTo        string           `json:"offered_to,omitempty"`
	OfferedAt        *time.Time       `json:"offered_at,omitempty"`
	FileID           string           `json:"file_id"`
	Size             int64            `json:"size"`
	SHA256           string           `json:"sha256"`
	Reported         bool             `json:"reported,omitempty"`
	Result           string           `json:"result,omitempty"`
	PagesPrinted     int              `json:"pages_printed,omitempty"`
	EventPages       *int             `json:"event_pages"`
	Mismatch         bool             `json:"mismatch,omitempty"`
	Detail           string           `json:"detail,omitempty"`
	PrintedAt        *time.Time       `json:"printed_at,omitempty"`
	PrintedLocalDate string           `json:"printed_local_date,omitempty"`
}

// LinkRecord is one admin-made personal link. Only the SHA-256 hash of the
// token is stored.
type LinkRecord struct {
	ID        string    `json:"id"`
	Person    string    `json:"person"`
	Printers  []string  `json:"printers"`
	TokenHash string    `json:"token_hash"`
	Withdrawn bool      `json:"withdrawn"`
	CreatedAt time.Time `json:"created_at"`
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// atomicWriteFile writes data to a temp file in the same folder and renames
// it into place. On Windows a rename over an existing file fails, so the
// old file is removed and the rename is retried.
func atomicWriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		if removeErr := os.Remove(path); removeErr != nil && !os.IsNotExist(removeErr) {
			return err
		}
		if retryErr := os.Rename(tmpName, path); retryErr != nil {
			return retryErr
		}
	}
	cleanup = false
	return nil
}

func (s *Service) jobPath(jobID string) string {
	return filepath.Join(s.dataDir, "jobs", jobID+".json")
}

func (s *Service) blobPath(fileID string) string {
	return filepath.Join(s.dataDir, "files", fileID+".pdf")
}

func (s *Service) removeBlobLocked(fileID string) {
	if fileID == "" {
		return
	}
	_ = os.Remove(s.blobPath(fileID))
}

func (s *Service) loadJobs() error {
	dir := filepath.Join(s.dataDir, "jobs")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) < 6 || name[len(name)-5:] != ".json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		var j JobRecord
		if err := json.Unmarshal(data, &j); err != nil {
			return err
		}
		if j.ID == "" {
			continue
		}
		if j.State == "" {
			j.State = protocol.StateQueued
		}
		s.jobs[j.ID] = &j
	}
	return nil
}

func (s *Service) loadLinks() error {
	data, err := os.ReadFile(filepath.Join(s.dataDir, "links.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var list []*LinkRecord
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	for _, l := range list {
		if l == nil || l.ID == "" {
			continue
		}
		s.links[l.ID] = l
		if l.TokenHash != "" {
			s.linksByHash[l.TokenHash] = l
		}
	}
	return nil
}

func (s *Service) loadUsedJTI() error {
	data, err := os.ReadFile(filepath.Join(s.dataDir, "used_jti.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var used map[string]int64
	if err := json.Unmarshal(data, &used); err != nil {
		return err
	}
	for k, v := range used {
		s.usedJTI[k] = v
	}
	return nil
}

func (s *Service) loadUploads() error {
	data, err := os.ReadFile(filepath.Join(s.dataDir, "uploads.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var stored map[string]uploadRecord
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	for key, rec := range stored {
		if key == "" || rec.JobID == "" || rec.Person == "" {
			continue
		}
		s.uploads[key] = rec
	}
	return nil
}
