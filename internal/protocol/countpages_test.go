package protocol

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func zlibBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatalf("zlib write error = %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zlib close error = %v", err)
	}
	return buf.Bytes()
}

// buildClassicPDF builds a classic-xref PDF with the given number of pages.
// The content stream is Flate-compressed when compressContent is true.
// When encrypt is true the trailer carries an /Encrypt reference.
func buildClassicPDF(t *testing.T, pages int, compressContent, encrypt bool) []byte {
	t.Helper()
	if pages < 1 {
		t.Fatal("pages must be positive")
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n%\xE2\xE3\xCF\xD3\n")
	offsets := make(map[int]int)
	writeObj := func(num int, body []byte) {
		offsets[num] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n", num)
		buf.Write(body)
		buf.WriteString("\nendobj\n")
	}
	contentNum := pages + 3
	kids := make([]string, 0, pages)
	for i := 0; i < pages; i++ {
		kids = append(kids, fmt.Sprintf("%d 0 R", i+3))
	}
	writeObj(1, []byte("<< /Type /Catalog /Pages 2 0 R >>"))
	writeObj(2, []byte(fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), pages)))
	for i := 0; i < pages; i++ {
		writeObj(i+3, []byte(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Contents %d 0 R >>", contentNum)))
	}
	content := []byte("BT /F1 12 Tf 72 720 Td (page) Tj ET")
	dict := fmt.Sprintf("<< /Length %d >>", len(content))
	if compressContent {
		content = zlibBytes(t, content)
		dict = fmt.Sprintf("<< /Length %d /Filter /FlateDecode >>", len(content))
	}
	body := append([]byte(dict+"\nstream\n"), content...)
	body = append(body, []byte("\nendstream")...)
	writeObj(contentNum, body)

	xrefOff := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", pages+4)
	buf.WriteString("0000000000 65535 f \n")
	for num := 1; num <= pages+3; num++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[num])
	}
	if encrypt {
		fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R /Encrypt 99 0 R >>\n", pages+4)
	} else {
		fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\n", pages+4)
	}
	fmt.Fprintf(&buf, "startxref\n%d\n", xrefOff)
	buf.WriteString("%%EOF\n")
	return buf.Bytes()
}

