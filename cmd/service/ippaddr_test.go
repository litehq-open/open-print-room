package main

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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

func extractScript(t *testing.T, body []byte) string {
	t.Helper()
	text := string(body)
	start := strings.Index(text, "<script>")
	end := strings.Index(text, "</script>")
	if start < 0 || end < 0 || end < start {
		t.Fatalf("page has no inline script: %s", text)
	}
	return text[start:end]
}

const defaultTestAddressName = "Office laptop"

func (e *testEnv) createAddress(adminCookie, adminCSRF, person, printer string) (*http.Response, []byte) {
	e.t.Helper()
	return e.createAddressNamed(adminCookie, adminCSRF, person, printer, "", defaultTestAddressName)
}

// createAddressKind posts the admin form with an explicit kind and a default
// name. An empty kind omits the field so the service applies its default.
func (e *testEnv) createAddressKind(adminCookie, adminCSRF, person, printer, kind string) (*http.Response, []byte) {
	e.t.Helper()
	return e.createAddressNamed(adminCookie, adminCSRF, person, printer, kind, defaultTestAddressName)
}

func (e *testEnv) createAddressNamed(adminCookie, adminCSRF, person, printer, kind, name string) (*http.Response, []byte) {
	e.t.Helper()
	values := url.Values{
		"csrf":    {adminCSRF},
		"printer": {printer},
	}
	if kind != "" {
		values.Set("kind", kind)
	}
	if name != "" {
		values.Set("name", name)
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

func (e *testEnv) activeAddressNamed(person, printer, kind, name string) *PrintAddressRecord {
	e.t.Helper()
	for _, a := range e.addressRecords() {
		if a.Person == person && a.Printer == printer && addressKind(a.Kind) == kind &&
			a.Name == name && !a.Withdrawn {
			cp := a
			return &cp
		}
	}
	return nil
}

func TestPersonalAddressCreateShowsOnceAndStoresHash(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()

	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("create address Cache-Control = %q, want no-store", got)
	}
	token := extractAddressToken(t, body)
	if len(token) != 32 {
		t.Errorf("address token length = %d, want 32 hex characters (128 bits)", len(token))
	}
	page := string(body)
	for _, want := range []string{
		"https://prints.harbour-house.example/print/" + token,
		"shown once. Copy it now.",
		"member-001",
		"harbour-front",
		"Front office",
		"Office laptop",
		"B&amp;W",
		"Copy address",
		`id="copy-address"`,
		"Add-Printer -IppURL",
		"Microsoft IPP Class Driver",
		`<a href="https://prints.harbour-house.example/print/` + token + `">Open the Add the printer page</a>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("create page is missing %q", want)
		}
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
		stored.Kind != "monochrome" || stored.Name != "Office laptop" ||
		stored.TokenHash != hash || stored.Withdrawn || stored.CreatedAt.IsZero() ||
		stored.LastUsedAt != nil {
		t.Fatalf("stored address = %+v, want active named monochrome record for member-001 and harbour-front", stored)
	}
	if byToken != nil {
		t.Error("addrByHash is keyed by the clear token")
	}
	if rec := env.activeAddressNamed("member-001", "harbour-front", "monochrome", "Office laptop"); rec == nil || rec.ID != stored.ID {
		t.Errorf("active address lookup = %+v, want id %q", rec, stored.ID)
	}

	// The admin page lists the address without the token, offers Replace and
	// Withdraw with a confirm, and always offers a make-new form with a name
	// field and a kind.
	resp, body = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200", resp.StatusCode)
	}
	page = string(body)
	for _, want := range []string{
		"Personal printer addresses",
		stored.ID,
		"Office laptop",
		"B&amp;W",
		"Front office",
		"last used never",
		"active",
		"/addresses/" + stored.ID + "/withdraw",
		"/addresses/" + stored.ID + "/replace",
		"confirm(",
		`name="name" maxlength="60" required`,
		`name="printer" value="harbour-front"><input type="hidden" name="kind" value="monochrome"`,
		`name="printer" value="harbour-front"><input type="hidden" name="kind" value="color"`,
		`name="printer" value="harbour-copy"><input type="hidden" name="kind" value="monochrome"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("admin page is missing %q", want)
		}
	}
	if strings.Contains(page, token) {
		t.Error("admin page shows the address token after creation")
	}
	// member-001 has three printers, one of them color, so four make-new forms.
	if got := strings.Count(page, `action="/admin/people/member-001/addresses"`); got != 4 {
		t.Errorf("make-new forms for member-001 = %d, want 4", got)
	}
}

func TestPersonalAddressAdminPageEscapesAndLists(t *testing.T) {
	const (
		hostilePerson      = "<i>p&1"
		hostilePrinter     = "p<2>&"
		hostilePrinterName = "Name <script>alert(1)</script>"
		hostileName        = "Laptop <script>alert(2)</script>"
	)
	env := newTestEnv(t, func(cfg *Config) {
		cfg.People = append(cfg.People, hostilePerson)
		cfg.Printers = append(cfg.Printers, protocol.Printer{
			ID: hostilePrinter, Name: hostilePrinterName, Paper: []string{"A4"},
		})
	})
	adminCookie, adminCSRF := env.adminLogin()

	resp, body := env.createAddressNamed(adminCookie, adminCSRF, hostilePerson, hostilePrinter, "", hostileName)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create hostile address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	for _, raw := range []string{hostilePerson, hostilePrinter, hostilePrinterName, hostileName} {
		if strings.Contains(string(body), raw) {
			t.Errorf("create page shows the raw hostile value %q", raw)
		}
	}
	for _, want := range []string{
		"&lt;i&gt;p&amp;1",
		"p&lt;2&gt;&amp;",
		"&lt;script&gt;alert(1)&lt;/script&gt;",
		"&lt;script&gt;alert(2)&lt;/script&gt;",
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("create page is missing the escaped value %q", want)
		}
	}

	// The add-printer page escapes the same values.
	resp, body = env.do(http.MethodGet, "/print/"+token, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /print/<token> status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	for _, raw := range []string{hostilePerson, hostilePrinterName, hostileName} {
		if strings.Contains(string(body), raw) {
			t.Errorf("add-printer page shows the raw hostile value %q", raw)
		}
	}
	for _, want := range []string{
		"&lt;script&gt;alert(1)&lt;/script&gt;",
		"&lt;script&gt;alert(2)&lt;/script&gt;",
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("add-printer page is missing the escaped value %q", want)
		}
	}

	rec := env.activeAddressNamed(hostilePerson, hostilePrinter, "monochrome", hostileName)
	if rec == nil {
		t.Fatal("hostile address was not stored")
	}
	resp, body = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	page := string(body)
	for _, raw := range []string{hostilePerson, hostilePrinter, hostilePrinterName, hostileName} {
		if strings.Contains(page, raw) {
			t.Errorf("admin page shows the raw hostile value %q", raw)
		}
	}
	for _, want := range []string{
		"&lt;i&gt;p&amp;1",
		"p&lt;2&gt;&amp;",
		"&lt;script&gt;alert(1)&lt;/script&gt;",
		"&lt;script&gt;alert(2)&lt;/script&gt;",
		"&lt;script&gt;alert(2)&lt;/script&gt;",
		rec.ID,
		"active",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("admin page is missing %q", want)
		}
	}

	resp, body = env.withdrawAddress(adminCookie, adminCSRF, hostilePerson, rec.ID)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw hostile address status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200 (body %s)", resp.StatusCode, body)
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
		t.Error("admin page does not offer a make-new form for the escaped person")
	}
}

