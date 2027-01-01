package main

import (
	"os"
	"path/filepath"
	"testing"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read testdata/%s: %v", name, err)
	}
	return data
}

func TestParseEvent307XML(t *testing.T) {
	eventXML := readFixture(t, "event307.xml")
	mismatchXML := readFixture(t, "event307-mismatch.xml")

	cases := []struct {
		name    string
		data    []byte
		docName string
		want    int
		wantOK  bool
	}{
		{"readable count", eventXML, "job-4f2a", 4, true},
		{"newest matching event wins", eventXML, "job-older", 99, true},
		{"event for another job", eventXML, "job-absent", 0, false},
		{"mismatch fixture", mismatchXML, "job-4f2a", 7, true},
		{"not xml", []byte("not xml"), "job-4f2a", 0, false},
		{"empty", nil, "job-4f2a", 0, false},
		{"empty document name", eventXML, "", 0, false},
		{"single event root", []byte(`<Event><System><EventID>307</EventID></System><EventData><Data Name="JobName">job-4f2a</Data><Data Name="Pages">3</Data></EventData></Event>`), "job-4f2a", 3, true},
		{"other event id", []byte(`<Events><Event><System><EventID>306</EventID></System><EventData><Data Name="JobName">job-4f2a</Data><Data Name="Pages">3</Data></EventData></Event></Events>`), "job-4f2a", 0, false},
		{"no page field", []byte(`<Events><Event><System><EventID>307</EventID></System><EventData><Data Name="JobName">job-4f2a</Data></EventData></Event></Events>`), "job-4f2a", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseEvent307XML(tc.data, tc.docName)
			if ok != tc.wantOK || (ok && got != tc.want) {
				t.Errorf("parseEvent307XML() = (%d, %v), want (%d, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
