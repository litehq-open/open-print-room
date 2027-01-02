package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const latestPrintPCVersion = "1.0.0"
const pairingLifetime = 15 * time.Minute
const pairingAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"
const pairingRateWindow = time.Minute
const pairingRateLimit = 10
const pairingFailureIPs = 1024
const maxPairedPrinterNameLength = 60

var errTooManyPairingCodes = errors.New("too many pairing codes")

const (
	pairPrinterNameRequiredMessage = "A printer name is required."
	pairPrinterNameRefusedMessage  = "The printer name was refused. Use only letters, digits, space and -_.()/&, at most 60 characters."
	pairPrinterQueueTooLongMessage = "The printer queue name is too long."
	pairPrinterNameExistsMessage   = "A printer with this name already exists."
)

type pairingRecord struct {
	Hash    string    `json:"hash"`
	Expires time.Time `json:"expires"`
	Used    bool      `json:"used"`
	Printer string    `json:"printer,omitempty"`
	Label   string    `json:"label,omitempty"`
}

type usedPairingCode struct {
	Hash    string    `json:"hash"`
	Expires time.Time `json:"expires"`
}

type printerWithdrawal struct {
	Printer string    `json:"printer"`
	PrintPC string    `json:"print_pc,omitempty"`
	At      time.Time `json:"at"`
}

// pairedPrinterRecord is a printer created by pairing. Its ownership lives
// apart from the print computer that first created it, so withdrawing that
// computer while another remains bound does not lose the printer.
type pairedPrinterRecord struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Color bool   `json:"color,omitempty"`
}

type printPCStore struct {
	PrintPCs       []PrintPCConfig       `json:"print_pcs"`
	PairedPrinters []pairedPrinterRecord `json:"paired_printers,omitempty"`
	UsedCodes      []usedPairingCode     `json:"used_codes,omitempty"`
	Withdrawals    []printerWithdrawal   `json:"withdrawals,omitempty"`
}

type pairRequest struct {
	Code        string `json:"code"`
	Version     string `json:"version"`
	Queue       string `json:"queue"`
	PrinterName string `json:"printer_name"`
	Color       bool   `json:"color"`
}

type pairResponse struct {
	PrintPCID   string `json:"print_pc_id"`
	PrinterID   string `json:"printer_id"`
	PrinterName string `json:"printer_name"`
	Token       string `json:"token"`
}

func (s *Service) addPairedPrinterLocked(p pairedPrinterRecord) {
	if s.pairedPrinterIDs == nil {
		s.pairedPrinterIDs = make(map[string]bool)
	}
	if _, exists := s.printersByID[p.ID]; exists {
		return
	}
	s.printersByID[p.ID] = protocol.Printer{ID: p.ID, Name: p.Name, Paper: []string{protocol.PaperA4}, Color: p.Color, PDFDirect: true}
	s.printers = append(s.printers, s.printersByID[p.ID])
	s.pairedPrinterIDs[p.ID] = true
	s.pairedPrinters = append(s.pairedPrinters, p)
}