func TestPersonalAddressSeveralNamedPerPersonPrinterKind(t *testing.T) {
	env := newIPPEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()

	create := func(person, printer, kind, name string) (string, string) {
		t.Helper()
		resp, body := env.createAddressNamed(adminCookie, adminCSRF, person, printer, kind, name)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create %q address status = %d, want 201 (body %s)", name, resp.StatusCode, body)
		}
		return extractAddressToken(t, body), env.activeAddressNamed(person, printer, addressKind(kind), name).ID
	}
	officeToken, _ := create("member-001", "harbour-front", "", "Office laptop")
	macToken, macID := create("member-001", "harbour-front", "monochrome", "Front desk Mac")
	ipadToken, ipadID := create("member-001", "harbour-front", "color", "Reception iPad")
	copyToken, _ := create("member-001", "harbour-copy", "monochrome", "Copy room PC")

	recs := env.addressRecords()
	if len(recs) != 4 {
		t.Fatalf("address count = %d, want 4 active addresses", len(recs))
	}
	for _, r := range recs {
		if r.Withdrawn {
			t.Errorf("address %s is withdrawn, want active", r.ID)
		}
	}

	printerAttrs := func(token string, reqID int32) (bool, string) {
		t.Helper()
		_, _, resp := ippDo(t, env, token, ippGetPrinterRequest(reqID))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		g := ippPrinterGroup(t, resp)
		color, ok := g.Bool("color-supported")
		if !ok {
			t.Fatal("color-supported is missing")
		}
		name, ok := g.Get("printer-name").StringValue()
		if !ok {
			t.Fatal("printer-name is missing")
		}
		return color, name
	}
	if color, name := printerAttrs(officeToken, 1); color || name != "Front office" {
		t.Errorf("Office laptop address = (color %v, name %q), want (false, Front office)", color, name)
	}
	if color, name := printerAttrs(macToken, 2); color || name != "Front office" {
		t.Errorf("Front desk Mac address = (color %v, name %q), want (false, Front office)", color, name)
	}
	if color, name := printerAttrs(ipadToken, 3); !color || name != "Front office color" {
		t.Errorf("Reception iPad address = (color %v, name %q), want (true, Front office color)", color, name)
	}
	if color, name := printerAttrs(copyToken, 4); color || name != "Copy room" {
		t.Errorf("Copy room PC address = (color %v, name %q), want (false, Copy room)", color, name)
	}

	// Replace one address: the old token dies at once, the new token works,
	// the name and kind are kept and the other addresses keep working.
	resp, body := env.replaceAddress(adminCookie, adminCSRF, "member-001", macID)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("replace address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	macToken2 := extractAddressToken(t, body)
	if macToken2 == macToken {
		t.Error("replace reused the old token")
	}
	if !strings.Contains(string(body), "Front desk Mac") || !strings.Contains(string(body), "Front office") {
		t.Error("replace page does not keep the address name and printer name")
	}
	replaced := env.activeAddressNamed("member-001", "harbour-front", "monochrome", "Front desk Mac")
	if replaced == nil || replaced.ID == macID || replaced.Kind != "monochrome" {
		t.Fatalf("replaced address = %+v, want a new active monochrome address with the same name", replaced)
	}
	const deadReqID = 100
	_, unknownBody, unknownResp := ippDo(t, env, strings.Repeat("a", 32), ippGetPrinterRequest(deadReqID))
	ippExpectStatus(t, unknownResp, ipp.StatusClientErrorNotAuthorized)
	_, deadBody, deadResp := ippDo(t, env, macToken, ippGetPrinterRequest(deadReqID))
	ippExpectStatus(t, deadResp, ipp.StatusClientErrorNotAuthorized)
	if !bytes.Equal(deadBody, unknownBody) {
		t.Error("replaced token answer differs from the unknown token answer")
	}
	if color, name := printerAttrs(macToken2, 7); color || name != "Front office" {
		t.Errorf("replacement address = (color %v, name %q), want (false, Front office)", color, name)
	}
	if color, name := printerAttrs(officeToken, 8); color || name != "Front office" {
		t.Errorf("other address after replace = (color %v, name %q), want (false, Front office)", color, name)
	}

	// Withdraw one address: its token dies at once with the same answer as an
	// unknown address, and the others keep working.
	office := env.activeAddressNamed("member-001", "harbour-front", "monochrome", "Office laptop")
	if office == nil {
		t.Fatal("Office laptop address not found")
	}
	resp, body = env.withdrawAddress(adminCookie, adminCSRF, "member-001", office.ID)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw address status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	_, deadBody, deadResp = ippDo(t, env, officeToken, ippGetPrinterRequest(deadReqID))
	ippExpectStatus(t, deadResp, ipp.StatusClientErrorNotAuthorized)
	if !bytes.Equal(deadBody, unknownBody) {
		t.Error("withdrawn token answer differs from the unknown token answer")
	}
	if color, name := printerAttrs(macToken2, 10); color || name != "Front office" {
		t.Errorf("other monochrome address after withdraw = (color %v, name %q), want (false, Front office)", color, name)
	}
	if color, name := printerAttrs(ipadToken, 11); !color || name != "Front office color" {
		t.Errorf("color address after withdraw = (color %v, name %q), want (true, Front office color)", color, name)
	}
	if color, name := printerAttrs(copyToken, 12); color || name != "Copy room" {
		t.Errorf("copy address after withdraw = (color %v, name %q), want (false, Copy room)", color, name)
	}

	// Withdrawing the color address leaves the monochrome address working.
	resp, body = env.withdrawAddress(adminCookie, adminCSRF, "member-001", ipadID)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw color address status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	_, _, deadResp = ippDo(t, env, ipadToken, ippGetPrinterRequest(13))
	ippExpectStatus(t, deadResp, ipp.StatusClientErrorNotAuthorized)
	if color, name := printerAttrs(macToken2, 14); color || name != "Front office" {
		t.Errorf("monochrome address after color withdraw = (color %v, name %q), want (false, Front office)", color, name)
	}

	// The admin page shows the withdrawn addresses as withdrawn and the
	// active ones with their names, kinds and actions.
	resp, body = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	page := string(body)
	for _, want := range []string{"Office laptop", "Front desk Mac", "Reception iPad", "Copy room PC", "withdrawn", "B&amp;W", "color"} {
		if !strings.Contains(page, want) {
			t.Errorf("admin page is missing %q", want)
		}
	}
	if strings.Contains(page, officeToken) || strings.Contains(page, macToken2) || strings.Contains(page, ipadToken) {
		t.Error("admin page shows an address token")
	}
}

