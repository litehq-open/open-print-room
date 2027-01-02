package main

import (
	"bytes"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/litehq-open/open-print-room/internal/ipp"
	"github.com/litehq-open/open-print-room/internal/protocol"
)

func extractAddressToken(t *testing.T, body []byte) string {
	t.Helper()
	text := string(body)
	idx := strings.Index(text, "/print/")
	if idx < 0 {
		t.Fatalf("no personal printer address in page: %s", text)
	}
	rest := text[idx+len("/print/"):]
	end := strings.IndexAny(rest, "<\"' \n\r\t")
	if end < 0 {
		end = len(rest)
	}
	token := rest[:end]
	if token == "" {
		t.Fatalf("personal printer address token is empty in page: %s", text)
	}
	return token
}

func (e *testEnv) createAddress(adminCookie, adminCSRF, person, printer string) (*http.Response, []byte) {
	e.t.Helper()
	return e.createAddressKind(adminCookie, adminCSRF, person, printer, "")
}

// createAddressKind posts the admin form with an explicit kind. An empty kind
// omits the field so the service applies its default.
func (e *testEnv) createAddressKind(adminCookie, adminCSRF, person, printer, kind string) (*http.Response, []byte) {
	e.t.Helper()
	values := url.Values{
		"csrf":    {adminCSRF},
		"printer": {printer},
	}
	if kind != "" {
		values.Set("kind", kind)
	}
	return e.doForm(http.MethodPost, "/admin/people/"+url.PathEscape(person)+"/addresses", adminCookie, values)
}

func (e *testEnv) withdrawAddress(adminCookie, adminCSRF, person, id string) (*http.Response, []byte) {
	e.t.Helper()
	return e.doForm(http.MethodPost, "/admin/people/"+url.PathEscape(person)+"/addresses/"+url.PathEscape(id)+"/withdraw", adminCookie, url.Values{
		"csrf": {adminCSRF},
	})
}

func (e *testEnv) replaceAddress(adminCookie, adminCSRF, person, id string) (*http.Response, []byte) {
	e.t.Helper()
	return e.doForm(http.MethodPost, "/admin/people/"+url.PathEscape(person)+"/addresses/"+url.PathEscape(id)+"/replace", adminCookie, url.Values{
		"csrf": {adminCSRF},
	})
}