func (s *Service) loadPairings() error {
	used := map[string]bool{}
	pcsData, pcsErr := os.ReadFile(filepath.Join(s.dataDir, "print_pcs.json"))
	if pcsErr == nil {
		var store printPCStore
		trimmed := strings.TrimSpace(string(pcsData))
		if strings.HasPrefix(trimmed, "[") {
			if err := json.Unmarshal(pcsData, &store.PrintPCs); err != nil {
				return err
			}
		} else if err := json.Unmarshal(pcsData, &store); err != nil {
			return err
		}
		known := map[string]bool{}
		for _, pc := range s.printPCs {
			known[pc.ID] = true
		}
		for _, pc := range store.PrintPCs {
			if known[pc.ID] {
				// A config-file computer keeps its config settings; only
				// its heartbeat state is restored.
				for i := range s.printPCs {
					if s.printPCs[i].ID == pc.ID {
						s.printPCs[i].Version = pc.Version
						s.printPCs[i].LastSeen = pc.LastSeen
					}
				}
				continue
			}
			// Only paired computers are stored in full. A non-paired entry
			// for an id that is no longer in the config is never revived.
			if !pc.Paired {
				continue
			}
			s.printPCs = append(s.printPCs, pc)
		}
		for _, p := range store.PairedPrinters {
			s.addPairedPrinterLocked(p)
		}
		for _, code := range store.UsedCodes {
			used[code.Hash] = true
			if s.now().Before(code.Expires) {
				s.usedPairingCodes = append(s.usedPairingCodes, code)
			}
		}
		s.withdrawals = append(s.withdrawals, store.Withdrawals...)
	} else if !os.IsNotExist(pcsErr) {
		return pcsErr
	}
	// Older data files have no paired printer list; rebuild those printers
	// from the paired print computers that still point at them.
	for _, pc := range s.printPCs {
		if !pc.Paired || !pc.CreatedPrinter {
			continue
		}
		if _, ok := s.printersByID[pc.Printer]; ok {
			continue
		}
		s.addPairedPrinterLocked(pairedPrinterRecord{ID: pc.Printer, Name: pc.PrinterName, Color: pc.PrinterColor})
	}
	// A paired printer is kept only while a paired print computer is bound to
	// it. Config-file printers are never in pairedPrinterIDs and stay.
	bound := map[string]bool{}
	for _, pc := range s.printPCs {
		if pc.Paired {
			bound[pc.Printer] = true
		}
	}
	keptPaired := make([]pairedPrinterRecord, 0, len(s.pairedPrinters))
	for _, p := range s.pairedPrinters {
		if !bound[p.ID] {
			delete(s.pairedPrinterIDs, p.ID)
			s.removePrinterLocked(p.ID)
			continue
		}
		keptPaired = append(keptPaired, p)
	}
	s.pairedPrinters = keptPaired

	data, err := os.ReadFile(filepath.Join(s.dataDir, "pairing.json"))
	var rows []pairingRecord
	if os.IsNotExist(err) {
		err = nil
	} else if err != nil {
		return err
	} else if err = json.Unmarshal(data, &rows); err != nil {
		return err
	}
	now := s.now()
	for _, row := range rows {
		if now.Before(row.Expires) {
			if used[row.Hash] {
				row.Used = true
			}
			s.pairings = append(s.pairings, row)
		}
	}
	if len(s.pairings) != len(rows) {
		// Best-effort cleanup; consumed hashes in print_pcs.json still win.
		_ = s.savePairingsLocked()
	}
	return nil
}

func (s *Service) savePairingsLocked() error {
	if s.savePairingsHook != nil {
		if e := s.savePairingsHook(); e != nil {
			return e
		}
	}
	b, e := json.MarshalIndent(s.pairings, "", "  ")
	if e != nil {
		return e
	}
	return atomicWriteFile(filepath.Join(s.dataDir, "pairing.json"), b)
}

// storedPrintPCs returns the print computer records that belong in
// print_pcs.json. Paired computers are stored in full. Config-file computers
// are stored only as their heartbeat version and last-seen time, so those
// survive a restart without a removed config entry being resurrected.
func storedPrintPCs(pcs []PrintPCConfig) []PrintPCConfig {
	out := make([]PrintPCConfig, 0, len(pcs))
	for _, pc := range pcs {
		if pc.Paired {
			out = append(out, pc)
			continue
		}
		if pc.Version == "" && pc.LastSeen.IsZero() {
			continue
		}
		out = append(out, PrintPCConfig{
			ID:       pc.ID,
			Version:  pc.Version,
			LastSeen: pc.LastSeen,
		})
	}
	return out
}

func (s *Service) writePrintPCStoreLocked(store printPCStore) error {
	if s.savePrintPCsHook != nil {
		if e := s.savePrintPCsHook(); e != nil {
			return e
		}
	}
	store.PrintPCs = storedPrintPCs(store.PrintPCs)
	b, e := json.MarshalIndent(store, "", "  ")
	if e != nil {
		return e
	}
	return atomicWriteFile(filepath.Join(s.dataDir, "print_pcs.json"), b)
}