func TestPersonalAddressWithdrawKeepsJobsAndCounts(t *testing.T) {
	env := newIPPEnv(t, nil)
	base := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return base }
	adminCookie, adminCSRF := env.adminLogin()

	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	rec := env.activeAddressNamed("member-001", "harbour-front", "monochrome", "Office laptop")
	if rec == nil {
		t.Fatal("created address was not stored")
	}

	ippPrintJob(t, env, token, 1, makeTestPDF(2))
	claimed := env.claimOK(testPCFrontToken, "harbour-front-pc")
	resp, body = env.report(testPCFrontToken, claimed.JobID, protocol.Report{
		Result: protocol.ResultPrinted, PagesPrinted: 2,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("report status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	date := base.Format("2006-01-02")
	countsBefore, message := env.svc.pageCountsForPeriod(date, date, time.UTC)
	if message != "" || len(countsBefore) != 1 || countsBefore[0].Pages != 2 || countsBefore[0].Jobs != 1 {
		t.Fatalf("page counts before withdraw = %+v, message %q, want 2 pages 1 job", countsBefore, message)
	}
	jobsBefore := env.jobsFor("member-001")
	if len(jobsBefore) != 1 {
		t.Fatalf("job count before withdraw = %d, want 1", len(jobsBefore))
	}

	resp, body = env.withdrawAddress(adminCookie, adminCSRF, "member-001", rec.ID)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw address status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	_, _, deadResp := ippDo(t, env, token, ippGetPrinterRequest(2))
	ippExpectStatus(t, deadResp, ipp.StatusClientErrorNotAuthorized)

	countsAfter, message := env.svc.pageCountsForPeriod(date, date, time.UTC)
	if message != "" {
		t.Fatalf("page counts after withdraw message = %q", message)
	}
	if !reflect.DeepEqual(countsBefore, countsAfter) {
		t.Errorf("page counts changed after withdraw: before %+v after %+v", countsBefore, countsAfter)
	}
	jobsAfter := env.jobsFor("member-001")
	if !reflect.DeepEqual(jobsBefore, jobsAfter) {
		t.Errorf("jobs changed after withdraw: before %+v after %+v", jobsBefore, jobsAfter)
	}
	resp, body = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), claimed.JobID) {
		t.Error("admin page no longer lists the job from the withdrawn address")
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
	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	rec := env.activeAddressNamed("member-001", "harbour-front", "monochrome", "Office laptop")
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
		t.Fatalf("GET /admin status = %d, want 200 (body %s)", resp.StatusCode, body)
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
		t.Errorf("make-new forms for member-001 after withdraw = %d, want 4", got)
	}

	// A failed save rolls the withdraw back.
	resp, body = env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-copy", "", "Copy room PC")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create second address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	second := env.activeAddressNamed("member-001", "harbour-copy", "monochrome", "Copy room PC")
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
	if rec := env.activeAddressNamed("member-001", "harbour-copy", "monochrome", "Copy room PC"); rec == nil || rec.ID != second.ID {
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
	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "color", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	oldToken := extractAddressToken(t, body)
	old := env.activeAddressNamed("member-001", "harbour-front", "color", "Office laptop")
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
	page := string(body)
	for _, want := range []string{
		"https://prints.harbour-house.example/print/" + newToken,
		"shown once. Copy it now.",
		"Office laptop",
		"Front office color",
		"color",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("replace page is missing %q", want)
		}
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
		newRec.Kind != "color" || newRec.Name != "Office laptop" ||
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

	// The retry works and keeps the name and kind.
	resp, body = env.replaceAddress(adminCookie, adminCSRF, "member-001", newRec.ID)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("replace retry status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	active := env.activeAddressNamed("member-001", "harbour-front", "color", "Office laptop")
	if active == nil {
		t.Error("no active named color address after replace retry")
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
	resp, body = env.createAddressKind(adminCookie, adminCSRF, "member-001", "harbour-front", "sepia")
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown kind create status = %d, want 400 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.createAddressKind(adminCookie, adminCSRF, "member-001", "harbour-copy", "color")
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("color on monochrome printer status = %d, want 400 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", strings.Repeat("a", 61))
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("long name create status = %d, want 400 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", "Lap\ttop")
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("control character name create status = %d, want 400 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", "Lap\u202etop")
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("bidi control name create status = %d, want 400 (body %s)", resp.StatusCode, body)
	}
	// A blank or whitespace-only name is refused with a plain error and
	// nothing is created.
	for _, name := range []string{"", "   ", "\t\n"} {
		resp, body = env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", name)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("blank name %q create status = %d, want 400 (body %s)", name, resp.StatusCode, body)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
			t.Errorf("blank name %q create Content-Type = %q, want text/plain", name, ct)
		}
		if !strings.Contains(string(body), "Enter a name for the address.") {
			t.Errorf("blank name %q create body = %q, want the plain name error", name, body)
		}
	}
	if recs := env.addressRecords(); len(recs) != 0 {
		t.Fatalf("refused creates stored addresses: %+v", recs)
	}

	// Creating with a name works and stores the trimmed name.
	resp, body = env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", "  Office laptop  ")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("named address create status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	rec := env.activeAddressNamed("member-001", "harbour-front", "monochrome", "Office laptop")
	if rec == nil {
		t.Fatal("named address was not stored with its trimmed name")
	}

	// Several addresses per person, printer and kind are allowed.
	resp, body = env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("second address for same person/printer/kind status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	if recs := env.addressRecords(); len(recs) != 2 {
		t.Fatalf("address count = %d, want 2", len(recs))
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
	resp, body = env.doForm(http.MethodPost, "/admin/people/member-001/addresses/"+rec.ID+"/replace", adminCookie, url.Values{"csrf": {"wrong"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("replace with wrong csrf status = %d, want 403 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.doForm(http.MethodPost, "/admin/people/member-001/addresses", adminCookie, url.Values{
		"csrf": {"wrong"}, "printer": {"harbour-copy"}, "name": {"Copy room PC"},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("create with wrong csrf status = %d, want 403 (body %s)", resp.StatusCode, body)
	}
	if recs := env.addressRecords(); len(recs) != 2 {
		t.Errorf("refused requests changed addresses: %+v", recs)
	}
	for _, r := range env.addressRecords() {
		if r.Withdrawn {
			t.Errorf("refused requests withdrew address %s", r.ID)
		}
	}
}

func TestPersonalAddressAuth(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", "Office laptop")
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
		{"create", "/admin/people/member-001/addresses", url.Values{"csrf": {adminCSRF}, "printer": {"harbour-copy"}, "name": {"Copy room PC"}}},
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
	base := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	env1 := newTestEnvInDir(t, dir, nil)
	env1.svc.now = func() time.Time { return base }
	adminCookie, adminCSRF := env1.adminLogin()

	resp, body := env1.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create first address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	firstToken := extractAddressToken(t, body)
	first := env1.activeAddressNamed("member-001", "harbour-front", "monochrome", "Office laptop")
	if first == nil {
		t.Fatal("first address was not stored")
	}

	resp, body = env1.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-copy", "", "Copy room PC")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create second address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	secondToken := extractAddressToken(t, body)
	second := env1.activeAddressNamed("member-001", "harbour-copy", "monochrome", "Copy room PC")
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
	third := env1.activeAddressNamed("member-001", "harbour-front", "monochrome", "Office laptop")
	if third == nil || third.ID == first.ID {
		t.Fatal("replace did not make a new active address")
	}
	_, _, ippResp := ippDo(t, env1, thirdToken, ippGetPrinterRequest(1))
	ippExpectStatus(t, ippResp, ipp.StatusSuccessfulOK)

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
		r.Person != "member-001" || r.Printer != "harbour-front" || r.Kind != "monochrome" ||
		r.Name != "Office laptop" || r.CreatedAt.IsZero() {
		t.Errorf("old front address after restart = %+v (found %v)", r, ok)
	}
	if r, ok := byID[second.ID]; !ok || !r.Withdrawn || r.TokenHash != protocol.HashToken(secondToken) ||
		r.Printer != "harbour-copy" || r.Name != "Copy room PC" {
		t.Errorf("withdrawn copy address after restart = %+v (found %v)", r, ok)
	}
	if r, ok := byID[third.ID]; !ok || r.Withdrawn || r.TokenHash != protocol.HashToken(thirdToken) ||
		r.Printer != "harbour-front" || r.Kind != "monochrome" || r.Name != "Office laptop" ||
		r.CreatedAt.IsZero() || r.LastUsedAt == nil || !r.LastUsedAt.Equal(base) {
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

	adminCookie2, adminCSRF2 := env2.adminLogin()
	resp, body = env2.do(http.MethodGet, "/admin", adminCookie2, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin after restart status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	page := string(body)
	for _, want := range []string{"Office laptop", "Copy room PC", "B&amp;W", "last used "} {
		if !strings.Contains(page, want) {
			t.Errorf("admin page after restart is missing %q", want)
		}
	}

	// A second named address for the same person, printer and kind can be
	// made after restart.
	resp, body = env2.createAddressNamed(adminCookie2, adminCSRF2, "member-001", "harbour-front", "", "Front desk Mac")
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("new named address after restart status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
}

func TestPersonalAddressOldStateFileLoads(t *testing.T) {
	dir := t.TempDir()
	const (
		copyToken  = "0123456789abcdef0123456789abcdef"
		frontToken = "fedcba9876543210fedcba9876543210"
	)
	old := []PrintAddressRecord{
		{
			ID:        "addr-old-copy",
			Person:    "member-001",
			Printer:   "harbour-copy",
			TokenHash: protocol.HashToken(copyToken),
			CreatedAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			ID:        "addr-old-front",
			Person:    "member-001",
			Printer:   "harbour-front",
			TokenHash: protocol.HashToken(frontToken),
			CreatedAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		},
	}
	data, err := json.Marshal(old)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "print_addresses.json"), data, 0o600); err != nil {
		t.Fatalf("write old print_addresses.json error = %v", err)
	}
	env := newIPPEnvInDir(t, dir, nil)
	adminCookie, adminCSRF := env.adminLogin()

	recs := env.addressRecords()
	if len(recs) != 2 {
		t.Fatalf("address count after old state load = %d, want 2", len(recs))
	}
	for _, r := range recs {
		if r.Name != "" || r.Kind != "" || r.Withdrawn {
			t.Errorf("old address loaded as %+v, want active with empty name and kind", r)
		}
	}

	_, _, resp := ippDo(t, env, copyToken, ippGetPrinterRequest(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	g := ippPrinterGroup(t, resp)
	if v, ok := g.Get("printer-name").StringValue(); !ok || v != "Copy room" {
		t.Errorf("old copy address printer-name = (%q, %v), want Copy room", v, ok)
	}
	_, _, resp = ippDo(t, env, frontToken, ippGetPrinterRequest(2))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	g = ippPrinterGroup(t, resp)
	if v, ok := g.Bool("color-supported"); !ok || v {
		t.Errorf("old front address color-supported = (%v, %v), want false", v, ok)
	}
	if v, ok := g.Get("printer-name").StringValue(); !ok || v != "Front office" {
		t.Errorf("old front address printer-name = (%q, %v), want Front office", v, ok)
	}

	httpResp, body := env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200 (body %s)", httpResp.StatusCode, body)
	}
	page := string(body)
	for _, want := range []string{"Printer address", "B&amp;W", "addr-old-copy", "addr-old-front", "active"} {
		if !strings.Contains(page, want) {
			t.Errorf("admin page is missing %q for old addresses", want)
		}
	}

	httpResp, body = env.do(http.MethodGet, "/print/"+copyToken, "", nil, nil, "")
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /print/<old token> status = %d, want 200 (body %s)", httpResp.StatusCode, body)
	}
	for _, want := range []string{"Printer address", "Copy room", "Copy address"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("add-printer page for old address is missing %q", want)
		}
	}

	// The admin can add a named address next to the old unnamed ones.
	httpResp, body = env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-copy", "", "Office laptop")
	if httpResp.StatusCode != http.StatusCreated {
		t.Errorf("new named address next to old addresses status = %d, want 201 (body %s)", httpResp.StatusCode, body)
	}
	if got := len(env.addressRecords()); got != 3 {
		t.Errorf("address count after adding a named address = %d, want 3", got)
	}
	if rec := env.activeAddressNamed("member-001", "harbour-copy", "monochrome", "Office laptop"); rec == nil {
		t.Error("new named address next to old addresses was not stored")
	}
	_, _, oldStillOK := ippDo(t, env, copyToken, ippGetPrinterRequest(3))
	ippExpectStatus(t, oldStillOK, ipp.StatusSuccessfulOK)
	logs := env.logs.String()
	for _, token := range []string{copyToken, frontToken} {
		if strings.Contains(logs, token) {
			t.Error("logs contain an old personal printer address token")
		}
	}
}

func TestNormalizeAddressNameRejectsControlsAndFormat(t *testing.T) {
	good := []string{
		"Office laptop",
		"  Front desk Mac  ",
		"Laptop 1",
		"Café",
	}
	for _, in := range good {
		got, ok := normalizeAddressName(in)
		if !ok {
			t.Errorf("normalizeAddressName(%q) ok = false, want true", in)
			continue
		}
		want := strings.TrimSpace(in)
		if got != want {
			t.Errorf("normalizeAddressName(%q) = %q, want %q", in, got, want)
		}
	}
	bad := []string{
		"Lap\ttop",
		"Lap\x00top",
		"Lap\x7ftop",
		"Lap\u0085top",
		"Lap\u202etop",
		"Lap\u200btop",
	}
	for _, in := range bad {
		if got, ok := normalizeAddressName(in); ok {
			t.Errorf("normalizeAddressName(%q) = (%q, true), want refused", in, got)
		}
	}
	if got, ok := normalizeAddressName(strings.Repeat("a", 61)); ok {
		t.Errorf("normalizeAddressName(61 chars) = (%q, true), want refused", got)
	}
}

func TestPersonalAddressLastUsedRollsBackOnFailedSave(t *testing.T) {
	env := newTestEnv(t, nil)
	base := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return base }
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	rec := env.activeAddressNamed("member-001", "harbour-front", "monochrome", "Office laptop")
	if rec == nil {
		t.Fatal("created address was not stored")
	}
	path := filepath.Join(env.dir, "print_addresses.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read print_addresses.json error = %v", err)
	}

	calls := 0
	env.svc.mu.Lock()
	env.svc.saveAddressesHook = func() error {
		calls++
		return errors.New("disk full")
	}
	env.svc.mu.Unlock()

	resp, body = env.do(http.MethodGet, "/print/"+token, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /print/<token> status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	env.svc.mu.Lock()
	saveCalls := calls
	lastUsed := env.svc.printAddresses[rec.ID].LastUsedAt
	env.svc.mu.Unlock()
	if saveCalls != 1 {
		t.Errorf("save calls after first failed last-used save = %d, want 1", saveCalls)
	}
	if lastUsed != nil {
		t.Errorf("failed last-used save left LastUsedAt = %v in memory, want nil", *lastUsed)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read print_addresses.json error = %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Error("print_addresses.json changed after failed last-used save")
	}

	// The failed save does not trip the one-minute guard, so the next use
	// tries again at once.
	resp, body = env.do(http.MethodGet, "/print/"+token, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second GET /print/<token> status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	env.svc.mu.Lock()
	saveCalls = calls
	lastUsed = env.svc.printAddresses[rec.ID].LastUsedAt
	env.svc.mu.Unlock()
	if saveCalls != 2 {
		t.Errorf("save calls after second failed last-used save = %d, want 2", saveCalls)
	}
	if lastUsed != nil {
		t.Errorf("second failed last-used save left LastUsedAt = %v in memory, want nil", *lastUsed)
	}

	// With the save working, the last-used time is stored.
	env.svc.mu.Lock()
	env.svc.saveAddressesHook = nil
	env.svc.mu.Unlock()
	resp, body = env.do(http.MethodGet, "/print/"+token, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("third GET /print/<token> status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	env.svc.mu.Lock()
	lastUsed = env.svc.printAddresses[rec.ID].LastUsedAt
	env.svc.mu.Unlock()
	if lastUsed == nil || !lastUsed.Equal(base) {
		t.Fatalf("LastUsedAt after successful save = %v, want %v", lastUsed, base)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read print_addresses.json error = %v", err)
	}
	if !strings.Contains(string(data), `"last_used_at"`) {
		t.Error("print_addresses.json does not contain last_used_at after successful save")
	}

	// A later failed save restores the previous time rather than leaving the
	// new one in memory.
	later := base.Add(2 * time.Minute)
	env.svc.now = func() time.Time { return later }
	calls = 0
	env.svc.mu.Lock()
	env.svc.saveAddressesHook = func() error {
		calls++
		return errors.New("disk full")
	}
	env.svc.mu.Unlock()
	resp, body = env.do(http.MethodGet, "/print/"+token, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("later GET /print/<token> status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	env.svc.mu.Lock()
	saveCalls = calls
	lastUsed = env.svc.printAddresses[rec.ID].LastUsedAt
	env.svc.mu.Unlock()
	if saveCalls != 1 {
		t.Errorf("save calls after later failed last-used save = %d, want 1", saveCalls)
	}
	if lastUsed == nil || !lastUsed.Equal(base) {
		t.Errorf("LastUsedAt after later failed save = %v, want previous %v", lastUsed, base)
	}
}

func TestPersonalAddressTokensNotInLogsAndAddPrinterPage(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()

	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "color", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	address := "https://prints.harbour-house.example/print/" + token

	for _, header := range []struct {
		name string
		want string
	}{
		{"Cache-Control", "no-store"},
		{"Referrer-Policy", "no-referrer"},
	} {
		if got := resp.Header.Get(header.name); got != header.want {
			t.Errorf("create page %s = %q, want %q", header.name, got, header.want)
		}
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self' 'unsafe-inline'") ||
		!strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("create page Content-Security-Policy = %q, want the unchanged policy", csp)
	}
	if strings.Contains(string(body), `<img`) || strings.Contains(string(body), `<script src`) {
		t.Error("create page loads an external resource")
	}

	// The admin page never shows the token, and lists the name, kind, created
	// date and last used.
	resp, body = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200", resp.StatusCode)
	}
	adminPage := string(body)
	if strings.Contains(adminPage, token) {
		t.Error("admin page shows a personal printer address token")
	}
	for _, want := range []string{"Office laptop", "color", "Front office", "created ", "last used never"} {
		if !strings.Contains(adminPage, want) {
			t.Errorf("admin page is missing %q", want)
		}
	}

	// GET /print/<token> is the Add the printer page.
	resp, body = env.do(http.MethodGet, "/print/"+token, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /print/<token> status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Errorf("add-printer page Content-Type = %q, want text/html", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("add-printer page Cache-Control = %q, want no-store", got)
	}
	if got := resp.Header.Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("add-printer page Referrer-Policy = %q, want no-referrer", got)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self' 'unsafe-inline'") ||
		!strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("add-printer page Content-Security-Policy = %q, want the unchanged policy", csp)
	}
	page := string(body)
	for _, want := range []string{
		"<code id=\"printer-address\">" + address + "</code>",
		"Copy address",
		`id="copy-address"`,
		"navigator.clipboard.writeText",
		"Front office color",
		"Office laptop",
		"color",
		"Add-Printer -IppURL &#39;" + address + "&#39; -Name &#39;Front office color&#39;",
		"Microsoft IPP Class Driver",
		"System Settings &gt; Printers &amp; Scanners",
		"Add Printer",
		"IPP/AirPrint",
		"Use AirPrint to print from your iPhone or iPad",
		"<svg",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("add-printer page is missing %q", want)
		}
	}
	if strings.Contains(page, `<img`) || strings.Contains(page, `<script src`) {
		t.Error("add-printer page loads an external resource")
	}
	script := extractScript(t, body)
	if strings.Contains(script, token) {
		t.Error("inline copy script contains the token")
	}
	for _, bad := range []string{"fetch(", "XMLHttpRequest", "location"} {
		if strings.Contains(script, bad) {
			t.Errorf("inline copy script contains %q", bad)
		}
	}

	// An unknown or withdrawn token gets the same plain 404 with no-store and
	// no token echoed.
	resp, unknownBody := env.do(http.MethodGet, "/print/"+strings.Repeat("a", 32), "", nil, nil, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown token GET status = %d, want 404", resp.StatusCode)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("unknown token GET Cache-Control = %q, want no-store", got)
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
		t.Errorf("unknown token GET Content-Type = %q, want text/plain", got)
	}
	if strings.Contains(string(unknownBody), strings.Repeat("a", 32)) {
		t.Error("unknown token 404 echoes the token")
	}
	rec := env.activeAddressNamed("member-001", "harbour-front", "color", "Office laptop")
	if rec == nil {
		t.Fatal("created address was not stored")
	}
	resp, body = env.withdrawAddress(adminCookie, adminCSRF, "member-001", rec.ID)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	resp, withdrawnBody := env.do(http.MethodGet, "/print/"+token, "", nil, nil, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("withdrawn token GET status = %d, want 404", resp.StatusCode)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("withdrawn token GET Cache-Control = %q, want no-store", got)
	}
	if !bytes.Equal(unknownBody, withdrawnBody) {
		t.Error("withdrawn token GET answer differs from the unknown token answer")
	}
	if strings.Contains(string(withdrawnBody), token) {
		t.Error("withdrawn token 404 echoes the token")
	}

	logs := env.logs.String()
	if strings.Contains(logs, token) {
		t.Error("logs contain a personal printer address token")
	}
}

func TestAddPrinterPageMatchesGuide(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "color", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	resp, body = env.do(http.MethodGet, "/print/"+token, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /print/<token> status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	page := string(body)

	guideData, err := os.ReadFile(filepath.Join("..", "..", "guide", "add-printer.md"))
	if err != nil {
		t.Fatalf("read guide/add-printer.md error = %v", err)
	}
	guide := string(guideData)
	for _, want := range []string{
		"Add-Printer -IppURL",
		"Microsoft IPP Class Driver",
		"System Settings > Printers & Scanners",
		"Add Printer",
		"IPP/AirPrint",
		"select the old profile",
		"click Remove",
		"VPN & Device Management",
		"tap Remove Profile",
		"Install or remove configuration profiles on iPhone",
		"https://support.apple.com/guide/iphone/install-or-remove-configuration-profiles-iph6c493b19/ios",
		"Use AirPrint to print from your iPhone or iPad",
		"Front office",
		"Front office color",
		"Printer address",
		"Copy address",
		"withdraw",
		"replace",
		sharedComputerWarningText,
	} {
		if !strings.Contains(guide, want) {
			t.Errorf("guide/add-printer.md is missing %q", want)
		}
	}
	if strings.Contains(guide, "for your own account") {
		t.Error("guide/add-printer.md says the printer is added for your own account")
	}
	guideWords := strings.Join(strings.Fields(guide), " ")
	for _, want := range []string{
		"the built-in Microsoft IPP Class Driver did not check the server certificate in our real test",
		"a self-signed or untrusted certificate therefore does not protect the personal address against someone in the middle on Windows",
		"Use a publicly trusted certificate and a trusted network",
	} {
		if !strings.Contains(guideWords, want) {
			t.Errorf("guide/add-printer.md is missing the certificate note %q", want)
		}
	}
	readmeData, err := os.ReadFile(filepath.Join("..", "..", "guide", "README.md"))
	if err != nil {
		t.Fatalf("read guide/README.md error = %v", err)
	}
	readmeWords := strings.Join(strings.Fields(string(readmeData)), " ")
	for _, want := range []string{
		"the built-in Microsoft IPP Class Driver did not check the server certificate in our real test",
		"a self-signed or untrusted certificate therefore does not protect the personal address against someone in the middle on Windows",
		"Use a publicly trusted certificate and a trusted network",
	} {
		if !strings.Contains(readmeWords, want) {
			t.Errorf("guide/README.md is missing the certificate note %q", want)
		}
	}
	for _, want := range []string{
		"Add-Printer -IppURL",
		"Microsoft IPP Class Driver",
		"System Settings &gt; Printers &amp; Scanners",
		"Add Printer",
		"IPP/AirPrint",
		"System Settings &gt; General &gt; Device Management: select the old profile and click Remove",
		"Settings &gt; General &gt; VPN &amp; Device Management: select the old profile and tap Remove Profile",
		"Install or remove configuration profiles on iPhone",
		"https://support.apple.com/guide/iphone/install-or-remove-configuration-profiles-iph6c493b19/ios",
		"Use AirPrint to print from your iPhone or iPad",
		"Front office color",
		"Office laptop",
		"Copy address",
		sharedComputerWarningText,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("add-printer page is missing %q from the guide", want)
		}
	}
	if strings.Contains(guide, "prints.harbour-house.example") {
		t.Error("guide/add-printer.md uses the sample service host; use https://print.example")
	}

	protocolData, err := os.ReadFile(filepath.Join("..", "..", "guide", "protocol.md"))
	if err != nil {
		t.Fatalf("read guide/protocol.md error = %v", err)
	}
	protocolDoc := string(protocolData)
	for _, want := range []string{
		"Several active addresses per person, printer and kind",
		"GET /print/{token}",
		"Copy address",
		"name",
		"replace",
		"withdraw",
		"`printer-uuid` is a version 4 RFC 4122 shaped URN derived deterministically from a SHA-256 of a fixed domain string plus the address record id, never from the printer id or the token",
	} {
		if !strings.Contains(protocolDoc, want) {
			t.Errorf("guide/protocol.md is missing %q", want)
		}
	}
}

// --- One-click downloads on the Add the printer page ------------------------

const hostileOneClickPrinterName = "O'Brien $(calc) \"x\" <tag> \x60x; &"

const sharedComputerWarningText = "everyone who uses this computer can print with it and the pages are counted for you; on a shared computer use the web page"

func assertDownloadHeaders(t *testing.T, resp *http.Response, wantType, wantFilename string) {
	t.Helper()
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := resp.Header.Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy = %q, want no-referrer", got)
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, wantType) {
		t.Errorf("Content-Type = %q, want %q", got, wantType)
	}
	wantDisposition := `attachment; filename="` + wantFilename + `"`
	if got := resp.Header.Get("Content-Disposition"); got != wantDisposition {
		t.Errorf("Content-Disposition = %q, want %q", got, wantDisposition)
	}
}

// scriptCommandLines returns the non-comment, non-blank lines of a PowerShell
// script after an optional UTF-8 byte order mark.
func scriptCommandLines(body string) []string {
	body = strings.TrimPrefix(body, "\ufeff")
	var out []string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}

func isPowerShellQuote(r rune) bool {
	switch r {
	case '\'', '\u2018', '\u2019', '\u201a', '\u201b':
		return true
	}
	return false
}

// hasUnpairedPowerShellQuote reports whether script has a rune PowerShell
// treats as a single quote that is not part of a doubled pair inside a
// single-quoted literal.
func hasUnpairedPowerShellQuote(script string) bool {
	in := false
	rs := []rune(script)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		if !isPowerShellQuote(r) {
			continue
		}
		if in {
			if i+1 < len(rs) && rs[i+1] == r {
				i++
				continue
			}
			in = false
			continue
		}
		in = true
	}
	return in
}

// downloadScript fetches the Windows script, checks its UTF-8 byte order mark
// and Content-Length, and returns the decoded script after the BOM.
func downloadScript(t *testing.T, env *testEnv, token string) (string, []byte) {
	t.Helper()
	resp, body := env.do(http.MethodGet, "/print/"+token+windowsScriptSuffix, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body %s)", windowsScriptSuffix, resp.StatusCode, body)
	}
	assertDownloadHeaders(t, resp, "text/plain", windowsScriptFilename)
	if len(body) < 3 || !bytes.Equal(body[:3], []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatal("Windows script does not start with a UTF-8 byte order mark")
	}
	if got := resp.Header.Get("Content-Length"); got != strconv.Itoa(len(body)) {
		t.Errorf("Content-Length = %q, want %d including the BOM", got, len(body))
	}
	if !utf8.Valid(body[3:]) {
		t.Fatal("Windows script after the BOM is not valid UTF-8")
	}
	return string(body[3:]), body
}

// assertWindowsScriptSafe checks the shared structure of a generated Windows
// script: quoting, existing-printer check before Add-Printer, try/catch,
// plain result messages, wait for key, and no Remove-Printer or Set-Printer.
func assertWindowsScriptSafe(t *testing.T, script string) {
	t.Helper()
	if hasUnpairedPowerShellQuote(script) {
		t.Error("Windows script has an unpaired single-quote character")
	}
	for _, bad := range []string{"Remove-Printer", "Set-Printer"} {
		if strings.Contains(script, bad) {
			t.Errorf("Windows script contains %q", bad)
		}
	}
	for _, want := range []string{
		"$ErrorActionPreference = 'Stop'",
		"Get-Printer -Name '",
		"-ErrorAction SilentlyContinue",
		"try {",
		"} catch {",
		"$_.Exception.Message",
		"A printer with this name already exists. Nothing was changed. If it is an old one, remove it in Settings and run this again.",
		"The printer was added.",
		"The printer could not be added: ",
		"Read-Host -Prompt 'Press Enter to close'",
		sharedComputerWarningText,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("Windows script is missing %q", want)
		}
	}
	if strings.Contains(script, "for your own account") {
		t.Error("Windows script says the printer is added for your own account")
	}
	get := strings.Index(script, "Get-Printer -Name '")
	add := strings.Index(script, "Add-Printer -IppURL '")
	if get < 0 || add < 0 || get >= add {
		t.Errorf("Get-Printer check at %d is not before Add-Printer at %d", get, add)
	}
}

func TestWindowsScriptDownload(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "color", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	address := "https://prints.harbour-house.example/print/" + token

	resp, body = env.do(http.MethodGet, "/print/"+token+windowsScriptSuffix, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body %s)", windowsScriptSuffix, resp.StatusCode, body)
	}
	assertDownloadHeaders(t, resp, "text/plain", windowsScriptFilename)
	if strings.Contains(resp.Header.Get("Content-Disposition"), token) {
		t.Error("Content-Disposition contains the token")
	}
	if strings.Contains(resp.Header.Get("Content-Disposition"), "Front office") {
		t.Error("Content-Disposition contains the printer name")
	}
	script, _ := downloadScript(t, env, token)
	for _, want := range []string{
		"Run with PowerShell",
		"right-click",
		"Settings > Bluetooth & devices > Printers & scanners",
		"Windows policy",
		"This file contains your private printer address",
		"$existing = Get-Printer -Name 'Front office color' -ErrorAction SilentlyContinue",
		"Add-Printer -IppURL '" + address + "' -Name 'Front office color'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("Windows script is missing %q", want)
		}
	}
	assertWindowsScriptSafe(t, script)
}

func TestWindowsScriptHostilePrinterName(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.Printers = append(cfg.Printers, protocol.Printer{
			ID: "harbour-hostile", Name: hostileOneClickPrinterName, Paper: []string{"A4"},
		})
	})
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-hostile", "", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	address := "https://prints.harbour-house.example/print/" + token

	resp, body = env.do(http.MethodGet, "/print/"+token+windowsScriptSuffix, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body %s)", windowsScriptSuffix, resp.StatusCode, body)
	}
	assertDownloadHeaders(t, resp, "text/plain", windowsScriptFilename)
	script, _ := downloadScript(t, env, token)
	escapedName := strings.ReplaceAll(hostileOneClickPrinterName, "'", "''")
	for _, want := range []string{
		"$existing = Get-Printer -Name '" + escapedName + "' -ErrorAction SilentlyContinue",
		"Add-Printer -IppURL '" + address + "' -Name '" + escapedName + "'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("Windows script is missing %q", want)
		}
	}
	assertWindowsScriptSafe(t, script)
	if strings.Contains(script, "'O'Brien") {
		t.Error("Windows script contains an unescaped single quote from the printer name")
	}
	if !strings.Contains(script, "''") {
		t.Error("Windows script does not double the single quote in the printer name")
	}
}

