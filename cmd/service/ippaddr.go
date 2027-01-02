package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const (
	// maxAddressNameLength bounds the admin-given name of a personal printer
	// address.
	maxAddressNameLength = 60
	// defaultAddressName is shown for an address made before names existed.
	defaultAddressName = "Printer address"
	// The download paths under an active personal printer address and the
	// fixed attachment names. The names never carry a token, a printer name or
	// any other data.
	windowsScriptSuffix   = "/windows-script.ps1"
	appleProfileSuffix    = "/apple-profile.mobileconfig"
	windowsScriptFilename = "open-print-room-printer.ps1"
	appleProfileFilename  = "open-print-room-printer.mobileconfig"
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

// isXMLChar reports whether r is allowed in XML 1.0 character data: #x9,
// #xA, #xD, #x20-#xD7FF, #xE000-#xFFFD and #x10000-#x10FFFF.
func isXMLChar(r rune) bool {
	return r == 0x09 ||
		r == 0x0A ||
		r == 0x0D ||
		(r >= 0x20 && r <= 0xD7FF) ||
		(r >= 0xE000 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0x10FFFF)
}

// cleanXMLText drops invalid UTF-8 bytes and characters that XML 1.0 does not
// allow in character data. A configured printer name is cleaned with it before
// the page, the Windows script and the Apple profile are made, so all three
// show the same valid text and the profile is always well-formed XML.
func cleanXMLText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		s = s[size:]
		if r == utf8.RuneError && size == 1 {
			continue
		}
		if !isXMLChar(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// addressPrinterName is the printer name the IPP endpoint and the pages show
// for an address. A color address adds " color" to the configured name.
// XML-illegal characters and invalid UTF-8 are dropped first so the page, the
// Windows script and the Apple profile show the same cleaned display name.
func addressPrinterName(name, kind string) string {
	name = cleanXMLText(name)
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

// powerShellSingleQuoted returns s as a PowerShell single-quoted string
// literal. Inside single quotes every character is literal and the only
// escape is a doubled single quote, so a printer name or address cannot add a
// command, a variable or a subexpression to the script.
func powerShellSingleQuoted(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// windowsPrinterScript builds the downloadable PowerShell script for one
// personal printer address. It calls the built-in Add-Printer -IppURL path
// (Microsoft Learn, Add-Printer, parameter -IppURL: "Specifies a URL or
// hostname or IP address for the directed discovery of an IPP (Internet
// Printing Protocol) printer to add to the specified computer") and sets the
// printer name to the display name shown on the page. Both values are quoted
// as PowerShell single-quoted strings and nothing else is interpolated. The
// printer name has XML-illegal characters dropped so the script matches the
// page and the Apple profile.
func windowsPrinterScript(address, printerName string) string {
	printerName = cleanXMLText(printerName)
	var b strings.Builder
	b.WriteString("# Open Print Room: add this printer for your own account.\n")
	b.WriteString("# This file contains your private printer address. Treat it like a password and do not share it.\n")
	b.WriteString("# To run it: right-click this file and choose Run with PowerShell.\n")
	b.WriteString("# If Windows policy refuses the script, use the manual steps on the Add the printer page,\n")
	b.WriteString("# or open Settings > Bluetooth & devices > Printers & scanners (Windows 11),\n")
	b.WriteString("# or Settings > Devices > Printers & scanners (Windows 10), choose Add device,\n")
	b.WriteString("# then Add manually and enter the personal address with device type IPP.\n")
	b.WriteString("Add-Printer -IppURL " + powerShellSingleQuoted(address) + " -Name " + powerShellSingleQuoted(printerName) + "\n")
	return b.String()
}

// newUUIDv4 returns a random version 4 UUID made with crypto/rand.
func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// publicURLHost returns the host name of the service public URL for the
// downloads. The Apple profile needs an https URL with a host and only the
// host name is used (no scheme and no port; port 443 is set separately). A
// public URL that is not https with a host gives a plain 500 and nothing is
// generated for either download.
func publicURLHost(publicURL string) (string, error) {
	u, err := url.Parse(publicURL)
	if err != nil {
		return "", errors.New("public URL is not valid")
	}
	if !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return "", errors.New("public URL is not https with a host")
	}
	return u.Hostname(), nil
}

const appleProfileDescription = "Adds the Open Print Room printer for your own account. This profile contains your private printer address; do not share it."

// writePlistString writes a key and a string value as XML 1.0 character data.
// XML-illegal characters and invalid UTF-8 are dropped before escaping so
// every value written into the plist is valid XML.
func writePlistString(b *bytes.Buffer, key, value string) {
	b.WriteString("<key>")
	_ = xml.EscapeText(b, []byte(cleanXMLText(key)))
	b.WriteString("</key>\n<string>")
	_ = xml.EscapeText(b, []byte(cleanXMLText(value)))
	b.WriteString("</string>\n")
}

// appleProfile builds an unsigned Apple configuration profile (.mobileconfig)
// with one com.apple.airprint payload for one personal printer address.
//
// Apple's current Device Management schema documents the com.apple.airprint
// payload with a required AirPrint array of dictionaries, and each item
// dictionary carries IPAddress (IP address or hostname, required),
// ResourcePath (required), Port (integer, optional) and ForceTLS (boolean,
// optional, iOS 11 and later):
// https://developer.apple.com/documentation/devicemanagement/airprint
// https://developer.apple.com/documentation/devicemanagement/airprint/airprintitem
// The profile is unsigned: no certificate is bought. Every text value has
// XML-illegal characters and invalid UTF-8 dropped and is XML-escaped, and
// the PayloadUUID and PayloadIdentifier values are fresh random UUID v4 values
// for every request.
func appleProfile(host, resourcePath, printerName string) ([]byte, error) {
	profileUUID, err := newUUIDv4()
	if err != nil {
		return nil, err
	}
	payloadUUID, err := newUUIDv4()
	if err != nil {
		return nil, err
	}
	profileID, err := newUUIDv4()
	if err != nil {
		return nil, err
	}
	payloadID, err := newUUIDv4()
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	b.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	b.WriteString("<plist version=\"1.0\">\n")
	b.WriteString("<dict>\n")
	writePlistString(&b, "PayloadType", "Configuration")
	b.WriteString("<key>PayloadVersion</key>\n<integer>1</integer>\n")
	writePlistString(&b, "PayloadDisplayName", printerName)
	writePlistString(&b, "PayloadDescription", appleProfileDescription)
	writePlistString(&b, "PayloadOrganization", "Open Print Room")
	writePlistString(&b, "PayloadIdentifier", "org.openprintroom.printer.profile."+profileID)
	writePlistString(&b, "PayloadUUID", profileUUID)
	b.WriteString("<key>PayloadContent</key>\n<array>\n<dict>\n")
	writePlistString(&b, "PayloadType", "com.apple.airprint")
	b.WriteString("<key>PayloadVersion</key>\n<integer>1</integer>\n")
	writePlistString(&b, "PayloadDisplayName", printerName)
	writePlistString(&b, "PayloadIdentifier", "org.openprintroom.printer.airprint."+payloadID)
	writePlistString(&b, "PayloadUUID", payloadUUID)
	b.WriteString("<key>AirPrint</key>\n<array>\n<dict>\n")
	writePlistString(&b, "IPAddress", host)
	writePlistString(&b, "ResourcePath", resourcePath)
	b.WriteString("<key>Port</key>\n<integer>443</integer>\n")
	b.WriteString("<key>ForceTLS</key>\n<true/>\n")
	b.WriteString("</dict>\n</array>\n")
	b.WriteString("</dict>\n</array>\n")
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes(), nil
}

// writeDownload sends one generated file with the fixed attachment name, no
// caching and content sniffing off.
func writeDownload(w http.ResponseWriter, contentType, filename string, body []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filename+"\"")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// handlePrintDownload serves the two one-click files made on request for an
// active personal printer address: the Windows PowerShell script and the
// Apple configuration profile. Both are generated in memory, contain the
// personal address and are therefore credentials. They are never written to
// disk, logged or cached, and an unknown, withdrawn, person-removed or
// printer-removed token gets the same plain 404 answer as GET /print/<token>
// with no attachment header and nothing generated. A public URL that is not
// https with a host gets a plain 500 and nothing is generated.
func (s *Service) handlePrintDownload(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/print/")
	suffix := ""
	switch {
	case strings.HasSuffix(rest, windowsScriptSuffix):
		suffix = windowsScriptSuffix
	case strings.HasSuffix(rest, appleProfileSuffix):
		suffix = appleProfileSuffix
	default:
		writePlain(w, http.StatusNotFound, "Not found.")
		return
	}
	token := strings.TrimSuffix(rest, suffix)
	rec, printer, ok := s.ippLookupAddress(protocol.HashToken(token))
	if !ok {
		writePlain(w, http.StatusNotFound, "That printer address was not found.")
		return
	}
	host, err := publicURLHost(s.publicURL)
	if err != nil {
		writePlain(w, http.StatusInternalServerError, "Something went wrong.")
		return
	}
	kind := addressKind(rec.Kind)
	printerName := addressPrinterName(printer.Name, kind)
	address := s.publicURL + "/print/" + token
	switch suffix {
	case windowsScriptSuffix:
		body := windowsPrinterScript(address, printerName)
		writeDownload(w, "text/plain; charset=utf-8", windowsScriptFilename, []byte(body))
	case appleProfileSuffix:
		body, err := appleProfile(host, "/print/"+token, printerName)
		if err != nil {
			writePlain(w, http.StatusInternalServerError, "Something went wrong.")
			return
		}
		writeDownload(w, "application/x-apple-aspen-config", appleProfileFilename, body)
	}
}