func (s *Service) savePrintPCsLocked() error {
	return s.writePrintPCStoreLocked(printPCStore{PrintPCs: s.printPCs, PairedPrinters: s.pairedPrinters, UsedCodes: s.usedPairingCodes, Withdrawals: s.withdrawals})
}

func (s *Service) reservePairAttemptLocked(ip string, now time.Time) int {
	cut := now.Add(-pairingRateWindow)
	for key, times := range s.pairFailures {
		kept := times[:0]
		for _, t := range times {
			if t.After(cut) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(s.pairFailures, key)
		} else {
			s.pairFailures[key] = kept
		}
	}
	if _, ok := s.pairFailures[ip]; !ok && len(s.pairFailures) >= pairingFailureIPs {
		var oldestIP string
		var oldest time.Time
		for key, times := range s.pairFailures {
			if len(times) > 0 && (oldest.IsZero() || times[len(times)-1].Before(oldest)) {
				oldestIP, oldest = key, times[len(times)-1]
			}
		}
		if oldestIP != "" {
			delete(s.pairFailures, oldestIP)
		}
	}
	s.pairFailures[ip] = append(s.pairFailures[ip], now)
	return len(s.pairFailures[ip])
}

func (s *Service) removePrinterLocked(id string) {
	delete(s.printersByID, id)
	for i, p := range s.printers {
		if p.ID == id {
			s.printers = append(s.printers[:i], s.printers[i+1:]...)
			break
		}
	}
}

func normalizePairCode(code string) (string, bool) {
	var b strings.Builder
	for _, c := range code {
		switch {
		case c >= 'a' && c <= 'z':
			c -= 'a' - 'A'
		case c >= 'A' && c <= 'Z', c >= '2' && c <= '9':
		case c == '-' || c == ' ':
			continue
		default:
			return "", false
		}
		if !strings.ContainsRune(pairingAlphabet, c) {
			return "", false
		}
		b.WriteRune(c)
	}
	if b.Len() != 10 {
		return "", false
	}
	return b.String(), true
}

func hashPairCode(code string) string {
	h := sha256.Sum256([]byte(code))
	return hex.EncodeToString(h[:])
}

func displayPairCode(code string) string {
	if len(code) == 10 {
		return code[:5] + "-" + code[5:]
	}
	return code
}

func randomPairCode() (string, error) {
	var b strings.Builder
	for i := 0; i < 10; i++ {
		n, e := rand.Int(rand.Reader, big.NewInt(int64(len(pairingAlphabet))))
		if e != nil {
			return "", e
		}
		b.WriteByte(pairingAlphabet[n.Int64()])
	}
	return b.String(), nil
}

func randomPairSecret() (string, error) {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	return hex.EncodeToString(b), nil
}

func uniqueGeneratedID(prefix string, used func(string) bool, generate func() (string, error)) (string, error) {
	for i := 0; i < 128; i++ {
		raw, e := generate()
		if e != nil {
			return "", e
		}
		if len(raw) < 8 {
			return "", os.ErrInvalid
		}
		id := prefix + raw[:8]
		if !used(id) {
			return id, nil
		}
	}
	return "", os.ErrInvalid
}

func (s *Service) generateIDRaw() (string, error) {
	if s.newIDSecret != nil {
		return s.newIDSecret()
	}
	return randomPairSecret()
}

func (s *Service) uniquePrintPCIDLocked() (string, error) {
	return uniqueGeneratedID("pc-", func(id string) bool {
		for _, pc := range s.printPCs {
			if pc.ID == id {
				return true
			}
		}
		for _, pc := range s.cfg.PrintPCs {
			if pc.ID == id {
				return true
			}
		}
		return false
	}, s.generateIDRaw)
}

func (s *Service) uniquePrinterIDLocked() (string, error) {
	return uniqueGeneratedID("printer-", func(id string) bool {
		if _, ok := s.printersByID[id]; ok {
			return true
		}
		if s.pairedPrinterIDs[id] {
			return true
		}
		for _, p := range s.cfg.Printers {
			if p.ID == id {
				return true
			}
		}
		return false
	}, s.generateIDRaw)
}