func TestWindowsScriptBOMAndUnicodePrinterName(t *testing.T) {
	const unicodeName = "Front office Ñ€é"
	env := newTestEnv(t, func(cfg *Config) {
		cfg.Printers = append(cfg.Printers, protocol.Printer{
			ID: "harbour-unicode", Name: unicodeName, Paper: []string{"A4"},
		})
	})
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-unicode", "", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	address := "https://prints.harbour-house.example/print/" + token
	script, raw := downloadScript(t, env, token)
	if !bytes.Equal(raw[:3], []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatalf("Windows script BOM = % x, want ef bb bf", raw[:3])
	}
	if strings.ContainsRune(script, utf8.RuneError) {
		t.Error("Windows script contains a replacement character")
	}
	assertWindowsScriptSafe(t, script)
	for _, want := range []string{
		"$existing = Get-Printer -Name '" + unicodeName + "' -ErrorAction SilentlyContinue",
		"Add-Printer -IppURL '" + address + "' -Name '" + unicodeName + "'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("Windows script is missing %q", want)
		}
	}
}

func TestWindowsScriptDoublesAllPowerShellSingleQuotes(t *testing.T) {
	cases := []struct {
		name  string
		quote string
	}{
		{"U+0027", "'"},
		{"U+2018", "\u2018"},
		{"U+2019", "\u2019"},
		{"U+201A", "\u201a"},
		{"U+201B", "\u201b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := "Harbour " + tc.quote + " office"
			env := newTestEnv(t, func(cfg *Config) {
				cfg.Printers = append(cfg.Printers, protocol.Printer{
					ID: "harbour-quote", Name: name, Paper: []string{"A4"},
				})
			})
			adminCookie, adminCSRF := env.adminLogin()
			resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-quote", "", "Office laptop")
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
			}
			token := extractAddressToken(t, body)
			address := "https://prints.harbour-house.example/print/" + token
			script, _ := downloadScript(t, env, token)
			assertWindowsScriptSafe(t, script)
			doubled := tc.quote + tc.quote
			for _, want := range []string{
				"$existing = Get-Printer -Name 'Harbour " + doubled + " office' -ErrorAction SilentlyContinue",
				"Add-Printer -IppURL '" + address + "' -Name 'Harbour " + doubled + " office'",
			} {
				if !strings.Contains(script, want) {
					t.Errorf("Windows script is missing %q", want)
				}
			}
			if strings.Contains(script, "Harbour "+tc.quote+" office") {
				t.Errorf("Windows script contains an undoubled %q from the printer name", tc.quote)
			}
		})
	}
}

