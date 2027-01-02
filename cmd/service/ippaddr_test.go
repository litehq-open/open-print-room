package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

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
		"Add-Printer -IppURL \"" + address + "\"",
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
		"Use AirPrint to print from your iPhone or iPad",
		"Front office",
		"Front office color",
		"Printer address",
		"Copy address",
		"withdraw",
		"replace",
	} {
		if !strings.Contains(guide, want) {
			t.Errorf("guide/add-printer.md is missing %q", want)
		}
	}
	for _, want := range []string{
		"Add-Printer -IppURL",
		"Microsoft IPP Class Driver",
		"System Settings &gt; Printers &amp; Scanners",
		"Add Printer",
		"IPP/AirPrint",
		"Use AirPrint to print from your iPhone or iPad",
		"Front office color",
		"Office laptop",
		"Copy address",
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
	} {
		if !strings.Contains(protocolDoc, want) {
			t.Errorf("guide/protocol.md is missing %q", want)
		}
	}
}
