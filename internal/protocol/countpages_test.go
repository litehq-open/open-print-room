package protocol

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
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

// buildHybridXrefPDF builds a PDF 1.5 hybrid-reference file: the classic
// xref table lists the compressed catalog, page tree and page objects as free
// entries, and the /XRefStm xref stream points them at an object stream.
func buildHybridXrefPDF(t *testing.T, pages int) []byte {
	t.Helper()
	if pages < 1 {
		t.Fatal("pages must be positive")
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n%\xE2\xE3\xCF\xD3\n")
	objStmNum := pages + 3
	xrefNum := pages + 4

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
		objs = append(objs, objDef{i + 3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] >>"})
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
	stmBody := append([]byte(fmt.Sprintf("<< /Type /ObjStm /N %d /First %d /Length %d /Filter /FlateDecode >>\nstream\n", len(objs), first, len(objStmData))), objStmData...)
	stmBody = append(stmBody, []byte("\nendstream")...)
	objStmOff := writeObj(objStmNum, stmBody)

	xrefOff := buf.Len()
	total := xrefNum + 1
	const rowLen = 7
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
	appendRow(1, uint32(objStmOff), 0)
	appendRow(1, uint32(xrefOff), 0)
	dict := fmt.Sprintf("<< /Type /XRef /Size %d /W [1 4 2] /Root 1 0 R /Length %d >>", total, len(rows))
	xrefBody := append([]byte(dict+"\nstream\n"), rows...)
	xrefBody = append(xrefBody, []byte("\nendstream")...)
	if off := writeObj(xrefNum, xrefBody); off != xrefOff {
		t.Fatalf("xref stream offset = %d, want %d", off, xrefOff)
	}

	classicOff := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", total)
	buf.WriteString("0000000000 65535 f \n")
	for range objs {
		buf.WriteString("0000000000 65535 f \n") // compressed object marked free in classic table
	}
	fmt.Fprintf(&buf, "%010d 00000 n \n", objStmOff)
	fmt.Fprintf(&buf, "%010d 00000 n \n", xrefOff)
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R /XRefStm %d >>\n", total, xrefOff)
	fmt.Fprintf(&buf, "startxref\n%d\n", classicOff)
	buf.WriteString("%%EOF\n")
	return buf.Bytes()
}

// buildHostileObjStmPDF builds a tiny PDF whose /Root is a compressed object
// in an object stream claiming /N 16777216 with no header or data.
func buildHostileObjStmPDF(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n%\xE2\xE3\xCF\xD3\n")
	objStmOff := buf.Len()
	buf.WriteString("2 0 obj\n<< /Type /ObjStm /N 16777216 /First 0 /Length 0 >>\nstream\n\nendstream\nendobj\n")
	xrefOff := buf.Len()
	rows := []byte{
		0, 0, 0, 0, 0, 255, 255, // object 0: free
		2, 0, 0, 0, 2, 0, 0, // object 1: in object stream 2, index 0
		1, byte(objStmOff >> 24), byte(objStmOff >> 16), byte(objStmOff >> 8), byte(objStmOff), 0, 0, // object 2: at offset
	}
	dict := fmt.Sprintf("<< /Type /XRef /Size 3 /W [1 4 2] /Root 1 0 R /Length %d >>", len(rows))
	xrefBody := append([]byte(dict+"\nstream\n"), rows...)
	xrefBody = append(xrefBody, []byte("\nendstream")...)
	buf.WriteString("3 0 obj\n")
	buf.Write(xrefBody)
	buf.WriteString("\nendobj\n")
	fmt.Fprintf(&buf, "startxref\n%d\n", xrefOff)
	buf.WriteString("%%EOF\n")
	return buf.Bytes()
}

// buildIndirectDecodeParmsPDF builds a PDF 1.5 file whose object stream uses
// an indirect /DecodeParms object holding a PNG Up predictor.
func buildIndirectDecodeParmsPDF(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n%\xE2\xE3\xCF\xD3\n")
	const (
		objStmNum = 4
		xrefNum   = 5
		paramsNum = 6
	)
	type objDef struct {
		num  int
		body string
	}
	objs := []objDef{
		{1, "<< /Type /Catalog /Pages 2 0 R >>"},
		{2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"},
		{3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] >>"},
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
	var raw bytes.Buffer
	raw.Write(header.Bytes())
	raw.WriteByte(' ')
	raw.Write(bodies.Bytes())
	rawData := raw.Bytes()
	columns := len(rawData)
	encoded := make([]byte, 0, len(rawData)+1)
	encoded = append(encoded, 2) // PNG Up, previous row is all zeros
	encoded = append(encoded, rawData...)
	compressed := zlibBytes(t, encoded)

	writeObj := func(num int, body []byte) int {
		off := buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n", num)
		buf.Write(body)
		buf.WriteString("\nendobj\n")
		return off
	}
	stmDict := fmt.Sprintf("<< /Type /ObjStm /N %d /First %d /Length %d /Filter /FlateDecode /DecodeParms %d 0 R >>", len(objs), first, len(compressed), paramsNum)
	stmBody := append([]byte(stmDict+"\nstream\n"), compressed...)
	stmBody = append(stmBody, []byte("\nendstream")...)
	objStmOff := writeObj(objStmNum, stmBody)
	paramsOff := writeObj(paramsNum, []byte(fmt.Sprintf("<< /Predictor 12 /Columns %d >>", columns)))

	xrefOff := buf.Len()
	total := paramsNum + 1
	const rowLen = 7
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
	appendRow(1, uint32(objStmOff), 0)
	appendRow(1, uint32(xrefOff), 0)
	appendRow(1, uint32(paramsOff), 0)
	dict := fmt.Sprintf("<< /Type /XRef /Size %d /W [1 4 2] /Root 1 0 R /Length %d >>", total, len(rows))
	xrefBody := append([]byte(dict+"\nstream\n"), rows...)
	xrefBody = append(xrefBody, []byte("\nendstream")...)
	if off := writeObj(xrefNum, xrefBody); off != xrefOff {
		t.Fatalf("xref stream offset = %d, want %d", off, xrefOff)
	}
	fmt.Fprintf(&buf, "startxref\n%d\n", xrefOff)
	buf.WriteString("%%EOF\n")
	return buf.Bytes()
}

// buildIndirectFilterPDF builds a PDF 1.5 file whose object stream names its
// /FlateDecode filter indirectly: /Filter 6 0 R, or /Filter [6 0 R] when
// array is true.
func buildIndirectFilterPDF(t *testing.T, array bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n%\xE2\xE3\xCF\xD3\n")
	const (
		objStmNum = 4
		xrefNum   = 5
		filterNum = 6
	)
	type objDef struct {
		num  int
		body string
	}
	objs := []objDef{
		{1, "<< /Type /Catalog /Pages 2 0 R >>"},
		{2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"},
		{3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] >>"},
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
	var raw bytes.Buffer
	raw.Write(header.Bytes())
	raw.WriteByte(' ')
	raw.Write(bodies.Bytes())
	compressed := zlibBytes(t, raw.Bytes())

	writeObj := func(num int, body []byte) int {
		off := buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n", num)
		buf.Write(body)
		buf.WriteString("\nendobj\n")
		return off
	}
	filterRef := fmt.Sprintf("%d 0 R", filterNum)
	if array {
		filterRef = "[" + filterRef + "]"
	}
	stmDict := fmt.Sprintf("<< /Type /ObjStm /N %d /First %d /Length %d /Filter %s >>", len(objs), first, len(compressed), filterRef)
	stmBody := append([]byte(stmDict+"\nstream\n"), compressed...)
	stmBody = append(stmBody, []byte("\nendstream")...)
	objStmOff := writeObj(objStmNum, stmBody)
	filterOff := writeObj(filterNum, []byte("/FlateDecode"))

	xrefOff := buf.Len()
	total := filterNum + 1
	const rowLen = 7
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
	appendRow(1, uint32(objStmOff), 0)
	appendRow(1, uint32(xrefOff), 0)
	appendRow(1, uint32(filterOff), 0)
	dict := fmt.Sprintf("<< /Type /XRef /Size %d /W [1 4 2] /Root 1 0 R /Length %d >>", total, len(rows))
	xrefBody := append([]byte(dict+"\nstream\n"), rows...)
	xrefBody = append(xrefBody, []byte("\nendstream")...)
	if off := writeObj(xrefNum, xrefBody); off != xrefOff {
		t.Fatalf("xref stream offset = %d, want %d", off, xrefOff)
	}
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

func TestCountPagesHybridXrefStream(t *testing.T) {
	for _, pages := range []int{1, 2, 13} {
		t.Run(fmt.Sprintf("pages=%d", pages), func(t *testing.T) {
			pdf := buildHybridXrefPDF(t, pages)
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

func TestCountPagesHostileObjectStreamCount(t *testing.T) {
	pdf := buildHostileObjStmPDF(t)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := CountPages(pdf)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrUnreadable) {
		t.Errorf("CountPages() = (%d, %v), want ErrUnreadable", got, err)
	}
	const maxAlloc = 32 << 20
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > maxAlloc {
		t.Errorf("CountPages() allocated %d bytes for the hostile PDF, want at most %d", allocated, maxAlloc)
	}
}

func TestCountPagesIndirectFilter(t *testing.T) {
	for _, array := range []bool{false, true} {
		t.Run(fmt.Sprintf("array=%v", array), func(t *testing.T) {
			pdf := buildIndirectFilterPDF(t, array)
			got, err := CountPages(pdf)
			if err != nil {
				t.Fatalf("CountPages() error = %v", err)
			}
			if got != 1 {
				t.Errorf("CountPages() = %d, want 1", got)
			}
		})
	}
}

func TestCountPagesIndirectDecodeParms(t *testing.T) {
	pdf := buildIndirectDecodeParmsPDF(t)
	got, err := CountPages(pdf)
	if err != nil {
		t.Fatalf("CountPages() error = %v", err)
	}
	if got != 1 {
		t.Errorf("CountPages() = %d, want 1", got)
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

// buildCyclicPageTreePDF builds a classic PDF whose page tree includes itself
// as a kid, with the same byte length as the normal two-page tree so all xref
// offsets stay valid.
func buildCyclicPageTreePDF(t *testing.T) []byte {
	t.Helper()
	pdf := buildClassicPDF(t, 2, false, false)
	out := bytes.Replace(pdf, []byte("/Kids [3 0 R 4 0 R]"), []byte("/Kids [3 0 R 2 0 R]"), 1)
	if bytes.Equal(out, pdf) {
		t.Fatal("fixture replacement failed")
	}
	return out
}

func TestCountPagesCyclicPageTree(t *testing.T) {
	pdf := buildCyclicPageTreePDF(t)
	got, err := CountPages(pdf)
	if !errors.Is(err, ErrUnreadable) {
		t.Errorf("CountPages() = (%d, %v), want ErrUnreadable", got, err)
	}
}

// buildHugeCountPDF builds a tiny PDF whose page tree declares a huge /Count
// and has no kids.
func buildHugeCountPDF(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make(map[int]int)
	writeObj := func(num int, body string) {
		offsets[num] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
	}
	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	writeObj(2, "<< /Type /Pages /Kids [] /Count 16777216 >>")
	xrefOff := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 3\n")
	buf.WriteString("0000000000 65535 f \n")
	fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[1])
	fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[2])
	fmt.Fprintf(&buf, "trailer\n<< /Size 3 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xrefOff)
	return buf.Bytes()
}

func TestCountPagesHugeDeclaredCount(t *testing.T) {
	pdf := buildHugeCountPDF(t)
	got, err := CountPages(pdf)
	if !errors.Is(err, ErrUnreadable) {
		t.Errorf("CountPages() = (%d, %v), want ErrUnreadable", got, err)
	}
}

// buildIndirectLengthPDF builds a PDF 1.5 file whose uncompressed object
// stream has an indirect /Length and whose raw body contains the bytes
// "endstream" inside a string. The stream only parses correctly when the
// indirect /Length is resolved instead of scanning for "endstream".
func buildIndirectLengthPDF(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n%\xE2\xE3\xCF\xD3\n")
	const (
		objStmNum = 4
		xrefNum   = 5
		lengthNum = 6
	)
	type objDef struct {
		num  int
		body string
	}
	objs := []objDef{
		{1, "<< /Type /Catalog /Pages 2 0 R /Note (endstream) >>"},
		{2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"},
		{3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] >>"},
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
	var raw bytes.Buffer
	raw.Write(header.Bytes())
	raw.WriteByte(' ')
	raw.Write(bodies.Bytes())
	rawData := raw.Bytes()
	if !bytes.Contains(rawData, []byte("endstream")) {
		t.Fatal("fixture object stream has no endstream marker inside it")
	}

	writeObj := func(num int, body []byte) int {
		off := buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n", num)
		buf.Write(body)
		buf.WriteString("\nendobj\n")
		return off
	}
	stmDict := fmt.Sprintf("<< /Type /ObjStm /N %d /First %d /Length %d 0 R >>", len(objs), first, lengthNum)
	stmBody := append([]byte(stmDict+"\nstream\n"), rawData...)
	stmBody = append(stmBody, []byte("\nendstream")...)
	objStmOff := writeObj(objStmNum, stmBody)
	lengthOff := writeObj(lengthNum, []byte(fmt.Sprintf("%d", len(rawData))))

	xrefOff := buf.Len()
	total := lengthNum + 1
	const rowLen = 7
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
	appendRow(1, uint32(objStmOff), 0)
	appendRow(1, uint32(xrefOff), 0)
	appendRow(1, uint32(lengthOff), 0)
	dict := fmt.Sprintf("<< /Type /XRef /Size %d /W [1 4 2] /Root 1 0 R /Length %d >>", total, len(rows))
	xrefBody := append([]byte(dict+"\nstream\n"), rows...)
	xrefBody = append(xrefBody, []byte("\nendstream")...)
	if off := writeObj(xrefNum, xrefBody); off != xrefOff {
		t.Fatalf("xref stream offset = %d, want %d", off, xrefOff)
	}
	fmt.Fprintf(&buf, "startxref\n%d\n", xrefOff)
	buf.WriteString("%%EOF\n")
	return buf.Bytes()
}

func TestCountPagesIndirectLength(t *testing.T) {
	pdf := buildIndirectLengthPDF(t)
	got, err := CountPages(pdf)
	if err != nil {
		t.Fatalf("CountPages() error = %v", err)
	}
	if got != 1 {
		t.Errorf("CountPages() = %d, want 1", got)
	}
}

// buildHostileXrefStreamPDF builds a small PDF whose xref stream declares
// /Size 16777216 with /W [1 0 0]; the zlib data is about 16 KiB compressed
// and inflates to 16 MiB of 0x01 rows.
func buildHostileXrefStreamPDF(t *testing.T) []byte {
	t.Helper()
	rows := bytes.Repeat([]byte{1}, 16777216)
	xdata := zlibBytes(t, rows)
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n%\xE2\xE3\xCF\xD3\n")
	xrefOff := buf.Len()
	dict := fmt.Sprintf("<< /Type /XRef /Size 16777216 /W [1 0 0] /Length %d /Filter /FlateDecode >>", len(xdata))
	buf.WriteString("1 0 obj\n")
	buf.WriteString(dict)
	buf.WriteString("\nstream\n")
	buf.Write(xdata)
	buf.WriteString("\nendstream\nendobj\n")
	fmt.Fprintf(&buf, "startxref\n%d\n", xrefOff)
	buf.WriteString("%%EOF\n")
	return buf.Bytes()
}

func TestCountPagesHostileXrefStream(t *testing.T) {
	pdf := buildHostileXrefStreamPDF(t)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	got, err := CountPages(pdf)
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrUnreadable) {
		t.Errorf("CountPages() = (%d, %v), want ErrUnreadable", got, err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("CountPages() took %v, want at most 5s", elapsed)
	}
	const maxAlloc = 64 << 20
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > maxAlloc {
		t.Errorf("CountPages() allocated %d bytes for the hostile xref stream, want at most %d", allocated, maxAlloc)
	}
}

// buildFallbackLengthPDF takes the two-page xref-stream PDF and damages the
// xref stream's /Length (zero, or removed) without changing the file length,
// so the parser has to fall back to scanning for "endstream".
func buildFallbackLengthPDF(t *testing.T, missing bool) []byte {
	t.Helper()
	pdf := buildXrefStreamPDF(t, 2, false, false)
	const key = "/Length "
	idx := bytes.LastIndex(pdf, []byte(key))
	if idx < 0 {
		t.Fatal("fixture has no /Length")
	}
	start := idx + len(key)
	end := start
	for end < len(pdf) && pdf[end] >= '0' && pdf[end] <= '9' {
		end++
	}
	if end == start {
		t.Fatal("fixture /Length has no digits")
	}
	repl := bytes.Repeat([]byte("0"), end-start)
	if missing {
		// Blank the key and its value so the dictionary has no /Length.
		start = idx
		repl = bytes.Repeat([]byte(" "), end-start)
	}
	out := make([]byte, 0, len(pdf))
	out = append(out, pdf[:start]...)
	out = append(out, repl...)
	out = append(out, pdf[end:]...)
	if len(out) != len(pdf) {
		t.Fatalf("fixture length = %d, want %d", len(out), len(pdf))
	}
	return out
}

func TestCountPagesStreamLengthFallback(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "wrong length"
		if missing {
			name = "missing length"
		}
		t.Run(name, func(t *testing.T) {
			pdf := buildFallbackLengthPDF(t, missing)
			got, err := CountPages(pdf)
			if err != nil {
				t.Fatalf("CountPages() error = %v", err)
			}
			if got != 2 {
				t.Errorf("CountPages() = %d, want 2", got)
			}
		})
	}
}

// buildHostilePredictorPDF builds a small PDF whose xref stream inflates to
// nothing and whose /DecodeParms asks for a 16M-column predictor row.
func buildHostilePredictorPDF(t *testing.T) []byte {
	t.Helper()
	xdata := zlibBytes(t, nil)
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n")
	xrefOff := buf.Len()
	dict := fmt.Sprintf("<< /Type /XRef /Size 2 /W [1 4 2] /Root 1 0 R /Length %d /Filter /FlateDecode /DecodeParms << /Predictor 12 /Colors 8 /BitsPerComponent 8 /Columns 16777216 >> >>", len(xdata))
	buf.WriteString("1 0 obj\n")
	buf.WriteString(dict)
	buf.WriteString("\nstream\n")
	buf.Write(xdata)
	buf.WriteString("\nendstream\nendobj\n")
	fmt.Fprintf(&buf, "startxref\n%d\n", xrefOff)
	buf.WriteString("%%EOF\n")
	return buf.Bytes()
}

func TestCountPagesHostilePredictorColumns(t *testing.T) {
	pdf := buildHostilePredictorPDF(t)
	if len(pdf) >= 1024 {
		t.Fatalf("fixture is %d bytes, want a small PDF", len(pdf))
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := CountPages(pdf)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrUnreadable) {
		t.Errorf("CountPages() = (%d, %v), want ErrUnreadable", got, err)
	}
	const maxAlloc = 64 << 20
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > maxAlloc {
		t.Errorf("CountPages() allocated %d bytes for the hostile predictor, want at most %d", allocated, maxAlloc)
	}
}

// buildHostileStartxrefPDF builds a ~1 MiB file full of "startxref%" with no
// newlines, so an unbounded comment scan is quadratic.
func buildHostileStartxrefPDF() []byte {
	const size = 1 << 20
	unit := []byte("startxref%")
	buf := make([]byte, 0, size+len(unit))
	buf = append(buf, []byte("%PDF-1.5\n")...)
	for len(buf)+len(unit) <= size {
		buf = append(buf, unit...)
	}
	return buf
}

// buildLongCommentPDF builds a one-page classic PDF with a comment longer than
// 4096 bytes inside the page tree dictionary, before the /Kids entry.
func buildLongCommentPDF(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make(map[int]int)
	writeObj := func(num int, body string) {
		offsets[num] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
	}
	comment := "%" + strings.Repeat("a", 8192) + "\n"
	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	writeObj(2, "<< /Type /Pages "+comment+"/Kids [3 0 R] /Count 1 >>")
	writeObj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] >>")
	xrefOff := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 4\n")
	buf.WriteString("0000000000 65535 f \n")
	for num := 1; num <= 3; num++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[num])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 4 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xrefOff)
	return buf.Bytes()
}

func TestCountPagesLongComment(t *testing.T) {
	pdf := buildLongCommentPDF(t)
	got, err := CountPages(pdf)
	if err != nil {
		t.Fatalf("CountPages() error = %v", err)
	}
	if got != 1 {
		t.Errorf("CountPages() = %d, want 1", got)
	}
}

func TestCountPagesHostileStartxrefScan(t *testing.T) {
	pdf := buildHostileStartxrefPDF()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	got, err := CountPages(pdf)
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrUnreadable) {
		t.Errorf("CountPages() = (%d, %v), want ErrUnreadable", got, err)
	}
	const maxElapsed = 2 * time.Second
	if elapsed > maxElapsed {
		t.Errorf("CountPages() took %v, want under %v", elapsed, maxElapsed)
	}
	const maxAlloc = 32 << 20
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > maxAlloc {
		t.Errorf("CountPages() allocated %d bytes for the hostile PDF, want at most %d", allocated, maxAlloc)
	}
}

func TestParseNumberDoesNotCopyLongToken(t *testing.T) {
	const tokenLen = 4 << 20
	data := bytes.Repeat([]byte("9"), tokenLen)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, _, ok := parseSignedInt(nil, data, 0); ok {
		t.Error("parseSignedInt() accepted an oversized number")
	}
	if _, _, err := parseNumberOrRef(nil, data, 0); err == nil {
		t.Error("parseNumberOrRef() accepted an oversized number")
	}
	runtime.ReadMemStats(&after)
	const maxAlloc = 2 << 20
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > maxAlloc {
		t.Errorf("parsing a long number allocated %d bytes, want at most %d", allocated, maxAlloc)
	}
}