func pageScriptCommand(t *testing.T, page string) string {
	t.Helper()
	const marker = "<code>Add-Printer -IppURL "
	start := strings.Index(page, marker)
	if start < 0 {
		t.Fatalf("page has no Add-Printer script command: %s", page)
	}
	start += len("<code>")
	end := strings.Index(page[start:], "</code>")
	if end < 0 {
		t.Fatalf("page Add-Printer script command is not closed")
	}
	return page[start : start+end]
}

func TestAddPrinterPageQuotesScriptCommand(t *testing.T) {
	cases := []struct {
		name  string
		quote string
	}{
		{"U+0027", "'"},
		{"U+2018", "\u2018"},
		{"U+2019", "\u2019"},
		{"U+201A", "\u201a"},
		{"U+201B", "\u201b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := "Harbour " + tc.quote + " office"
			env := newTestEnv(t, func(cfg *Config) {
				cfg.Printers = append(cfg.Printers, protocol.Printer{
					ID: "harbour-quote", Name: name, Paper: []string{"A4"},
				})
			})
			adminCookie, adminCSRF := env.adminLogin()
			resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-quote", "", "Office laptop")
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
			}
			token := extractAddressToken(t, body)
			address := "https://prints.harbour-house.example/print/" + token

			resp, pageBody := env.do(http.MethodGet, "/print/"+token, "", nil, nil, "")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /print/<token> status = %d, want 200 (body %s)", resp.StatusCode, pageBody)
			}
			rawCommand := pageScriptCommand(t, string(pageBody))
			wantCommand := "Add-Printer -IppURL " + powerShellSingleQuoted(address) + " -Name " + powerShellSingleQuoted(name)
			if got := html.UnescapeString(rawCommand); got != wantCommand {
				t.Errorf("page command = %q, want %q", got, wantCommand)
			}
			if strings.Contains(rawCommand, "'") {
				t.Errorf("page command contains a raw ASCII single quote: %q", rawCommand)
			}
			undoubled := "Harbour " + tc.quote + " office"
			if strings.Contains(rawCommand, undoubled) || strings.Contains(rawCommand, html.EscapeString(undoubled)) {
				t.Errorf("page command contains an undoubled quote %q: %q", tc.quote, rawCommand)
			}
			script, _ := downloadScript(t, env, token)
			assertWindowsScriptSafe(t, script)
			doubled := tc.quote + tc.quote
			for _, want := range []string{
				"$existing = Get-Printer -Name 'Harbour " + doubled + " office' -ErrorAction SilentlyContinue",
				"Add-Printer -IppURL '" + address + "' -Name 'Harbour " + doubled + " office'",
			} {
				if !strings.Contains(script, want) {
					t.Errorf("Windows script is missing %q", want)
				}
			}
		})
	}
}

type testPlistNode struct {
	name     string
	text     string
	children []*testPlistNode
}

