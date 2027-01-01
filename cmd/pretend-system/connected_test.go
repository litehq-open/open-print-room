package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const (
	testToken  = "harbour-test-token"
	testSecret = "test-only-shared-secret"
)

// request sends one request and returns the response and body. It fails the
// test on a transport error.
func request(t *testing.T, client *http.Client, method, url, token, contentType string, body []byte) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, url, err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request %s %s failed: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body %s %s: %v", method, url, err)
	}
	return resp, data
}

func decodeError(t *testing.T, body []byte) protocol.Error {
	t.Helper()
	var e protocol.Error
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("error body is not JSON: %v (%s)", err, body)
	}
	return e
}

func newConnectedTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	c, err := newConnectedSystem(testSecret, testToken)
	if err != nil {
		t.Fatalf("newConnectedSystem() error = %v", err)
	}
	srv := httptest.NewServer(c.handler())
	t.Cleanup(srv.Close)
	return srv
}

func TestConnectedSystemNeedsSecretAndToken(t *testing.T) {
	if _, err := newConnectedSystem("", testToken); err == nil {
		t.Error("newConnectedSystem(empty secret) = nil error, want error")
	}
	if _, err := newConnectedSystem(testSecret, ""); err == nil {
		t.Error("newConnectedSystem(empty token) = nil error, want error")
	}
	if _, err := newConnectedSystem(testSecret, testToken); err != nil {
		t.Errorf("newConnectedSystem() error = %v", err)
	}
}

func TestConnectedAuth(t *testing.T) {
	srv := newConnectedTestServer(t)
	cases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/connected/v1/people"},
		{http.MethodGet, "/connected/v1/printers"},
		{http.MethodGet, "/connected/v1/page-counts?from=2027-01-01&to=2027-01-31"},
		{http.MethodPost, "/connected/v1/passes"},
	}
	for _, tc := range cases {
		resp, body := request(t, http.DefaultClient, tc.method, srv.URL+tc.path, "", "application/json", []byte("{}"))
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s without token status = %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
		if e := decodeError(t, body); e.Error.Code != protocol.CodeUnauthorized {
			t.Errorf("%s %s error code = %q, want unauthorized", tc.method, tc.path, e.Error.Code)
		}
		resp, _ = request(t, http.DefaultClient, tc.method, srv.URL+tc.path, "wrong-token", "application/json", []byte("{}"))
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s wrong token status = %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
	}
}