func (e *testEnv) addressRecords() []PrintAddressRecord {
	e.t.Helper()
	e.svc.mu.Lock()
	defer e.svc.mu.Unlock()
	out := make([]PrintAddressRecord, 0, len(e.svc.printAddresses))
	for _, a := range e.svc.printAddresses {
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

func (e *testEnv) activeAddress(person, printer string) *PrintAddressRecord {
	e.t.Helper()
	for _, a := range e.addressRecords() {
		if a.Person == person && a.Printer == printer && !a.Withdrawn {
			cp := a
			return &cp
		}
	}
	return nil
}

func (e *testEnv) activeAddressKind(person, printer, kind string) *PrintAddressRecord {
	e.t.Helper()
	for _, a := range e.addressRecords() {
		if a.Person == person && a.Printer == printer && addressKind(a.Kind) == kind && !a.Withdrawn {
			cp := a
			return &cp
		}
	}
	return nil
}

func TestPersonalAddressCreateShowsOnceAndStoresHash(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()

	resp, body := env.createAddress(adminCookie, adminCSRF, "member-001", "harbour-front")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	if len(token) != 32 {
		t.Errorf("address token length = %d, want 32 hex characters (128 bits)", len(token))
	}
	if !strings.Contains(string(body), "https://prints.harbour-house.example/print/"+token) {
		t.Error("create page does not show the full address")
	}
	if !strings.Contains(string(body), "shown once. Copy it now.") {
		t.Error("create page does not say the address is shown once")
	}
	if !strings.Contains(string(body), "member-001") || !strings.Contains(string(body), "harbour-front") {
		t.Error("create page does not name the person and printer")
	}

	hash := protocol.HashToken(token)
	data, err := os.ReadFile(filepath.Join(env.dir, "print_addresses.json"))
	if err != nil {
		t.Fatalf("read print_addresses.json error = %v", err)
	}
	if strings.Contains(string(data), token) {
		t.Error("print_addresses.json contains the clear token")
	}
	if !strings.Contains(string(data), hash) {
		t.Error("print_addresses.json does not contain the token hash")
	}

	env.svc.mu.Lock()
	var stored PrintAddressRecord
	found := false
	if rec := env.svc.addrByHash[hash]; rec != nil {
		stored = *rec
		found = true
	}
	byToken := env.svc.addrByHash[token]
	env.svc.mu.Unlock()
	if !found {
		t.Fatal("addrByHash has no record for the token hash")
	}
	if stored.Person != "member-001" || stored.Printer != "harbour-front" ||
		stored.TokenHash != hash || stored.Withdrawn || stored.CreatedAt.IsZero() {
		t.Fatalf("stored address = %+v, want active record for member-001 and harbour-front", stored)
	}
	if byToken != nil {
		t.Error("addrByHash is keyed by the clear token")
	}
	if rec := env.activeAddress("member-001", "harbour-front"); rec == nil || rec.ID != stored.ID {
		t.Errorf("active address lookup = %+v, want id %q", rec, stored.ID)
	}

	// The admin page lists the address without the token, offers Withdraw and
	// Replace, and has no create form for the active person and printer.
	resp, body = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200", resp.StatusCode)
	}
	page := string(body)
	if !strings.Contains(page, "Personal printer addresses") {
		t.Error("admin page has no personal printer addresses section")
	}
	if !strings.Contains(page, stored.ID) || !strings.Contains(page, "active") || !strings.Contains(page, "Front office") {
		t.Error("admin page does not list the active address with its printer name")
	}
	if !strings.Contains(page, "/addresses/"+stored.ID+"/withdraw") ||
		!strings.Contains(page, "/addresses/"+stored.ID+"/replace") {
		t.Error("admin page does not offer Withdraw and Replace for the active address")
	}
	if strings.Contains(page, token) {
		t.Error("admin page shows the address token after creation")
	}
	// member-001 has two printers with no active address left (harbour-copy and
	// harbour-legacy), and none for harbour-front.
	if got := strings.Count(page, `action="/admin/people/member-001/addresses"`); got != 3 {
		t.Errorf("create forms for member-001 = %d, want 3", got)
	}
	if !strings.Contains(page, `name="printer" value="harbour-copy"`) {
		t.Error("admin page does not offer a create form for a printer with no active address")
	}
}

func TestPersonalAddressAdminPageEscapesAndLists(t *testing.T) {
	const (
		hostilePerson  = "<i>p&1"
		hostilePrinter = "p<2>&"
		hostileName    = "Name <script>alert(1)</script>"
	)
	env := newTestEnv(t, func(cfg *Config) {
		cfg.People = append(cfg.People, hostilePerson)
		cfg.Printers = append(cfg.Printers, protocol.Printer{
			ID: hostilePrinter, Name: hostileName, Paper: []string{"A4"},
		})
	})
	adminCookie, adminCSRF := env.adminLogin()

	resp, body := env.createAddress(adminCookie, adminCSRF, hostilePerson, hostilePrinter)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create hostile address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	if strings.Contains(string(body), hostilePerson) {
		t.Error("create page shows the raw hostile person value")
	}
	if strings.Contains(string(body), hostileName) {
		t.Error("create page shows the raw hostile printer name")
	}
	if !strings.Contains(string(body), "&lt;i&gt;p&amp;1") {
		t.Error("create page does not show the escaped person")
	}

	rec := env.activeAddress(hostilePerson, hostilePrinter)
	if rec == nil {
		t.Fatal("hostile address was not stored")
	}
	resp, body = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200", resp.StatusCode)
	}
	page := string(body)
	if strings.Contains(page, hostilePerson) || strings.Contains(page, hostilePrinter) {
		t.Error("admin page shows raw hostile person or printer id")
	}
	if strings.Contains(page, hostileName) {
		t.Error("admin page shows the raw hostile printer name")
	}
	if !strings.Contains(page, "&lt;i&gt;p&amp;1") || !strings.Contains(page, "p&lt;2&gt;&amp;") {
		t.Error("admin page does not show the escaped person and printer id")
	}
	if !strings.Contains(page, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Error("admin page does not show the escaped printer name")
	}
	if !strings.Contains(page, rec.ID) || !strings.Contains(page, "active") {
		t.Error("admin page does not list the hostile address as active")
	}

	resp, body = env.withdrawAddress(adminCookie, adminCSRF, hostilePerson, rec.ID)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw hostile address status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200", resp.StatusCode)
	}
	page = string(body)
	if !strings.Contains(page, "withdrawn") {
		t.Error("admin page does not show the address as withdrawn")
	}
	if strings.Contains(page, "/addresses/"+rec.ID+"/withdraw") ||
		strings.Contains(page, "/addresses/"+rec.ID+"/replace") {
		t.Error("admin page offers Withdraw or Replace for a withdrawn address")
	}
	if !strings.Contains(page, `action="/admin/people/&lt;i&gt;p&amp;1/addresses"`) {
		t.Error("admin page does not offer a create form once the address is withdrawn")
	}
}