// validPairedPrinterName reports whether name is an acceptable new printer
// name sent by a print computer at pairing. It may contain only letters,
// digits, the space character and -_.()/&, and at most 60 characters. Go's
// standard library has no Unicode normalisation package, so combining marks
// (Mn, Mc, Me) are refused: decomposed names and names in scripts that need
// combining marks, such as Thai and Hindi, are refused. Accepted names are
// not guaranteed to be in one canonical form; for example U+212B and the
// invisible U+3164 are letters and are accepted.
func validPairedPrinterName(name string) bool {
	if utf8.RuneCountInString(name) > maxPairedPrinterNameLength {
		return false
	}
	for _, r := range name {
		if unicode.In(r, unicode.Mn, unicode.Mc, unicode.Me) {
			return false
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' {
			continue
		}
		switch r {
		case '-', '_', '.', '(', ')', '/', '&':
			continue
		}
		return false
	}
	return true
}

func (s *Service) issuePairing(printer, label string) (string, time.Time, error) {
	code, e := randomPairCode()
	if e != nil {
		return "", time.Time{}, e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	keep := s.pairings[:0]
	for _, p := range s.pairings {
		if now.Before(p.Expires) {
			keep = append(keep, p)
		}
	}
	s.pairings = keep
	if len(s.pairings) >= 32 {
		return "", time.Time{}, errTooManyPairingCodes
	}
	rec := pairingRecord{Hash: hashPairCode(code), Expires: now.Add(pairingLifetime), Printer: printer, Label: label}
	s.pairings = append(s.pairings, rec)
	if e = s.savePairingsLocked(); e != nil {
		s.pairings = s.pairings[:len(s.pairings)-1]
		return "", time.Time{}, e
	}
	return code, rec.Expires, nil
}

func (s *Service) handlePair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowedAPI(w)
		return
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip == "" {
		ip = r.RemoteAddr
	}
	s.mu.Lock()
	now := s.now()
	hits := s.reservePairAttemptLocked(ip, now)
	limited := hits > pairingRateLimit
	s.mu.Unlock()
	if limited {
		writeError(w, 429, "rate_limited", "Too many attempts.")
		return
	}
	var req pairRequest
	if decodeJSON(r, &req) != nil {
		writeError(w, 400, protocol.CodeBadRequest, "The request could not be understood.")
		return
	}
	if !validVersion(req.Version) {
		writeError(w, 400, protocol.CodeBadRequest, "The version is not valid.")
		return
	}
	// Always hash and compare against every record to keep unknown, expired and used responses alike.
	code, validFormat := normalizePairCode(req.Code)
	hash := hashPairCode(code)
	s.mu.Lock()
	index := -1
	for i := range s.pairings {
		if protocol.TokensEqual(hash, s.pairings[i].Hash) {
			index = i
		}
	}
	if !validFormat || index < 0 || s.pairings[index].Used || !now.Before(s.pairings[index].Expires) {
		s.mu.Unlock()
		writeError(w, 404, protocol.CodeNotFound, "This pairing code is not valid.")
		return
	}
	rec := s.pairings[index]
	printerID, printerName := rec.Printer, ""
	if printerID != "" {
		p, ok := printerIn(s.printersSnapshotLocked(), printerID)
		if !ok {
			s.mu.Unlock()
			writeError(w, 404, protocol.CodeNotFound, "This pairing code is not valid.")
			return
		}
		printerName = p.Name
	} else {
		if len(req.PrinterName) == 0 {
			s.mu.Unlock()
			writeError(w, 400, protocol.CodeBadRequest, pairPrinterNameRequiredMessage)
			return
		}
		if len(req.Queue) > 120 {
			s.mu.Unlock()
			writeError(w, 400, protocol.CodeBadRequest, pairPrinterQueueTooLongMessage)
			return
		}
		if strings.TrimSpace(req.PrinterName) != req.PrinterName || strings.ContainsAny(req.PrinterName, "\r\n\t") || !validPairedPrinterName(req.PrinterName) {
			s.mu.Unlock()
			writeError(w, 400, protocol.CodeBadRequest, pairPrinterNameRefusedMessage)
			return
		}
		for _, existing := range s.printersSnapshotLocked() {
			if strings.EqualFold(existing.Name, req.PrinterName) {
				s.mu.Unlock()
				writeError(w, 400, protocol.CodeBadRequest, pairPrinterNameExistsMessage)
				return
			}
		}
		var e error
		printerID, e = s.uniquePrinterIDLocked()
		if e != nil {
			s.mu.Unlock()
			writeError(w, 500, protocol.CodeInternalError, "Something went wrong.")
			return
		}
		printerName = req.PrinterName
	}
	token, e := randomPairSecret()
	if e != nil {
		s.mu.Unlock()
		writeError(w, 500, protocol.CodeInternalError, "Something went wrong.")
		return
	}
	pcID, e := s.uniquePrintPCIDLocked()
	if e != nil {
		s.mu.Unlock()
		writeError(w, 500, protocol.CodeInternalError, "Something went wrong.")
		return
	}
	pc := PrintPCConfig{
		ID:             pcID,
		Printer:        printerID,
		TokenSHA256:    hashPairCode(token),
		Paired:         true,
		CreatedPrinter: rec.Printer == "",
		PrinterName:    printerName,
		Label:          rec.Label,
		PrinterColor:   req.Color,
		Version:        req.Version,
	}
	newPCs := append(append([]PrintPCConfig(nil), s.printPCs...), pc)
	newUsed := append(append([]usedPairingCode(nil), s.usedPairingCodes...), usedPairingCode{Hash: rec.Hash, Expires: rec.Expires})
	newPairedPrinters := append([]pairedPrinterRecord(nil), s.pairedPrinters...)
	newPrinter := false
	if rec.Printer == "" {
		newPairedPrinters = append(newPairedPrinters, pairedPrinterRecord{ID: printerID, Name: printerName, Color: req.Color})
		newPrinter = true
	}
	// The new print computer and the consumed code hash are one atomic write;
	// a failed write leaves the code usable and neither record durable.
	store := printPCStore{
		PrintPCs:       newPCs,
		PairedPrinters: newPairedPrinters,
		UsedCodes:      newUsed,
		Withdrawals:    s.withdrawals,
	}
	if e = s.writePrintPCStoreLocked(store); e != nil {
		s.mu.Unlock()
		writeError(w, 500, protocol.CodeInternalError, "Something went wrong.")
		return
	}
	s.printPCs = newPCs
	s.usedPairingCodes = newUsed
	s.pairings[index].Used = true
	if newPrinter {
		s.pairedPrinters = newPairedPrinters
		if s.pairedPrinterIDs == nil {
			s.pairedPrinterIDs = make(map[string]bool)
		}
		s.pairedPrinterIDs[printerID] = true
		p := protocol.Printer{ID: printerID, Name: printerName, Paper: []string{protocol.PaperA4}, Color: req.Color, PDFDirect: true}
		s.printersByID[printerID] = p
		s.printers = append(s.printers, p)
	}
	_ = s.savePairingsLocked()
	s.mu.Unlock()
	writeJSON(w, 200, pairResponse{pc.ID, printerID, printerName, token})
}

func numericVersionLess(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) || i < len(bs); i++ {
		var x, y int
		if i < len(as) {
			for _, c := range as[i] {
				if c < '0' || c > '9' {
					break
				}
				x = x*10 + int(c-'0')
			}
		}
		if i < len(bs) {
			for _, c := range bs[i] {
				if c < '0' || c > '9' {
					break
				}
				y = y*10 + int(c-'0')
			}
		}
		if x != y {
			return x < y
		}
	}
	return false
}

func sortedPrintPCs(pcs []PrintPCConfig) {
	sort.Slice(pcs, func(i, j int) bool { return pcs[i].ID < pcs[j].ID })
}