// parseTestPlist parses an XML property list into a small node tree so the
// tests can check that the profile is well-formed and has exactly the
// expected keys and values.
func parseTestPlist(t *testing.T, data []byte) *testPlistNode {
	t.Helper()
	dec := xml.NewDecoder(bytes.NewReader(data))
	var stack []*testPlistNode
	var root *testPlistNode
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("profile is not well-formed XML: %v", err)
		}
		switch v := tok.(type) {
		case xml.StartElement:
			node := &testPlistNode{name: v.Name.Local}
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, node)
			} else {
				root = node
			}
			stack = append(stack, node)
		case xml.EndElement:
			if len(stack) == 0 {
				t.Fatal("profile XML has an unmatched end element")
			}
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].text += string(v)
			}
		}
	}
	if root == nil || len(stack) != 0 {
		t.Fatal("profile XML is empty or unbalanced")
	}
	return root
}

func testPlistDict(t *testing.T, node *testPlistNode) map[string]*testPlistNode {
	t.Helper()
	if node == nil || node.name != "dict" {
		t.Fatalf("plist node = %+v, want <dict>", node)
	}
	if len(node.children)%2 != 0 {
		t.Fatalf("plist <dict> has %d children, want key/value pairs", len(node.children))
	}
	out := make(map[string]*testPlistNode)
	for i := 0; i < len(node.children); i += 2 {
		keyNode := node.children[i]
		valueNode := node.children[i+1]
		if keyNode.name != "key" {
			t.Fatalf("plist dict child %d = <%s>, want <key>", i, keyNode.name)
		}
		key := strings.TrimSpace(keyNode.text)
		if _, dup := out[key]; dup {
			t.Fatalf("plist dict has duplicate key %q", key)
		}
		out[key] = valueNode
	}
	return out
}

func testPlistString(t *testing.T, d map[string]*testPlistNode, key string) string {
	t.Helper()
	v, ok := d[key]
	if !ok {
		t.Fatalf("plist dict is missing key %q", key)
	}
	if v.name != "string" {
		t.Fatalf("plist key %q is <%s>, want <string>", key, v.name)
	}
	return v.text
}

func testPlistKeys(t *testing.T, d map[string]*testPlistNode, want ...string) {
	t.Helper()
	seen := make(map[string]bool, len(want))
	for _, key := range want {
		seen[key] = true
		if _, ok := d[key]; !ok {
			t.Errorf("plist dict is missing key %q", key)
		}
	}
	for key := range d {
		if !seen[key] {
			t.Errorf("plist dict has unexpected key %q", key)
		}
	}
}

func isUUIDv4(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	if s[14] != '4' {
		return false
	}
	switch s[19] {
	case '8', '9', 'a', 'b', 'A', 'B':
		return true
	}
	return false
}

// assertAppleProfile checks the parsed profile and returns the top-level and
// payload UUIDs.
func assertAppleProfile(t *testing.T, body []byte, wantHost, wantPort, wantPath, wantName string) (string, string) {
	t.Helper()
	root := parseTestPlist(t, body)
	if root.name != "plist" {
		t.Fatalf("profile root = <%s>, want <plist>", root.name)
	}
	if len(root.children) != 1 {
		t.Fatalf("plist has %d value children, want 1", len(root.children))
	}
	top := testPlistDict(t, root.children[0])
	testPlistKeys(t, top,
		"PayloadType", "PayloadVersion", "PayloadDisplayName", "PayloadDescription",
		"PayloadOrganization", "PayloadIdentifier", "PayloadUUID", "PayloadContent",
	)
	if got := testPlistString(t, top, "PayloadType"); got != "Configuration" {
		t.Errorf("top PayloadType = %q, want Configuration", got)
	}
	if version := top["PayloadVersion"]; version == nil || version.name != "integer" || strings.TrimSpace(version.text) != "1" {
		t.Errorf("top PayloadVersion = %+v, want integer 1", version)
	}
	if got := testPlistString(t, top, "PayloadDisplayName"); got != wantName {
		t.Errorf("top PayloadDisplayName = %q, want %q", got, wantName)
	}
	if got := testPlistString(t, top, "PayloadDescription"); got != appleProfileDescription {
		t.Errorf("top PayloadDescription = %q, want the fixed description", got)
	}
	if got := testPlistString(t, top, "PayloadOrganization"); got != "Open Print Room" {
		t.Errorf("top PayloadOrganization = %q, want Open Print Room", got)
	}
	topID := testPlistString(t, top, "PayloadIdentifier")
	topUUID := testPlistString(t, top, "PayloadUUID")
	if topID == "" {
		t.Error("top PayloadIdentifier is empty")
	}
	if !isUUIDv4(topUUID) {
		t.Errorf("top PayloadUUID = %q, want a version 4 UUID", topUUID)
	}
	content := top["PayloadContent"]
	if content == nil || content.name != "array" || len(content.children) != 1 {
		t.Fatalf("PayloadContent = %+v, want an array with one payload", content)
	}
	payload := testPlistDict(t, content.children[0])
	testPlistKeys(t, payload,
		"PayloadType", "PayloadVersion", "PayloadDisplayName",
		"PayloadIdentifier", "PayloadUUID", "AirPrint",
	)
	if got := testPlistString(t, payload, "PayloadType"); got != "com.apple.airprint" {
		t.Errorf("payload PayloadType = %q, want com.apple.airprint", got)
	}
	if version := payload["PayloadVersion"]; version == nil || version.name != "integer" || strings.TrimSpace(version.text) != "1" {
		t.Errorf("payload PayloadVersion = %+v, want integer 1", version)
	}
	if got := testPlistString(t, payload, "PayloadDisplayName"); got != wantName {
		t.Errorf("payload PayloadDisplayName = %q, want %q", got, wantName)
	}
	payloadID := testPlistString(t, payload, "PayloadIdentifier")
	payloadUUID := testPlistString(t, payload, "PayloadUUID")
	if payloadID == "" || payloadID == topID {
		t.Errorf("payload PayloadIdentifier = %q, top = %q, want a different non-empty value", payloadID, topID)
	}
	if !isUUIDv4(payloadUUID) || payloadUUID == topUUID {
		t.Errorf("payload PayloadUUID = %q, top = %q, want a different version 4 UUID", payloadUUID, topUUID)
	}
	air := payload["AirPrint"]
	if air == nil || air.name != "array" || len(air.children) != 1 {
		t.Fatalf("AirPrint = %+v, want an array with one item", air)
	}
	item := testPlistDict(t, air.children[0])
	testPlistKeys(t, item, "IPAddress", "ResourcePath", "Port", "ForceTLS")
	if got := testPlistString(t, item, "IPAddress"); got != wantHost {
		t.Errorf("AirPrint IPAddress = %q, want %q", got, wantHost)
	}
	if got := testPlistString(t, item, "ResourcePath"); got != wantPath {
		t.Errorf("AirPrint ResourcePath = %q, want %q", got, wantPath)
	}
	port := item["Port"]
	if port == nil || port.name != "integer" || strings.TrimSpace(port.text) != wantPort {
		t.Errorf("AirPrint Port = %+v, want integer %s", port, wantPort)
	}
	tls := item["ForceTLS"]
	if tls == nil || tls.name != "true" || len(tls.children) != 0 || strings.TrimSpace(tls.text) != "" {
		t.Errorf("AirPrint ForceTLS = %+v, want <true/>", tls)
	}
	return topUUID, payloadUUID
}

func appleProfileIdentifiers(t *testing.T, body []byte) (topID, topUUID, payloadID, payloadUUID string) {
	t.Helper()
	root := parseTestPlist(t, body)
	if root.name != "plist" || len(root.children) != 1 {
		t.Fatalf("profile root = %+v, want a plist with one value", root)
	}
	top := testPlistDict(t, root.children[0])
	content := top["PayloadContent"]
	if content == nil || content.name != "array" || len(content.children) != 1 {
		t.Fatalf("PayloadContent = %+v, want an array with one payload", content)
	}
	payload := testPlistDict(t, content.children[0])
	return testPlistString(t, top, "PayloadIdentifier"),
		testPlistString(t, top, "PayloadUUID"),
		testPlistString(t, payload, "PayloadIdentifier"),
		testPlistString(t, payload, "PayloadUUID")
}

func TestAppleProfileDownload(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "color", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	rec := env.activeAddressNamed("member-001", "harbour-front", "color", "Office laptop")
	if rec == nil {
		t.Fatal("created address was not stored")
	}

	resp, body = env.do(http.MethodGet, "/print/"+token+appleProfileSuffix, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body %s)", appleProfileSuffix, resp.StatusCode, body)
	}
	assertDownloadHeaders(t, resp, "application/x-apple-aspen-config", appleProfileFilename)
	if strings.Contains(resp.Header.Get("Content-Disposition"), token) {
		t.Error("Content-Disposition contains the token")
	}
	if strings.Contains(resp.Header.Get("Content-Disposition"), "Front office") {
		t.Error("Content-Disposition contains the printer name")
	}
	topUUID, payloadUUID := assertAppleProfile(t, body,
		"prints.harbour-house.example", "443", "/print/"+token, "Front office color")
	topID, topUUID2, payloadID, payloadUUID2 := appleProfileIdentifiers(t, body)
	if topID != "org.openprintroom.printer.profile."+rec.ID {
		t.Errorf("top PayloadIdentifier = %q, want org.openprintroom.printer.profile.%s", topID, rec.ID)
	}
	if payloadID != "org.openprintroom.printer.airprint."+rec.ID {
		t.Errorf("payload PayloadIdentifier = %q, want org.openprintroom.printer.airprint.%s", payloadID, rec.ID)
	}
	if topUUID != topUUID2 || payloadUUID != payloadUUID2 {
		t.Fatal("profile UUIDs differ from the parsed identifiers")
	}

	// A second download for the same address has the same identifiers and
	// UUIDs at both levels.
	resp2, body2 := env.do(http.MethodGet, "/print/"+token+appleProfileSuffix, "", nil, nil, "")
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second GET %s status = %d, want 200 (body %s)", appleProfileSuffix, resp2.StatusCode, body2)
	}
	topUUIDB, payloadUUIDB := assertAppleProfile(t, body2,
		"prints.harbour-house.example", "443", "/print/"+token, "Front office color")
	topIDB, _, payloadIDB, _ := appleProfileIdentifiers(t, body2)
	if topIDB != topID || payloadIDB != payloadID || topUUIDB != topUUID || payloadUUIDB != payloadUUID {
		t.Errorf("second download identifiers = (%q, %q, %q, %q), want the same as the first (%q, %q, %q, %q)",
			topIDB, payloadIDB, topUUIDB, payloadUUIDB, topID, payloadID, topUUID, payloadUUID)
	}

	// A different address gets different identifiers and UUIDs.
	resp, body = env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "color", "Second laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create second address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	otherToken := extractAddressToken(t, body)
	resp, body = env.do(http.MethodGet, "/print/"+otherToken+appleProfileSuffix, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET second %s status = %d, want 200 (body %s)", appleProfileSuffix, resp.StatusCode, body)
	}
	otherTopID, otherTopUUID, otherPayloadID, otherPayloadUUID := appleProfileIdentifiers(t, body)
	if otherTopID == topID || otherPayloadID == payloadID || otherTopUUID == topUUID || otherPayloadUUID == payloadUUID {
		t.Error("a different address reused the profile identifiers or UUIDs")
	}

	// Replacing the address gives a new record id and new identifiers.
	resp, body = env.replaceAddress(adminCookie, adminCSRF, "member-001", rec.ID)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("replace address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	replacedToken := extractAddressToken(t, body)
	resp, body = env.do(http.MethodGet, "/print/"+replacedToken+appleProfileSuffix, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET replaced %s status = %d, want 200 (body %s)", appleProfileSuffix, resp.StatusCode, body)
	}
	repTopID, repTopUUID, repPayloadID, repPayloadUUID := appleProfileIdentifiers(t, body)
	if repTopID == topID || repPayloadID == payloadID || repTopUUID == topUUID || repPayloadUUID == payloadUUID {
		t.Error("a replaced address reused the profile identifiers or UUIDs")
	}
}