func TestPersonalAddressDuplicateRefused(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddress(adminCookie, adminCSRF, "member-001", "harbour-front")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	firstToken := extractAddressToken(t, body)
	path := filepath.Join(env.dir, "print_addresses.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read print_addresses.json error = %v", err)
	}

	resp, body = env.createAddress(adminCookie, adminCSRF, "member-001", "harbour-front")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate active address status = %d, want 400 (body %s)", resp.StatusCode, body)
	}
	if strings.Contains(string(body), firstToken) {
		t.Error("duplicate refusal shows a token")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read print_addresses.json error = %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Error("duplicate create changed print_addresses.json")
	}
	if recs := env.addressRecords(); len(recs) != 1 {
		t.Fatalf("address count after duplicate create = %d, want 1", len(recs))
	}

	// The same printer for another person and another printer for the same
	// person are allowed.
	resp, body = env.createAddress(adminCookie, adminCSRF, "member-002", "harbour-front")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address for another person status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.createAddress(adminCookie, adminCSRF, "member-001", "harbour-copy")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address for another printer status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	if recs := env.addressRecords(); len(recs) != 3 {
		t.Fatalf("address count = %d, want 3", len(recs))
	}

	// After withdrawing, a new address can be made.
	first := env.activeAddress("member-001", "harbour-front")
	if first == nil {
		t.Fatal("active address disappeared")
	}
	resp, body = env.withdrawAddress(adminCookie, adminCSRF, "member-001", first.ID)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.createAddress(adminCookie, adminCSRF, "member-001", "harbour-front")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address after withdraw status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	if recs := env.addressRecords(); len(recs) != 4 {
		t.Fatalf("address count after recreate = %d, want 4", len(recs))
	}
}

