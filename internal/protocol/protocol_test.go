package protocol

import (
	"bytes"
	"strings"
	"testing"
)

func TestOptionsValidate(t *testing.T) {
	valid := []Options{
		{Paper: "A4", Copies: 1},
		{Paper: "A3", Copies: 99, Color: true, Duplex: true},
		{Paper: "A4", Copies: 2, Color: true, Duplex: false},
	}
	for _, o := range valid {
		if err := o.Validate(); err != nil {
			t.Errorf("Validate(%+v) = %v, want nil", o, err)
		}
	}
	invalid := []Options{
		{Paper: "A5", Copies: 1},
		{Paper: "", Copies: 1},
		{Paper: "a4", Copies: 1},
		{Paper: "A4\r\n@PJL RESET", Copies: 1},
		{Paper: "A4", Copies: 0},
		{Paper: "A4", Copies: 100},
		{Paper: "A4", Copies: -1},
		{Paper: "A3", Copies: 1000},
		{Paper: "A4", Copies: 1, DuplexBinding: "short-edge"},
		{Paper: "A4", Copies: 1, Duplex: true, DuplexBinding: "invalid"},
	}
	for _, o := range invalid {
		if err := o.Validate(); err == nil {
			t.Errorf("Validate(%+v) = nil, want error", o)
		}
	}
}

func TestStateValid(t *testing.T) {
	valid := []State{
		StateQueued, StateOffered, StatePrinting, StatePrinted,
		StateFailed, StateUnknown, StateExpired,
	}
	for _, s := range valid {
		if !s.Valid() {
			t.Errorf("State(%q).Valid() = false, want true", s)
		}
	}
	for _, s := range []State{"", "done", "printing "} {
		if s.Valid() {
			t.Errorf("State(%q).Valid() = true, want false", s)
		}
	}
}

func TestBuildPJLHead(t *testing.T) {
	cases := []struct {
		name string
		opts Options
		want string
	}{
		{
			name: "colour duplex A4 copies 2",
			opts: Options{Paper: "A4", Copies: 2, Color: true, Duplex: true, DuplexBinding: "short-edge"},
			want: "@PJL JOB\r\n" +
				"@PJL SET QTY=2\r\n" +
				"@PJL SET DUPLEX=ON\r\n" +
				"@PJL SET BINDING=SHORTEDGE\r\n" +
				"@PJL SET RENDERMODE=COLOR\r\n" +
				"@PJL SET PAPER=A4\r\n" +
				"@PJL ENTER LANGUAGE=PDF\r\n",
		},
		{
			name: "grayscale simplex A3 copies 1",
			opts: Options{Paper: "A3", Copies: 1, Color: false, Duplex: false},
			want: "@PJL JOB\r\n" +
				"@PJL SET QTY=1\r\n" +
				"@PJL SET DUPLEX=OFF\r\n" +
				"@PJL SET BINDING=LONGEDGE\r\n" +
				"@PJL SET RENDERMODE=GRAYSCALE\r\n" +
				"@PJL SET PAPER=A3\r\n" +
				"@PJL ENTER LANGUAGE=PDF\r\n",
		},
		{
			name: "grayscale duplex A4 copies 99",
			opts: Options{Paper: "A4", Copies: 99, Color: false, Duplex: true},
			want: "@PJL JOB\r\n" +
				"@PJL SET QTY=99\r\n" +
				"@PJL SET DUPLEX=ON\r\n" +
				"@PJL SET BINDING=LONGEDGE\r\n" +
				"@PJL SET RENDERMODE=GRAYSCALE\r\n" +
				"@PJL SET PAPER=A4\r\n" +
				"@PJL ENTER LANGUAGE=PDF\r\n",
		},
		{
			name: "colour simplex A3 copies 7",
			opts: Options{Paper: "A3", Copies: 7, Color: true, Duplex: false},
			want: "@PJL JOB\r\n" +
				"@PJL SET QTY=7\r\n" +
				"@PJL SET DUPLEX=OFF\r\n" +
				"@PJL SET BINDING=LONGEDGE\r\n" +
				"@PJL SET RENDERMODE=COLOR\r\n" +
				"@PJL SET PAPER=A3\r\n" +
				"@PJL ENTER LANGUAGE=PDF\r\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BuildPJLHead(tc.opts)
			if err != nil {
				t.Fatalf("BuildPJLHead() error = %v", err)
			}
			if string(got) != tc.want {
				t.Errorf("BuildPJLHead() = %q, want %q", got, tc.want)
			}
			if !bytes.HasPrefix(got, []byte("@PJL JOB\r\n")) {
				t.Errorf("PJL head does not start with @PJL JOB CRLF: %q", got)
			}
		})
	}
}

func TestBuildPJLHeadRejectsInvalid(t *testing.T) {
	bad := []Options{
		{Paper: "A4\n@PJL RESET", Copies: 1},
		{Paper: "A4\r", Copies: 1},
		{Paper: "A4\r\n@PJL SET QTY=999", Copies: 1},
		{Paper: "Letter", Copies: 1},
		{Paper: "", Copies: 1},
		{Paper: "A4", Copies: 0},
		{Paper: "A4", Copies: 100},
	}
	for _, o := range bad {
		got, err := BuildPJLHead(o)
		if err == nil {
			t.Errorf("BuildPJLHead(%+v) = %q, nil; want error", o, got)
		}
		if got != nil {
			t.Errorf("BuildPJLHead(%+v) returned bytes on error: %q", o, got)
		}
	}
}

func TestBuildPJLHeadNoInjectedLineBreaks(t *testing.T) {
	// A value carrying CR or LF is refused before any bytes are built.
	opts := Options{Paper: "A4\r\n@PJL SET QTY=999", Copies: 1}
	if got, err := BuildPJLHead(opts); err == nil {
		t.Fatalf("BuildPJLHead accepted a paper value with a line break: %q", got)
	}
	head, err := BuildPJLHead(Options{Paper: "A4", Copies: 1, Color: true, Duplex: true})
	if err != nil {
		t.Fatalf("BuildPJLHead() error = %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(head), "\r\n"), "\r\n")
	if len(lines) != 7 {
		t.Fatalf("PJL head has %d lines, want 7: %q", len(lines), head)
	}
	for _, line := range lines {
		if strings.ContainsAny(line, "\r\n") {
			t.Errorf("line contains a line break: %q", line)
		}
	}
}