func TestAppleProfileHostilePrinterName(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.Printers = append(cfg.Printers, protocol.Printer{
			ID: "harbour-hostile", Name: hostileOneClickPrinterName, Paper: []string{"A4"},
		})
	})
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-hostile", "", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)

	resp, body = env.do(http.MethodGet, "/print/"+token+appleProfileSuffix, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200 (body %s)", appleProfileSuffix, resp.StatusCode, body)
	}
	assertDownloadHeaders(t, resp, "application/x-apple-aspen-config", appleProfileFilename)
	assertAppleProfile(t, body,
		"prints.harbour-house.example", "443", "/print/"+token, hostileOneClickPrinterName)
	if bytes.Contains(body, []byte("<tag>")) {
		t.Error("profile contains an unescaped hostile tag from the printer name")
	}
	if !bytes.Contains(body, []byte("&lt;tag&gt;")) {
		t.Error("profile does not contain the escaped hostile printer name")
	}
}

// assertValidXMLText fails when text is not valid UTF-8 or contains a rune
// that XML 1.0 does not allow in character data.
func assertValidXMLText(t *testing.T, label, text string) {
	t.Helper()
	if !utf8.ValidString(text) {
		t.Errorf("%s is not valid UTF-8", label)
	}
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		i += size
		if r == utf8.RuneError && size == 1 {
			t.Errorf("%s contains an invalid UTF-8 byte", label)
			continue
		}
		allowed := r == 0x09 ||
			r == 0x0A ||
			r == 0x0D ||
			(r >= 0x20 && r <= 0xD7FF) ||
			(r >= 0xE000 && r <= 0xFFFD) ||
			(r >= 0x10000 && r <= 0x10FFFF)
		if !allowed {
			t.Errorf("%s contains XML-illegal rune %U", label, r)
		}
	}
}

func TestPrintDownloadsDropXMLIllegalPrinterNameCharacters(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		cleaned string
	}{
		{"noncharacters", "Harbour \ufffe\uffff printer", "Harbour  printer"},
		{"lone invalid UTF-8", "Harbour \xff printer", "Harbour  printer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, func(cfg *Config) {
				cfg.Printers = append(cfg.Printers, protocol.Printer{
					ID: "harbour-odd", Name: tc.raw, Paper: []string{"A4"},
				})
			})
			adminCookie, adminCSRF := env.adminLogin()
			resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-odd", "", "Office laptop")
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
			}
			token := extractAddressToken(t, body)
			address := "https://prints.harbour-house.example/print/" + token
			wantPrinterLine := "Printer: " + tc.cleaned + " (B&amp;W)"
			if !strings.Contains(string(body), wantPrinterLine) {
				t.Errorf("one-time page does not show the cleaned printer name %q", tc.cleaned)
			}

			resp, pageBody := env.do(http.MethodGet, "/print/"+token, "", nil, nil, "")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /print/<token> status = %d, want 200 (body %s)", resp.StatusCode, pageBody)
			}
			if !strings.Contains(string(pageBody), wantPrinterLine) {
				t.Errorf("Add the printer page does not show the cleaned printer name %q", tc.cleaned)
			}

			script, _ := downloadScript(t, env, token)
			assertValidXMLText(t, "Windows script", script)
			assertWindowsScriptSafe(t, script)
			for _, want := range []string{
				"$existing = Get-Printer -Name '" + tc.cleaned + "' -ErrorAction SilentlyContinue",
				"Add-Printer -IppURL '" + address + "' -Name '" + tc.cleaned + "'",
			} {
				if !strings.Contains(script, want) {
					t.Errorf("Windows script is missing %q", want)
				}
			}

			resp, profileBody := env.do(http.MethodGet, "/print/"+token+appleProfileSuffix, "", nil, nil, "")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200 (body %s)", appleProfileSuffix, resp.StatusCode, profileBody)
			}
			assertDownloadHeaders(t, resp, "application/x-apple-aspen-config", appleProfileFilename)
			assertValidXMLText(t, "Apple profile", string(profileBody))
			assertAppleProfile(t, profileBody,
				"prints.harbour-house.example", "443", "/print/"+token, tc.cleaned)
		})
	}
}

func TestPrintDownloadsRefuseControlCharacters(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"line feed", "Harbour \n printer"},
		{"tab", "Harbour \t printer"},
		{"null", "Harbour \x00 printer"},
		{"escape", "Harbour \x1b printer"},
		{"delete", "Harbour \x7f printer"},
		{"line separator", "Harbour \u2028 printer"},
		{"next line", "Harbour \u0085 printer"},
		{"start of heading", "Harbour \x01 printer"},
		{"vertical tab and form feed", "Harbour \x0b\x0c printer"},
		{"unit separator", "Harbour \x1f printer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, func(cfg *Config) {
				cfg.Printers = append(cfg.Printers, protocol.Printer{
					ID: "harbour-odd", Name: tc.raw, Paper: []string{"A4"},
				})
			})
			adminCookie, adminCSRF := env.adminLogin()
			resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-odd", "", "Office laptop")
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
			}
			token := extractAddressToken(t, body)
			for _, suffix := range []string{windowsScriptSuffix, appleProfileSuffix} {
				resp, body = env.do(http.MethodGet, "/print/"+token+suffix, "", nil, nil, "")
				if resp.StatusCode != http.StatusInternalServerError {
					t.Errorf("%s status = %d, want 500 (body %s)", suffix, resp.StatusCode, body)
				}
				if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
					t.Errorf("%s Content-Type = %q, want text/plain", suffix, got)
				}
				if got := resp.Header.Get("Cache-Control"); got != "no-store" {
					t.Errorf("%s Cache-Control = %q, want no-store", suffix, got)
				}
				if got := resp.Header.Get("Content-Disposition"); got != "" {
					t.Errorf("%s Content-Disposition = %q, want empty", suffix, got)
				}
				if string(body) != "Something went wrong.\n" {
					t.Errorf("%s body = %q, want the plain error", suffix, body)
				}
				for _, forbidden := range []string{token, "<plist", "com.apple.airprint", "Add-Printer", "Get-Printer"} {
					if strings.Contains(string(body), forbidden) {
						t.Errorf("%s 500 body contains %q", suffix, forbidden)
					}
				}
			}
		})
	}
}

func TestPrintDownloadsRefuseControlCharactersInAddress(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.PublicURL = "https://prints.harbour-house.example\u2028"
	})
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	for _, suffix := range []string{windowsScriptSuffix, appleProfileSuffix} {
		resp, body = env.do(http.MethodGet, "/print/"+token+suffix, "", nil, nil, "")
		if resp.StatusCode != http.StatusInternalServerError {
			t.Errorf("%s status = %d, want 500 (body %s)", suffix, resp.StatusCode, body)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s Cache-Control = %q, want no-store", suffix, got)
		}
		if got := resp.Header.Get("Content-Disposition"); got != "" {
			t.Errorf("%s Content-Disposition = %q, want empty", suffix, got)
		}
		if string(body) != "Something went wrong.\n" {
			t.Errorf("%s body = %q, want the plain error", suffix, body)
		}
	}
}

func TestAppleProfilePortFromPublicURL(t *testing.T) {
	cases := []struct {
		name      string
		publicURL string
		wantPort  string
	}{
		{"custom port", "https://print.example:8443", "8443"},
		{"default port", "https://print.example", "443"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, func(cfg *Config) {
				cfg.PublicURL = tc.publicURL
			})
			adminCookie, adminCSRF := env.adminLogin()
			resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", "Office laptop")
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
			}
			token := extractAddressToken(t, body)
			resp, body = env.do(http.MethodGet, "/print/"+token+appleProfileSuffix, "", nil, nil, "")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200 (body %s)", appleProfileSuffix, resp.StatusCode, body)
			}
			assertDownloadHeaders(t, resp, "application/x-apple-aspen-config", appleProfileFilename)
			assertAppleProfile(t, body, "print.example", tc.wantPort, "/print/"+token, "Front office")
		})
	}
}

func TestPrintDownloadsRequireHTTPSPublicURL(t *testing.T) {
	for _, publicURL := range []string{"http://prints.harbour-house.example", "https://"} {
		env := newTestEnv(t, nil)
		adminCookie, adminCSRF := env.adminLogin()
		resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", "Office laptop")
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("public URL %q: create status = %d, want 201 (body %s)", publicURL, resp.StatusCode, body)
		}
		token := extractAddressToken(t, body)
		env.svc.publicURL = publicURL
		for _, suffix := range []string{windowsScriptSuffix, appleProfileSuffix} {
			r := httptest.NewRequest(http.MethodGet, "/print/"+token+suffix, nil)
			w := httptest.NewRecorder()
			env.svc.handlePrintDownload(w, r)
			resp := w.Result()
			body := w.Body.Bytes()
			if resp.StatusCode != http.StatusInternalServerError {
				t.Errorf("public URL %q %s: status = %d, want 500 (body %s)", publicURL, suffix, resp.StatusCode, body)
			}
			if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
				t.Errorf("public URL %q %s: 500 Content-Type = %q, want text/plain", publicURL, suffix, got)
			}
			if got := resp.Header.Get("Cache-Control"); got != "no-store" {
				t.Errorf("public URL %q %s: 500 Cache-Control = %q, want no-store", publicURL, suffix, got)
			}
			if got := resp.Header.Get("Content-Disposition"); got != "" {
				t.Errorf("public URL %q %s: 500 Content-Disposition = %q, want empty", publicURL, suffix, got)
			}
			if bytes.Contains(body, []byte("<plist")) || bytes.Contains(body, []byte("com.apple.airprint")) ||
				bytes.Contains(body, []byte("Add-Printer")) {
				t.Errorf("public URL %q %s: 500 generated a file", publicURL, suffix)
			}
			if strings.Contains(string(body), token) {
				t.Errorf("public URL %q %s: 500 echoes the token", publicURL, suffix)
			}
		}
	}
}