func TestPersonalAddressKinds(t *testing.T) {
	env := newIPPEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()

	// The admin page offers both kinds for a color printer and only
	// monochrome for a monochrome printer.
	resp, body := env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200", resp.StatusCode)
	}
	page := string(body)
	if !strings.Contains(page, `value="harbour-front"><input type="hidden" name="kind" value="monochrome"`) ||
		!strings.Contains(page, `value="harbour-front"><input type="hidden" name="kind" value="color"`) {
		t.Error("admin page does not offer monochrome and color address forms for a color printer")
	}
	if !strings.Contains(page, `value="harbour-copy"><input type="hidden" name="kind" value="monochrome"`) {
		t.Error("admin page does not offer a monochrome address form for a monochrome printer")
	}
	if strings.Contains(page, `value="harbour-copy"><input type="hidden" name="kind" value="color"`) {
		t.Error("admin page offers a color address form for a monochrome printer")
	}

	// Omitting kind makes a monochrome address, the default.
	resp, body = env.createAddressKind(adminCookie, adminCSRF, "member-001", "harbour-front", "")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("default address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	monoToken := extractAddressToken(t, body)
	mono := env.activeAddressKind("member-001", "harbour-front", "monochrome")
	if mono == nil || mono.Kind != "monochrome" {
		t.Fatalf("default address = %+v, want kind monochrome", mono)
	}

	// kind=color through the admin form makes a color address for the same
	// person and printer; both kinds are active side by side.
	resp, body = env.createAddressKind(adminCookie, adminCSRF, "member-001", "harbour-front", "color")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("color address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	colorToken := extractAddressToken(t, body)
	colorRec := env.activeAddressKind("member-001", "harbour-front", "color")
	if colorRec == nil || colorRec.Kind != "color" {
		t.Fatalf("color address = %+v, want kind color", colorRec)
	}

	// One active address per person, printer and kind: a second monochrome
	// and a second color address are refused.
	for _, kind := range []string{"monochrome", "color"} {
		resp, body = env.createAddressKind(adminCookie, adminCSRF, "member-001", "harbour-front", kind)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("duplicate %s address status = %d, want 400 (body %s)", kind, resp.StatusCode, body)
		}
	}
	// A color address is refused on a monochrome printer.
	resp, body = env.createAddressKind(adminCookie, adminCSRF, "member-001", "harbour-copy", "color")
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("color address on monochrome printer status = %d, want 400 (body %s)", resp.StatusCode, body)
	}
	if rec := env.activeAddressKind("member-001", "harbour-copy", "color"); rec != nil {
		t.Errorf("color address on monochrome printer was stored: %+v", rec)
	}
	if recs := env.addressRecords(); len(recs) != 2 {
		t.Fatalf("address count = %d, want 2", len(recs))
	}

	// The two addresses advertise their own capabilities.
	_, _, monoResp := ippDo(t, env, monoToken, ippGetPrinterRequest(1))
	ippExpectStatus(t, monoResp, ipp.StatusSuccessfulOK)
	monoGroup := ippPrinterGroup(t, monoResp)
	if v, ok := monoGroup.Bool("color-supported"); !ok || v {
		t.Errorf("monochrome address color-supported = (%v, %v), want false", v, ok)
	}
	if v, ok := monoGroup.Get("printer-name").StringValue(); !ok || v != "Front office" {
		t.Errorf("monochrome address printer-name = (%q, %v), want Front office", v, ok)
	}
	_, _, colorResp := ippDo(t, env, colorToken, ippGetPrinterRequest(2))
	ippExpectStatus(t, colorResp, ipp.StatusSuccessfulOK)
	colorGroup := ippPrinterGroup(t, colorResp)
	if v, ok := colorGroup.Bool("color-supported"); !ok || !v {
		t.Errorf("color address color-supported = (%v, %v), want true", v, ok)
	}
	if v, ok := colorGroup.Get("printer-name").StringValue(); !ok || v != "Front office color" {
		t.Errorf("color address printer-name = (%q, %v), want Front office color", v, ok)
	}

	// Replace keeps the kind of the replaced address.
	resp, body = env.replaceAddress(adminCookie, adminCSRF, "member-001", colorRec.ID)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("replace color address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	replacedColor := env.activeAddressKind("member-001", "harbour-front", "color")
	if replacedColor == nil || replacedColor.ID == colorRec.ID {
		t.Fatalf("replaced color address = %+v, want a new active color address", replacedColor)
	}
	if replacedColor.Kind != "color" {
		t.Errorf("replaced color address kind = %q, want color", replacedColor.Kind)
	}
	resp, body = env.replaceAddress(adminCookie, adminCSRF, "member-001", mono.ID)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("replace monochrome address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	replacedMono := env.activeAddressKind("member-001", "harbour-front", "monochrome")
	if replacedMono == nil || replacedMono.ID == mono.ID {
		t.Fatalf("replaced monochrome address = %+v, want a new active monochrome address", replacedMono)
	}
	if replacedMono.Kind != "monochrome" {
		t.Errorf("replaced monochrome address kind = %q, want monochrome", replacedMono.Kind)
	}
}

func TestPersonalAddressWithdrawImmediateIdempotentAndRollback(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddress(adminCookie, adminCSRF, "member-001", "harbour-front")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	rec := env.activeAddress("member-001", "harbour-front")
	if rec == nil {
		t.Fatal("created address was not stored")
	}
	hash := protocol.HashToken(token)

	resp, body = env.withdrawAddress(adminCookie, adminCSRF, "member-001", rec.ID)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); loc != "/admin" {
		t.Errorf("withdraw Location = %q, want /admin", loc)
	}
	env.svc.mu.Lock()
	byHash := env.svc.addrByHash[hash]
	withdrawnNow := byHash != nil && byHash.Withdrawn
	env.svc.mu.Unlock()
	if !withdrawnNow {
		t.Error("address is not withdrawn at once in addrByHash")
	}
	if rec2 := env.activeAddress("member-001", "harbour-front"); rec2 != nil {
		t.Errorf("address is still active after withdraw: %+v", rec2)
	}

	// A second withdraw is idempotent.
	resp, body = env.withdrawAddress(adminCookie, adminCSRF, "member-001", rec.ID)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("repeat withdraw status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); loc != "/admin" {
		t.Errorf("repeat withdraw Location = %q, want /admin", loc)
	}

	resp, body = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200", resp.StatusCode)
	}
	page := string(body)
	if !strings.Contains(page, "withdrawn") {
		t.Error("admin page does not show the address as withdrawn")
	}
	if strings.Contains(page, "/addresses/"+rec.ID+"/withdraw") ||
		strings.Contains(page, "/addresses/"+rec.ID+"/replace") {
		t.Error("admin page offers Withdraw or Replace for a withdrawn address")
	}
	if got := strings.Count(page, `action="/admin/people/member-001/addresses"`); got != 4 {
		t.Errorf("create forms for member-001 after withdraw = %d, want 4", got)
	}

	// A failed save rolls the withdraw back.
	resp, body = env.createAddress(adminCookie, adminCSRF, "member-001", "harbour-copy")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create second address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	second := env.activeAddress("member-001", "harbour-copy")
	if second == nil {
		t.Fatal("second address was not stored")
	}
	path := filepath.Join(env.dir, "print_addresses.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read print_addresses.json error = %v", err)
	}
	env.svc.mu.Lock()
	env.svc.saveAddressesHook = func() error {
		return errors.New("disk full")
	}
	env.svc.mu.Unlock()
	resp, body = env.withdrawAddress(adminCookie, adminCSRF, "member-001", second.ID)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("withdraw with failing save status = %d, want 500 (body %s)", resp.StatusCode, body)
	}
	env.svc.mu.Lock()
	env.svc.saveAddressesHook = nil
	env.svc.mu.Unlock()
	if rec := env.activeAddress("member-001", "harbour-copy"); rec == nil || rec.ID != second.ID {
		t.Error("address stayed withdrawn after its save failed")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read print_addresses.json error = %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Error("print_addresses.json changed after failed withdraw")
	}

	// The retry succeeds.
	resp, body = env.withdrawAddress(adminCookie, adminCSRF, "member-001", second.ID)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw retry status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	if rec := env.activeAddress("member-001", "harbour-copy"); rec != nil {
		t.Errorf("address is still active after withdraw retry: %+v", rec)
	}
}

