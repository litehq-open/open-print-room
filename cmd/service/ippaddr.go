package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// maxAddressNameLength bounds the admin-given name of a personal printer
	// address.
	maxAddressNameLength = 60
	// defaultAddressName is shown for an address made before names existed.
	defaultAddressName = "Printer address"
)

// PrintAddressRecord is one admin-made personal printer address. Only the
// SHA-256 hash of the token is stored, on disk and in memory.
type PrintAddressRecord struct {
	ID         string     `json:"id"`
	Person     string     `json:"person"`
	Printer    string     `json:"printer"`
	Kind       string     `json:"kind,omitempty"`
	Name       string     `json:"name,omitempty"`
	TokenHash  string     `json:"token_hash"`
	Withdrawn  bool       `json:"withdrawn"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

// addressKind reads the stored kind. Old records without a kind are
// monochrome.
func addressKind(kind string) string {
	if kind == "color" {
		return "color"
	}
	return "monochrome"
}

// addressKindLabel is the short word shown to people for an address kind.
func addressKindLabel(kind string) string {
	if addressKind(kind) == "color" {
		return "color"
	}
	return "B&W"
}

// addressDisplayName is the name shown for an address. An address made before
// names existed has an empty name and is shown as "Printer address".
func addressDisplayName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return defaultAddressName
	}
	return name
}

// addressPrinterName is the printer name the IPP endpoint and the pages show
// for an address. A color address adds " color" to the configured name.
func addressPrinterName(name, kind string) string {
	if addressKind(kind) == "color" {
		return name + " color"
	}
	return name
}

// normalizeAddressName trims and checks an admin-given address name. The name
// is plain text, is at most 60 characters and must not contain control or
// format characters. An empty name is returned as-is so the caller can decide
// whether it is allowed.
func normalizeAddressName(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxAddressNameLength {
		return "", false
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			return "", false
		}
	}
	return name, true
}

// savePrintAddressesLocked writes every address record to
// data_dir/print_addresses.json atomically.
func (s *Service) savePrintAddressesLocked() error {
	if s.saveAddressesHook != nil {
		if err := s.saveAddressesHook(); err != nil {
			return err
		}
	}
	list := make([]*PrintAddressRecord, 0, len(s.printAddresses))
	for _, a := range s.printAddresses {
		list = append(list, a)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].ID < list[j].ID
	})
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(s.dataDir, "print_addresses.json"), data)
}

// loadPrintAddresses reads stored printer addresses at start.
func (s *Service) loadPrintAddresses() error {
	data, err := os.ReadFile(filepath.Join(s.dataDir, "print_addresses.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var list []*PrintAddressRecord
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	for _, a := range list {
		if a == nil || a.ID == "" {
			continue
		}
		s.printAddresses[a.ID] = a
		if a.TokenHash != "" {
			s.addrByHash[a.TokenHash] = a
		}
	}
	return nil
}

// makeAddressIDLocked returns an unused address id. The caller holds s.mu.
func (s *Service) makeAddressIDLocked() (string, error) {
	for i := 0; i < 8; i++ {
		part, err := randomHex(8)
		if err != nil {
			return "", err
		}
		id := "addr-" + part
		if _, exists := s.printAddresses[id]; !exists {
			return id, nil
		}
	}
	return "", errors.New("could not make an address id")
}