func TestPrintDownloadsDeadTokens(t *testing.T) {
	dir := t.TempDir()
	env := newTestEnvInDir(t, dir, nil)
	adminCookie, adminCSRF := env.adminLogin()
	create := func(person, printer, name string) string {
		t.Helper()
		resp, body := env.createAddressNamed(adminCookie, adminCSRF, person, printer, "", name)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create %q status = %d, want 201 (body %s)", name, resp.StatusCode, body)
		}
		return extractAddressToken(t, body)
	}
	activeToken := create("member-001", "harbour-front", "Office laptop")
	withdrawnToken := create("member-001", "harbour-front", "Withdrawn laptop")
	rec := env.activeAddressNamed("member-001", "harbour-front", "monochrome", "Withdrawn laptop")
	if rec == nil {
		t.Fatal("withdrawn address was not stored")
	}
	resp, body := env.withdrawAddress(adminCookie, adminCSRF, "member-001", rec.ID)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw address status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	personGoneToken := create("member-002", "harbour-copy", "Gone person laptop")
	printerGoneToken := create("member-001", "harbour-copy", "Gone printer laptop")
	unknownToken := strings.Repeat("a", 32)

	pageResp, pageBody := env.do(http.MethodGet, "/print/"+unknownToken, "", nil, nil, "")
	if pageResp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /print/<unknown> status = %d, want 404", pageResp.StatusCode)
	}
	const want404 = "That printer address was not found.\n"
	if string(pageBody) != want404 {
		t.Fatalf("GET /print/<unknown> body = %q, want %q", pageBody, want404)
	}

	env2 := newTestEnvInDir(t, dir, func(cfg *Config) {
		cfg.People = []string{"member-001"}
		cfg.Printers = []protocol.Printer{
			{ID: "harbour-front", Name: "Front office", Paper: []string{"A4", "A3"}, Color: true, Duplex: true, PDFDirect: true},
		}
		cfg.PrintPCs = []PrintPCConfig{
			{ID: "harbour-front-pc", Printer: "harbour-front", TokenSHA256: protocol.HashToken(testPCFrontToken)},
		}
	})

	cases := []struct {
		name  string
		env   *testEnv
		token string
	}{
		{"unknown", env, unknownToken},
		{"withdrawn", env, withdrawnToken},
		{"person removed", env2, personGoneToken},
		{"printer removed", env2, printerGoneToken},
	}
	for _, tc := range cases {
		for _, suffix := range []string{windowsScriptSuffix, appleProfileSuffix} {
			resp, body := tc.env.do(http.MethodGet, "/print/"+tc.token+suffix, "", nil, nil, "")
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s %s: status = %d, want 404 (body %s)", tc.name, suffix, resp.StatusCode, body)
			}
			if got := resp.Header.Get("Cache-Control"); got != "no-store" {
				t.Errorf("%s %s: Cache-Control = %q, want no-store", tc.name, suffix, got)
			}
			if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
				t.Errorf("%s %s: Content-Type = %q, want text/plain", tc.name, suffix, got)
			}
			if got := resp.Header.Get("Content-Disposition"); got != "" {
				t.Errorf("%s %s: Content-Disposition = %q, want empty", tc.name, suffix, got)
			}
			if string(body) != string(pageBody) {
				t.Errorf("%s %s: 404 body = %q, want the GET /print/<token> 404 body %q", tc.name, suffix, body, pageBody)
			}
			if strings.Contains(string(body), tc.token) {
				t.Errorf("%s %s: 404 body echoes the token", tc.name, suffix)
			}
		}
	}
	// The active address still downloads in the reduced service.
	for _, suffix := range []string{windowsScriptSuffix, appleProfileSuffix} {
		resp, body := env2.do(http.MethodGet, "/print/"+activeToken+suffix, "", nil, nil, "")
		if resp.StatusCode != http.StatusOK {
			t.Errorf("active %s: status = %d, want 200 (body %s)", suffix, resp.StatusCode, body)
		}
	}
}

func TestPrintDownloadMethods(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	methods := []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodHead}
	for _, suffix := range []string{windowsScriptSuffix, appleProfileSuffix} {
		path := "/print/" + token + suffix
		for _, method := range methods {
			reqBody := ""
			contentType := ""
			if method == http.MethodPost {
				reqBody = "\x01\x01\x00\x0b"
				contentType = "application/ipp"
			}
			resp, body := env.do(method, path, "", nil, strings.NewReader(reqBody), contentType)
			if resp.StatusCode != http.StatusMethodNotAllowed {
				t.Errorf("%s %s status = %d, want 405 (body %s)", method, suffix, resp.StatusCode, body)
			}
			if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
				t.Errorf("%s %s Content-Type = %q, want text/plain", method, suffix, got)
			}
			if got := resp.Header.Get("Cache-Control"); got != "no-store" {
				t.Errorf("%s %s Cache-Control = %q, want no-store", method, suffix, got)
			}
			if got := resp.Header.Get("Content-Disposition"); got != "" {
				t.Errorf("%s %s Content-Disposition = %q, want empty", method, suffix, got)
			}
			if strings.Contains(string(body), token) {
				t.Errorf("%s %s body echoes the token", method, suffix)
			}
			if method != http.MethodHead {
				if string(body) != "That method is not allowed here.\n" {
					t.Errorf("%s %s body = %q, want the plain method message", method, suffix, body)
				}
				if bytes.HasPrefix(body, []byte{0x01, 0x01}) {
					t.Errorf("%s %s returned an IPP reply", method, suffix)
				}
			}
		}
	}
}

func snapshotDir(t *testing.T, root string) map[string][]byte {
	t.Helper()
	out := make(map[string][]byte)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = data
		return nil
	})
	if err != nil {
		t.Fatalf("walk data dir error = %v", err)
	}
	return out
}

func TestPrintDownloadsStoreNothingAndLogNothing(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	address := "https://prints.harbour-house.example/print/" + token

	// GET the page first so the address last-used time is already settled;
	// the downloads themselves must not create or change any file.
	resp, body = env.do(http.MethodGet, "/print/"+token, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /print/<token> status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	before := snapshotDir(t, env.dir)
	for _, suffix := range []string{windowsScriptSuffix, appleProfileSuffix} {
		resp, body := env.do(http.MethodGet, "/print/"+token+suffix, "", nil, nil, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200 (body %s)", suffix, resp.StatusCode, body)
		}
		if len(body) == 0 {
			t.Errorf("GET %s returned an empty body", suffix)
		}
	}
	after := snapshotDir(t, env.dir)
	if !reflect.DeepEqual(before, after) {
		t.Errorf("data dir changed after downloads: before %d files, after %d files", len(before), len(after))
		for name, data := range after {
			if old, ok := before[name]; !ok || !bytes.Equal(old, data) {
				t.Errorf("file %s was added or changed by a download", name)
			}
		}
	}
	for name, data := range after {
		if strings.Contains(name, "windows-script") || strings.Contains(name, "mobileconfig") {
			t.Errorf("data dir contains a downloaded file name: %s", name)
		}
		if bytes.Contains(data, []byte(token)) {
			t.Errorf("data file %s contains the token", name)
		}
		if bytes.Contains(data, []byte("Add-Printer -IppURL")) ||
			bytes.Contains(data, []byte("com.apple.airprint")) ||
			bytes.Contains(data, []byte("PayloadIdentifier")) {
			t.Errorf("data file %s contains downloaded file contents", name)
		}
	}
	logs := env.logs.String()
	if strings.Contains(logs, token) {
		t.Error("logs contain a personal printer address token")
	}
	if strings.Contains(logs, address) {
		t.Error("logs contain the personal printer address")
	}
	if strings.Contains(logs, "Add-Printer -IppURL") ||
		strings.Contains(logs, "com.apple.airprint") ||
		strings.Contains(logs, "PayloadIdentifier") ||
		strings.Contains(logs, windowsScriptFilename) ||
		strings.Contains(logs, appleProfileFilename) {
		t.Error("logs contain the downloaded file contents or name")
	}
}

func assertAddPrinterDownloadLinks(t *testing.T, page, address, token string) {
	t.Helper()
	for _, want := range []string{
		`href="` + address + windowsScriptSuffix + `" download>Download Windows script</a>`,
		`href="` + address + appleProfileSuffix + `" download>Download Apple profile (Mac, iPhone, iPad)</a>`,
		"These files contain your private personal printer address",
		"Treat it like a password",
		"do not share",
		"withdraw that address",
		"the file then stops working",
		"Copy address",
		`id="copy-address"`,
		"System Settings &gt; General &gt; Device Management: select the old profile and click Remove",
		"Settings &gt; General &gt; VPN &amp; Device Management: select the old profile and tap Remove Profile",
		"Install or remove configuration profiles on iPhone",
		"Profile Downloaded",
		sharedComputerWarningText,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("add-printer page is missing %q", want)
		}
	}
	if strings.Contains(page, "for your own account") {
		t.Error("add-printer page says the printer is added for your own account")
	}
	script := extractScript(t, []byte(page))
	if strings.Contains(script, token) {
		t.Error("inline copy script contains the token")
	}
}

func TestAddPrinterPageDownloadLinksAndWarning(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "color", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	address := "https://prints.harbour-house.example/print/" + token
	assertAddPrinterDownloadLinks(t, string(body), address, token)

	resp, body = env.do(http.MethodGet, "/print/"+token, "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /print/<token> status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	assertAddPrinterDownloadLinks(t, string(body), address, token)
}