func TestPersonalAddressReplaceAtomicAndRollback(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddress(adminCookie, adminCSRF, "member-001", "harbour-front")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	oldToken := extractAddressToken(t, body)
	old := env.activeAddress("member-001", "harbour-front")
	if old == nil {
		t.Fatal("created address was not stored")
	}

	calls := 0
	env.svc.mu.Lock()
	env.svc.saveAddressesHook = func() error {
		calls++
		return nil
	}
	env.svc.mu.Unlock()
	resp, body = env.replaceAddress(adminCookie, adminCSRF, "member-001", old.ID)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("replace address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	newToken := extractAddressToken(t, body)
	if newToken == oldToken {
		t.Error("replace reused the old token")
	}
	if len(newToken) != 32 {
		t.Errorf("new address token length = %d, want 32", len(newToken))
	}
	if !strings.Contains(string(body), "https://prints.harbour-house.example/print/"+newToken) {
		t.Error("replace page does not show the new full address")
	}
	if !strings.Contains(string(body), "shown once. Copy it now.") {
		t.Error("replace page does not say the address is shown once")
	}
	env.svc.mu.Lock()
	saves := calls
	env.svc.saveAddressesHook = nil
	oldRec := env.svc.printAddresses[old.ID]
	oldWithdrawn := oldRec != nil && oldRec.Withdrawn
	env.svc.mu.Unlock()
	if saves != 1 {
		t.Errorf("replace saves = %d, want 1", saves)
	}
	if !oldWithdrawn {
		t.Error("replace did not withdraw the old address")
	}
	recs := env.addressRecords()
	if len(recs) != 2 {
		t.Fatalf("address count after replace = %d, want 2", len(recs))
	}
	var newRec *PrintAddressRecord
	for i := range recs {
		if recs[i].ID != old.ID {
			newRec = &recs[i]
		}
	}
	if newRec == nil {
		t.Fatal("replace did not store a new address")
	}
	if newRec.ID == old.ID {
		t.Error("replace reused the old address id")
	}
	if newRec.Withdrawn || newRec.Person != "member-001" || newRec.Printer != "harbour-front" ||
		newRec.TokenHash != protocol.HashToken(newToken) {
		t.Fatalf("new address after replace = %+v", *newRec)
	}
	path := filepath.Join(env.dir, "print_addresses.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read print_addresses.json error = %v", err)
	}
	if strings.Contains(string(data), oldToken) || strings.Contains(string(data), newToken) {
		t.Error("print_addresses.json contains a clear token after replace")
	}
	if !strings.Contains(string(data), protocol.HashToken(oldToken)) ||
		!strings.Contains(string(data), protocol.HashToken(newToken)) {
		t.Error("print_addresses.json does not hold both token hashes after replace")
	}

	// A failed save rolls back both the withdraw and the new record.
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read print_addresses.json error = %v", err)
	}
	env.svc.mu.Lock()
	env.svc.saveAddressesHook = func() error {
		return errors.New("disk full")
	}
	env.svc.mu.Unlock()
	resp, body = env.replaceAddress(adminCookie, adminCSRF, "member-001", newRec.ID)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("replace with failing save status = %d, want 500 (body %s)", resp.StatusCode, body)
	}
	env.svc.mu.Lock()
	env.svc.saveAddressesHook = nil
	recAfter := env.svc.printAddresses[newRec.ID]
	stillActive := recAfter != nil && !recAfter.Withdrawn
	countAfter := len(env.svc.printAddresses)
	env.svc.mu.Unlock()
	if !stillActive {
		t.Error("address stayed withdrawn after its replace save failed")
	}
	if countAfter != 2 {
		t.Errorf("address count after failed replace = %d, want 2", countAfter)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read print_addresses.json error = %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Error("print_addresses.json changed after failed replace")
	}

	// The retry works.
	resp, body = env.replaceAddress(adminCookie, adminCSRF, "member-001", newRec.ID)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("replace retry status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	if active := env.activeAddress("member-001", "harbour-front"); active == nil {
		t.Error("no active address after replace retry")
	}
}