func TestConnectedPeople(t *testing.T) {
	srv := newConnectedTestServer(t)
	resp, body := request(t, http.DefaultClient, http.MethodGet, srv.URL+"/connected/v1/people", testToken, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	var people []protocol.Person
	if err := json.Unmarshal(body, &people); err != nil {
		t.Fatalf("people body is not JSON: %v", err)
	}
	want := []string{"member-001", "member-002", "member-003"}
	if len(people) != len(want) {
		t.Fatalf("got %d people, want %d", len(people), len(want))
	}
	for i, w := range want {
		if people[i].Person != w {
			t.Errorf("people[%d] = %q, want %q", i, people[i].Person, w)
		}
	}
	if strings.Contains(string(body), "@") {
		t.Errorf("people body contains an email-like value: %s", body)
	}
}

func TestConnectedPrinters(t *testing.T) {
	srv := newConnectedTestServer(t)
	resp, body := request(t, http.DefaultClient, http.MethodGet, srv.URL+"/connected/v1/printers", testToken, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	var printers []protocol.Printer
	if err := json.Unmarshal(body, &printers); err != nil {
		t.Fatalf("printers body is not JSON: %v", err)
	}
	if len(printers) != 3 {
		t.Fatalf("got %d printers, want 3", len(printers))
	}
	byID := make(map[string]protocol.Printer)
	for _, p := range printers {
		byID[p.ID] = p
	}
	front, ok := byID["harbour-front"]
	if !ok {
		t.Fatal("missing harbour-front")
	}
	if strings.Join(front.Paper, ",") != "A4,A3" || !front.Color || !front.Duplex || !front.PDFDirect {
		t.Errorf("harbour-front = %+v, want A4/A3 colour duplex pdf_direct", front)
	}
	copyRoom, ok := byID["harbour-copy"]
	if !ok {
		t.Fatal("missing harbour-copy")
	}
	if strings.Join(copyRoom.Paper, ",") != "A4" || copyRoom.Color || copyRoom.Duplex || !copyRoom.PDFDirect {
		t.Errorf("harbour-copy = %+v, want A4 mono simplex pdf_direct", copyRoom)
	}
	legacy, ok := byID["harbour-legacy"]
	if !ok {
		t.Fatal("missing harbour-legacy")
	}
	if legacy.PDFDirect {
		t.Errorf("harbour-legacy pdf_direct = true, want false")
	}
	if !strings.Contains(string(body), `"pdf_direct":true`) || !strings.Contains(string(body), `"pdf_direct":false`) {
		t.Errorf("printers body does not carry pdf_direct: %s", body)
	}
}

func TestConnectedPageCounts(t *testing.T) {
	srv := newConnectedTestServer(t)
	good := []string{
		"/connected/v1/page-counts?from=2027-01-01&to=2027-01-31",
		"/connected/v1/page-counts?from=2027-01-01&to=2027-01-01",
	}
	for _, path := range good {
		resp, body := request(t, http.DefaultClient, http.MethodGet, srv.URL+path, testToken, "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s status = %d, want 200 (body %s)", path, resp.StatusCode, body)
		}
		if strings.TrimSpace(string(body)) != "[]" {
			t.Errorf("GET %s body = %s, want []", path, body)
		}
	}
	bad := []string{
		"/connected/v1/page-counts",
		"/connected/v1/page-counts?from=2027-01-01",
		"/connected/v1/page-counts?to=2027-01-31",
		"/connected/v1/page-counts?from=2027-13-01&to=2027-01-31",
		"/connected/v1/page-counts?from=2027-01-01&to=not-a-date",
		"/connected/v1/page-counts?from=2027-1-1&to=2027-01-31",
		"/connected/v1/page-counts?from=2027-01-01&to=2027-1-31",
		"/connected/v1/page-counts?from=2027/01/01&to=2027-01-31",
		"/connected/v1/page-counts?from=2027-02-01&to=2027-01-01",
	}
	for _, path := range bad {
		resp, body := request(t, http.DefaultClient, http.MethodGet, srv.URL+path, testToken, "", nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400", path, resp.StatusCode)
		}
		if e := decodeError(t, body); e.Error.Code != protocol.CodeBadRequest {
			t.Errorf("GET %s error code = %q, want bad_request", path, e.Error.Code)
		}
	}
}

func TestConnectedPasses(t *testing.T) {
	c, err := newConnectedSystem(testSecret, testToken)
	if err != nil {
		t.Fatalf("newConnectedSystem() error = %v", err)
	}
	now := time.Unix(1800000000, 0)
	c.now = func() time.Time { return now }
	srv := httptest.NewServer(c.handler())
	defer srv.Close()

	reqBody := []byte(`{"person":"member-001","printers":["harbour-front"],"ttl_seconds":300}`)
	resp, body := request(t, http.DefaultClient, http.MethodPost, srv.URL+"/connected/v1/passes", testToken, "application/json", reqBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	var pr passResponse
	if err := json.Unmarshal(body, &pr); err != nil {
		t.Fatalf("pass body is not JSON: %v", err)
	}
	wantExp := now.Add(300 * time.Second).Unix()
	if pr.Exp != wantExp {
		t.Errorf("exp = %d, want %d", pr.Exp, wantExp)
	}
	payload, err := protocol.VerifyPass([]byte(testSecret), pr.Pass, now)
	if err != nil {
		t.Fatalf("VerifyPass() error = %v", err)
	}
	if payload.V != 1 || payload.Person != "member-001" || len(payload.Printers) != 1 ||
		payload.Printers[0] != "harbour-front" || payload.JTI == "" {
		t.Errorf("payload = %+v", payload)
	}
	if _, err := protocol.VerifyPass([]byte("wrong-secret"), pr.Pass, now); err == nil {
		t.Error("pass verified with the wrong secret")
	}
	if _, err := protocol.VerifyPass([]byte(testSecret), pr.Pass, now.Add(300*time.Second)); err == nil {
		t.Error("pass verified at exp")
	}

	// A second pass has a different single-use id.
	resp2, body2 := request(t, http.DefaultClient, http.MethodPost, srv.URL+"/connected/v1/passes", testToken, "application/json", reqBody)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second pass status = %d, want 200 (body %s)", resp2.StatusCode, body2)
	}
	var pr2 passResponse
	if err := json.Unmarshal(body2, &pr2); err != nil {
		t.Fatalf("second pass body is not JSON: %v", err)
	}
	if pr2.Pass == pr.Pass {
		t.Error("two passes have the same string")
	}
	payload2, err := protocol.VerifyPass([]byte(testSecret), pr2.Pass, now)
	if err != nil {
		t.Fatalf("VerifyPass(second) error = %v", err)
	}
	if payload2.JTI == payload.JTI {
		t.Error("two passes have the same jti")
	}

	// Default ttl is 300 seconds.
	resp3, body3 := request(t, http.DefaultClient, http.MethodPost, srv.URL+"/connected/v1/passes", testToken, "application/json",
		[]byte(`{"person":"member-002","printers":["harbour-front","harbour-copy"]}`))
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("default ttl pass status = %d, want 200 (body %s)", resp3.StatusCode, body3)
	}
	var pr3 passResponse
	if err := json.Unmarshal(body3, &pr3); err != nil {
		t.Fatalf("default ttl pass body is not JSON: %v", err)
	}
	if pr3.Exp != wantExp {
		t.Errorf("default ttl exp = %d, want %d", pr3.Exp, wantExp)
	}

	bad := []string{
		`{"person":"member-999","printers":["harbour-front"]}`,
		`{"person":"member-001","printers":[]}`,
		`{"person":"member-001","printers":["no-such-printer"]}`,
		`{"person":"member-001","printers":["harbour-front"],"ttl_seconds":-1}`,
		`{"person":"member-001","printers":["harbour-front"],"ttl_seconds":99999}`,
		`not json`,
	}
	for _, b := range bad {
		resp, body := request(t, http.DefaultClient, http.MethodPost, srv.URL+"/connected/v1/passes", testToken, "application/json", []byte(b))
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("POST passes %s status = %d, want 400 (body %s)", b, resp.StatusCode, body)
		}
		if e := decodeError(t, body); e.Error.Code != protocol.CodeBadRequest {
			t.Errorf("POST passes %s error code = %q, want bad_request", b, e.Error.Code)
		}
	}
}

func TestConnectedMethodNotAllowed(t *testing.T) {
	srv := newConnectedTestServer(t)
	cases := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/connected/v1/people"},
		{http.MethodPost, "/connected/v1/printers"},
		{http.MethodPost, "/connected/v1/page-counts?from=2027-01-01&to=2027-01-31"},
		{http.MethodGet, "/connected/v1/passes"},
	}
	for _, tc := range cases {
		resp, body := request(t, http.DefaultClient, tc.method, srv.URL+tc.path, testToken, "application/json", []byte("{}"))
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s %s status = %d, want 405", tc.method, tc.path, resp.StatusCode)
		}
		if e := decodeError(t, body); e.Error.Code != protocol.CodeMethodNotAllowed {
			t.Errorf("%s %s error code = %q, want method_not_allowed", tc.method, tc.path, e.Error.Code)
		}
	}
	resp, body := request(t, http.DefaultClient, http.MethodGet, srv.URL+"/connected/v1/nope", testToken, "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown path status = %d, want 404", resp.StatusCode)
	}
	if e := decodeError(t, body); e.Error.Code != protocol.CodeNotFound {
		t.Errorf("unknown path error code = %q, want not_found", e.Error.Code)
	}
}