// buildXrefStreamPDF builds a PDF 1.5 file: the catalog, page tree and page
// objects live in a Flate-compressed object stream, and the xref is an xref
// stream. When predictor is true the xref stream uses PNG Up predictor 12.
func buildXrefStreamPDF(t *testing.T, pages int, predictor, encrypt bool) []byte {
	t.Helper()
	if pages < 1 {
		t.Fatal("pages must be positive")
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n%\xE2\xE3\xCF\xD3\n")
	contentNum := pages + 3
	objStmNum := pages + 4
	xrefNum := pages + 5

	kids := make([]string, 0, pages)
	for i := 0; i < pages; i++ {
		kids = append(kids, fmt.Sprintf("%d 0 R", i+3))
	}
	type objDef struct {
		num  int
		body string
	}
	objs := []objDef{
		{1, "<< /Type /Catalog /Pages 2 0 R >>"},
		{2, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), pages)},
	}
	for i := 0; i < pages; i++ {
		objs = append(objs, objDef{i + 3, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Contents %d 0 R >>", contentNum)})
	}
	var header bytes.Buffer
	var bodies bytes.Buffer
	for i, o := range objs {
		if i > 0 {
			header.WriteByte(' ')
		}
		fmt.Fprintf(&header, "%d %d", o.num, bodies.Len())
		bodies.WriteString(o.body)
		bodies.WriteByte('\n')
	}
	first := header.Len() + 1
	var rawObjStm bytes.Buffer
	rawObjStm.Write(header.Bytes())
	rawObjStm.WriteByte(' ')
	rawObjStm.Write(bodies.Bytes())
	objStmData := zlibBytes(t, rawObjStm.Bytes())

	writeObj := func(num int, body []byte) int {
		off := buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n", num)
		buf.Write(body)
		buf.WriteString("\nendobj\n")
		return off
	}

	content := zlibBytes(t, []byte("BT /F1 12 Tf 72 720 Td (page) Tj ET"))
	contentBody := append([]byte(fmt.Sprintf("<< /Length %d /Filter /FlateDecode >>\nstream\n", len(content))), content...)
	contentBody = append(contentBody, []byte("\nendstream")...)
	contentOff := writeObj(contentNum, contentBody)

	stmBody := append([]byte(fmt.Sprintf("<< /Type /ObjStm /N %d /First %d /Length %d /Filter /FlateDecode >>\nstream\n", len(objs), first, len(objStmData))), objStmData...)
	stmBody = append(stmBody, []byte("\nendstream")...)
	objStmOff := writeObj(objStmNum, stmBody)

	xrefOff := buf.Len()
	total := xrefNum + 1
	const rowLen = 7 // W [1 4 2]
	rows := make([]byte, 0, total*rowLen)
	appendRow := func(typ byte, f2, f3 uint32) {
		rows = append(rows, typ,
			byte(f2>>24), byte(f2>>16), byte(f2>>8), byte(f2),
			byte(f3>>8), byte(f3))
	}
	appendRow(0, 0, 65535)
	for i := range objs {
		appendRow(2, uint32(objStmNum), uint32(i))
	}
	appendRow(1, uint32(contentOff), 0)
	appendRow(1, uint32(objStmOff), 0)
	appendRow(1, uint32(xrefOff), 0)
	if len(rows) != total*rowLen {
		t.Fatalf("xref rows length = %d, want %d", len(rows), total*rowLen)
	}

	var streamData []byte
	if predictor {
		encoded := make([]byte, 0, total*(rowLen+1))
		prev := make([]byte, rowLen)
		for i := 0; i < total; i++ {
			row := rows[i*rowLen : (i+1)*rowLen]
			encoded = append(encoded, 2) // PNG Up
			for j := 0; j < rowLen; j++ {
				encoded = append(encoded, row[j]-prev[j])
			}
			copy(prev, row)
		}
		streamData = encoded
	} else {
		streamData = rows
	}
	xdata := zlibBytes(t, streamData)

	dict := fmt.Sprintf("<< /Type /XRef /Size %d /W [1 4 2] /Root 1 0 R /Length %d /Filter /FlateDecode", total, len(xdata))
	if predictor {
		dict += " /DecodeParms << /Predictor 12 /Columns 7 >>"
	}
	if encrypt {
		dict += " /Encrypt 99 0 R"
	}
	dict += " >>"
	xrefBody := append([]byte(dict+"\nstream\n"), xdata...)
	xrefBody = append(xrefBody, []byte("\nendstream")...)
	writeObj(xrefNum, xrefBody)

	fmt.Fprintf(&buf, "startxref\n%d\n", xrefOff)
	buf.WriteString("%%EOF\n")
	return buf.Bytes()
}

func TestCountPagesClassicXref(t *testing.T) {
	for _, pages := range []int{1, 2, 13} {
		for _, compress := range []bool{false, true} {
			name := fmt.Sprintf("pages=%d/compressed=%v", pages, compress)
			t.Run(name, func(t *testing.T) {
				pdf := buildClassicPDF(t, pages, compress, false)
				got, err := CountPages(pdf)
				if err != nil {
					t.Fatalf("CountPages() error = %v", err)
				}
				if got != pages {
					t.Errorf("CountPages() = %d, want %d", got, pages)
				}
			})
		}
	}
}

func TestCountPagesXrefStreamAndObjectStreams(t *testing.T) {
	for _, pages := range []int{1, 2, 13} {
		for _, predictor := range []bool{false, true} {
			name := fmt.Sprintf("pages=%d/predictor=%v", pages, predictor)
			t.Run(name, func(t *testing.T) {
				pdf := buildXrefStreamPDF(t, pages, predictor, false)
				got, err := CountPages(pdf)
				if err != nil {
					t.Fatalf("CountPages() error = %v", err)
				}
				if got != pages {
					t.Errorf("CountPages() = %d, want %d", got, pages)
				}
			})
		}
	}
}

func TestCountPagesLocked(t *testing.T) {
	cases := map[string][]byte{
		"classic xref":    buildClassicPDF(t, 2, false, true),
		"xref stream":     buildXrefStreamPDF(t, 2, true, true),
		"compressed form": buildClassicPDF(t, 2, true, true),
	}
	for name, pdf := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := CountPages(pdf)
			if !errors.Is(err, ErrLocked) {
				t.Errorf("CountPages() = (%d, %v), want ErrLocked", got, err)
			}
		})
	}
}

func TestCountPagesUnreadable(t *testing.T) {
	good := buildClassicPDF(t, 1, false, false)
	cases := map[string][]byte{
		"empty":             nil,
		"garbage":           []byte("this is not a PDF at all"),
		"header only":       []byte("%PDF-1.7\n"),
		"truncated":         good[:len(good)/2],
		"wrong xref offset": bytes.Replace(good, []byte("startxref\n"), []byte("startxref\n0\n%"), 1),
		"bad startxref":     bytes.Replace(good, []byte("startxref\n"), []byte("startxref\n999999\n%"), 1),
		"no page tree":      bytes.Replace(good, []byte("/Pages 2 0 R"), []byte("/Pages 9 0 R"), 1),
	}
	for name, pdf := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := CountPages(pdf)
			if !errors.Is(err, ErrUnreadable) {
				t.Errorf("CountPages() = (%d, %v), want ErrUnreadable", got, err)
			}
		})
	}
}

func TestCountPagesUsesPagesNotDeclaredCount(t *testing.T) {
	// The page tree really has 2 pages; the declared /Count is wrong.
	pdf := buildClassicPDF(t, 2, false, false)
	pdf = bytes.Replace(pdf, []byte("/Count 2"), []byte("/Count 5"), 1)
	if !bytes.Contains(pdf, []byte("/Count 5")) {
		t.Fatal("fixture replacement failed")
	}
	got, err := CountPages(pdf)
	if err != nil {
		t.Fatalf("CountPages() error = %v", err)
	}
	if got != 2 {
		t.Errorf("CountPages() = %d, want 2 (the actual pages, not the declared count)", got)
	}
}