func TestPersonalAddressUnknownsAndValidation(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()

	resp, body := env.createAddress(adminCookie, adminCSRF, "member-999", "harbour-front")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown person create status = %d, want 404 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.createAddress(adminCookie, adminCSRF, "member-001", "no-such-printer")
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown printer create status = %d, want 400 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.createAddress(adminCookie, adminCSRF, "member-001", "")
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("empty printer create status = %d, want 400 (body %s)", resp.StatusCode, body)
	}
	if recs := env.addressRecords(); len(recs) != 0 {
		t.Fatalf("refused creates stored addresses: %+v", recs)
	}

	resp, body = env.createAddress(adminCookie, adminCSRF, "member-001", "harbour-front")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	rec := env.activeAddress("member-001", "harbour-front")
	if rec == nil {
		t.Fatal("created address was not stored")
	}

	cases := []struct {
		name string
		path string
	}{
		{"unknown withdraw id", "/admin/people/member-001/addresses/addr-nope/withdraw"},
		{"unknown replace id", "/admin/people/member-001/addresses/addr-nope/replace"},
		{"withdraw unknown person", "/admin/people/member-999/addresses/" + rec.ID + "/withdraw"},
		{"replace unknown person", "/admin/people/member-999/addresses/" + rec.ID + "/replace"},
		{"withdraw other person's address", "/admin/people/member-002/addresses/" + rec.ID + "/withdraw"},
		{"replace other person's address", "/admin/people/member-002/addresses/" + rec.ID + "/replace"},
	}
	for _, tc := range cases {
		resp, body := env.doForm(http.MethodPost, tc.path, adminCookie, url.Values{"csrf": {adminCSRF}})
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404 (body %s)", tc.name, resp.StatusCode, body)
		}
	}

	// A wrong CSRF token is refused and changes nothing.
	resp, body = env.doForm(http.MethodPost, "/admin/people/member-001/addresses/"+rec.ID+"/withdraw", adminCookie, url.Values{"csrf": {"wrong"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("withdraw with wrong csrf status = %d, want 403 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.doForm(http.MethodPost, "/admin/people/member-001/addresses", adminCookie, url.Values{
		"csrf": {"wrong"}, "printer": {"harbour-copy"},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("create with wrong csrf status = %d, want 403 (body %s)", resp.StatusCode, body)
	}
	if recs := env.addressRecords(); len(recs) != 1 || recs[0].Withdrawn {
		t.Errorf("refused requests changed addresses: %+v", recs)
	}
}

func TestPersonalAddressAuth(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddress(adminCookie, adminCSRF, "member-001", "harbour-front")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	rec := env.activeAddress("member-001", "harbour-front")
	if rec == nil {
		t.Fatal("created address was not stored")
	}

	memberCookie := env.memberCookie("member-001", "harbour-front")
	memberValue := strings.TrimPrefix(memberCookie, cookieMember+"=")
	cookies := []struct {
		name   string
		cookie string
	}{
		{"no cookie", ""},
		{"member cookie", memberCookie},
		{"member value under admin cookie name", cookieAdmin + "=" + memberValue},
	}
	paths := []struct {
		name string
		path string
		vals url.Values
	}{
		{"create", "/admin/people/member-001/addresses", url.Values{"csrf": {adminCSRF}, "printer": {"harbour-copy"}}},
		{"withdraw", "/admin/people/member-001/addresses/" + rec.ID + "/withdraw", url.Values{"csrf": {adminCSRF}}},
		{"replace", "/admin/people/member-001/addresses/" + rec.ID + "/replace", url.Values{"csrf": {adminCSRF}}},
	}
	for _, c := range cookies {
		for _, p := range paths {
			resp, body := env.doForm(http.MethodPost, p.path, c.cookie, p.vals)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s %s: status = %d, want 401 (body %s)", c.name, p.name, resp.StatusCode, body)
			}
			if !strings.Contains(string(body), "Please sign in as admin.") {
				t.Errorf("%s %s: body = %q, want the plain sign-in message", c.name, p.name, body)
			}
		}
	}
	if recs := env.addressRecords(); len(recs) != 1 || recs[0].Withdrawn {
		t.Errorf("unauthorized requests changed addresses: %+v", recs)
	}
}

func TestPersonalAddressPersistenceAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	env1 := newTestEnvInDir(t, dir, nil)
	adminCookie, adminCSRF := env1.adminLogin()

	resp, body := env1.createAddress(adminCookie, adminCSRF, "member-001", "harbour-front")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create first address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	firstToken := extractAddressToken(t, body)
	first := env1.activeAddress("member-001", "harbour-front")
	if first == nil {
		t.Fatal("first address was not stored")
	}

	resp, body = env1.createAddress(adminCookie, adminCSRF, "member-001", "harbour-copy")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create second address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	secondToken := extractAddressToken(t, body)
	second := env1.activeAddress("member-001", "harbour-copy")
	if second == nil {
		t.Fatal("second address was not stored")
	}

	resp, body = env1.withdrawAddress(adminCookie, adminCSRF, "member-001", second.ID)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw second address status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	resp, body = env1.replaceAddress(adminCookie, adminCSRF, "member-001", first.ID)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("replace first address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	thirdToken := extractAddressToken(t, body)
	third := env1.activeAddress("member-001", "harbour-front")
	if third == nil || third.ID == first.ID {
		t.Fatal("replace did not make a new active address")
	}

	env1.svc.Close()
	_ = env1.srv.Close()
	_ = env1.ln.Close()

	env2 := newTestEnvInDir(t, dir, nil)
	recs := env2.addressRecords()
	if len(recs) != 3 {
		t.Fatalf("address count after restart = %d, want 3", len(recs))
	}
	byID := make(map[string]PrintAddressRecord)
	for _, r := range recs {
		byID[r.ID] = r
	}
	if r, ok := byID[first.ID]; !ok || !r.Withdrawn || r.TokenHash != protocol.HashToken(firstToken) ||
		r.Person != "member-001" || r.Printer != "harbour-front" || r.CreatedAt.IsZero() {
		t.Errorf("old front address after restart = %+v (found %v)", r, ok)
	}
	if r, ok := byID[second.ID]; !ok || !r.Withdrawn || r.TokenHash != protocol.HashToken(secondToken) ||
		r.Printer != "harbour-copy" {
		t.Errorf("withdrawn copy address after restart = %+v (found %v)", r, ok)
	}
	if r, ok := byID[third.ID]; !ok || r.Withdrawn || r.TokenHash != protocol.HashToken(thirdToken) ||
		r.Printer != "harbour-front" || r.CreatedAt.IsZero() {
		t.Errorf("new front address after restart = %+v (found %v)", r, ok)
	}
	env2.svc.mu.Lock()
	activeByHash := env2.svc.addrByHash[protocol.HashToken(thirdToken)]
	withdrawnByHash := env2.svc.addrByHash[protocol.HashToken(secondToken)]
	byHashOK := activeByHash != nil && activeByHash.ID == third.ID && !activeByHash.Withdrawn
	withdrawnOK := withdrawnByHash != nil && withdrawnByHash.Withdrawn
	env2.svc.mu.Unlock()
	if !byHashOK || !withdrawnOK {
		t.Error("addrByHash after restart was not rebuilt with the stored state")
	}

	// The active address still blocks a duplicate after restart.
	adminCookie2, adminCSRF2 := env2.adminLogin()
	resp, body = env2.createAddress(adminCookie2, adminCSRF2, "member-001", "harbour-front")
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("duplicate active address after restart status = %d, want 400 (body %s)", resp.StatusCode, body)
	}
}

func TestPersonalAddressTokensNotInLogs(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddress(adminCookie, adminCSRF, "member-001", "harbour-front")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	firstToken := extractAddressToken(t, body)
	rec := env.activeAddress("member-001", "harbour-front")
	if rec == nil {
		t.Fatal("created address was not stored")
	}
	resp, body = env.replaceAddress(adminCookie, adminCSRF, "member-001", rec.ID)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("replace address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	secondToken := extractAddressToken(t, body)
	rec = env.activeAddress("member-001", "harbour-front")
	if rec == nil {
		t.Fatal("replaced address was not stored")
	}
	resp, body = env.withdrawAddress(adminCookie, adminCSRF, "member-001", rec.ID)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw address status = %d, want 303 (body %s)", resp.StatusCode, body)
	}

	logs := env.logs.String()
	for _, token := range []string{firstToken, secondToken} {
		if strings.Contains(logs, token) {
			t.Error("logs contain a personal printer address token")
		}
	}
	resp, body = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200", resp.StatusCode)
	}
	page := string(body)
	if strings.Contains(page, firstToken) || strings.Contains(page, secondToken) {
		t.Error("admin page shows a personal printer address token")
	}
}
