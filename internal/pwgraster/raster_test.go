package pwgraster

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strconv"
	"testing"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

type pwgTestHeaderOpts struct {
	magic        string
	colorSpace   uint32
	width        uint32
	height       uint32
	resX         uint32
	resY         uint32
	bytesPerLine uint32
	totalPages   uint32
	bitsPerColor uint32
	bitsPerPixel uint32
	numColors    uint32
	colorOrder   uint32
}

func pwgTestPutU32(b []byte, off int, v uint32) {
	binary.BigEndian.PutUint32(b[off:off+4], v)
}

func pwgTestBuildHeader(o pwgTestHeaderOpts) []byte {
	h := make([]byte, pageHeaderSize)
	if o.magic != "" {
		copy(h, o.magic)
	}
	pwgTestPutU32(h, 276, o.resX)
	pwgTestPutU32(h, 280, o.resY)
	pwgTestPutU32(h, 372, o.width)
	pwgTestPutU32(h, 376, o.height)
	pwgTestPutU32(h, 384, o.bitsPerColor)
	pwgTestPutU32(h, 388, o.bitsPerPixel)
	pwgTestPutU32(h, 392, o.bytesPerLine)
	pwgTestPutU32(h, 396, o.colorOrder)
	pwgTestPutU32(h, 400, o.colorSpace)
	pwgTestPutU32(h, 420, o.numColors)
	pwgTestPutU32(h, 452, o.totalPages)
	return h
}

func pwgTestCMYKHeader(width, height, resX, resY, totalPages uint32) []byte {
	return pwgTestBuildHeader(pwgTestHeaderOpts{
		magic:        "PwgRaster",
		colorSpace:   colorSpaceCMYK,
		width:        width,
		height:       height,
		resX:         resX,
		resY:         resY,
		bytesPerLine: width * 4,
		totalPages:   totalPages,
		bitsPerColor: 8,
		bitsPerPixel: 32,
		numColors:    4,
	})
}

func pwgTestSRGBHeader(width, height, resX, resY, totalPages uint32) []byte {
	return pwgTestBuildHeader(pwgTestHeaderOpts{
		magic:        "PwgRaster",
		colorSpace:   colorSpaceSRGB,
		width:        width,
		height:       height,
		resX:         resX,
		resY:         resY,
		bytesPerLine: width * 3,
		totalPages:   totalPages,
		bitsPerColor: 8,
		bitsPerPixel: 24,
		numColors:    3,
	})
}

func pwgTestStream(pages ...[]byte) []byte {
	out := []byte("RaS2")
	for _, p := range pages {
		out = append(out, p...)
	}
	return out
}

// pwgTestTinyCMYKPage builds a solid-colour page whose single encoded line is
// repeated height times. width must be at most 128 and height at most 256.
func pwgTestTinyCMYKPage(width, height, resX, resY, totalPages uint32, pixel []byte) []byte {
	h := pwgTestCMYKHeader(width, height, resX, resY, totalPages)
	line := []byte{byte(height - 1), byte(width - 1)}
	line = append(line, pixel...)
	return append(h, line...)
}

// pwgTestTinySRGBPage builds a 1x1 sRGB page.
func pwgTestTinySRGBPage(totalPages uint32) []byte {
	h := pwgTestSRGBHeader(1, 1, 72, 72, totalPages)
	return append(h, 0x00, 0x00, 0x10, 0x20, 0x30)
}

// pwgTestSRGBSampleBitmap is the 87-octet 8x8 sRGB bitmap from PWG 5102.4 section
// 4.4.2.
func pwgTestSRGBSampleBitmap() []byte {
	return []byte{
		0x00, 0x00, 0xFF, 0xFF, 0xFF, 0x02, 0xFF, 0xFF, 0x00, 0x03, 0xFF, 0xFF, 0xFF,
		0x00, 0xFE, 0xFF, 0xFF, 0x00, 0x00, 0x00, 0xFF, 0xFF, 0xFF, 0x00, 0x02, 0xFF, 0xFF, 0xFF, 0xFF, 0x00, 0xFF, 0x00, 0xFF, 0xFF, 0xFF,
		0x00, 0x01, 0xFF, 0xFF, 0x00, 0x02, 0xFF, 0xFF, 0xFF, 0x02, 0x00, 0xFF, 0x00,
		0x00, 0x02, 0xFF, 0xFF, 0x00, 0x02, 0xFF, 0xFF, 0xFF, 0xFF, 0x00, 0xFF, 0x00, 0xFF, 0xFF, 0xFF,
		0x00, 0x00, 0xFF, 0xFF, 0xFF, 0x02, 0xFF, 0xFF, 0x00, 0x03, 0xFF, 0xFF, 0xFF,
		0x00, 0x07, 0xFF, 0xFF, 0xFF,
		0x01, 0x07, 0xFF, 0x00, 0x00,
	}
}

func pwgTestSRGBSamplePage(totalPages uint32) []byte {
	h := pwgTestSRGBHeader(8, 8, 300, 300, totalPages)
	return append(h, pwgTestSRGBSampleBitmap()...)
}

func pwgTestSolidRow(pixel []byte, n int) []byte {
	out := make([]byte, 0, len(pixel)*n)
	for i := 0; i < n; i++ {
		out = append(out, pixel...)
	}
	return out
}

func pwgTestConcatRows(rows ...[]byte) []byte {
	var out []byte
	for _, r := range rows {
		out = append(out, r...)
	}
	return out
}

func pwgTestSRGBSampleExpected() []byte {
	white := []byte{0xFF, 0xFF, 0xFF}
	yellow := []byte{0xFF, 0xFF, 0x00}
	blue := []byte{0x00, 0x00, 0xFF}
	green := []byte{0x00, 0xFF, 0x00}
	red := []byte{0xFF, 0x00, 0x00}
	row0 := pwgTestConcatRows(pwgTestSolidRow(white, 1), pwgTestSolidRow(yellow, 3), pwgTestSolidRow(white, 4))
	row1 := pwgTestConcatRows(pwgTestSolidRow(yellow, 1), pwgTestSolidRow(blue, 1), pwgTestSolidRow(yellow, 1),
		pwgTestSolidRow(white, 3), pwgTestSolidRow(green, 1), pwgTestSolidRow(white, 1))
	row2 := pwgTestConcatRows(pwgTestSolidRow(yellow, 2), pwgTestSolidRow(white, 3), pwgTestSolidRow(green, 3))
	row3 := pwgTestConcatRows(pwgTestSolidRow(yellow, 3), pwgTestSolidRow(white, 3), pwgTestSolidRow(green, 1), pwgTestSolidRow(white, 1))
	row5 := pwgTestSolidRow(white, 8)
	row6 := pwgTestSolidRow(red, 8)
	return pwgTestConcatRows(row0, row1, row2, row3, row0, row5, row6, row6)
}

// pwgTestValidatePDFXref parses the classic xref table and checks every in-use entry
// points at the matching object header.
func pwgTestValidatePDFXref(t *testing.T, pdf []byte) {
	t.Helper()
	idx := bytes.LastIndex(pdf, []byte("startxref"))
	if idx < 0 {
		t.Fatal("pdf has no startxref")
	}
	rest := bytes.TrimSpace(pdf[idx+len("startxref"):])
	nl := bytes.IndexByte(rest, '\n')
	if nl < 0 {
		t.Fatal("startxref has no offset line")
	}
	off, err := strconv.Atoi(string(bytes.TrimSpace(rest[:nl])))
	if err != nil {
		t.Fatalf("startxref offset: %v", err)
	}
	if off < 0 || off >= len(pdf) {
		t.Fatalf("startxref offset %d out of range", off)
	}
	if !bytes.HasPrefix(pdf[off:], []byte("xref\n")) {
		t.Fatalf("startxref offset %d does not point at xref", off)
	}
	pos := off + len("xref\n")
	nl = bytes.IndexByte(pdf[pos:], '\n')
	if nl < 0 {
		t.Fatal("xref header line is missing")
	}
	var start, count int
	if _, err := fmt.Sscanf(string(pdf[pos:pos+nl]), "%d %d", &start, &count); err != nil {
		t.Fatalf("xref header %q: %v", pdf[pos:pos+nl], err)
	}
	if start != 0 || count < 2 {
		t.Fatalf("xref header start=%d count=%d", start, count)
	}
	pos += nl + 1
	for i := 0; i < count; i++ {
		if pos+20 > len(pdf) {
			t.Fatalf("xref entry %d is truncated", i)
		}
		entry := pdf[pos : pos+20]
		pos += 20
		if entry[10] != ' ' || entry[16] != ' ' || entry[18] != ' ' || entry[19] != '\n' {
			t.Fatalf("xref entry %d has wrong layout: %q", i, entry)
		}
		kind := entry[17]
		if i == 0 {
			if kind != 'f' {
				t.Fatalf("xref entry 0 kind = %q, want f", kind)
			}
			continue
		}
		if kind != 'n' {
			t.Fatalf("xref entry %d kind = %q, want n", i, kind)
		}
		objOff, err := strconv.Atoi(string(bytes.TrimSpace(entry[:10])))
		if err != nil {
			t.Fatalf("xref entry %d offset: %v", i, err)
		}
		if objOff <= 0 || objOff >= len(pdf) {
			t.Fatalf("xref entry %d offset %d out of range", i, objOff)
		}
		want := fmt.Sprintf("%d 0 obj", i)
		if !bytes.HasPrefix(pdf[objOff:], []byte(want)) {
			end := objOff + 20
			if end > len(pdf) {
				end = len(pdf)
			}
			t.Fatalf("xref entry %d offset %d points at %q, want %q", i, objOff, pdf[objOff:end], want)
		}
	}
	if !bytes.Contains(pdf[pos:], []byte("trailer")) {
		t.Fatal("pdf has no trailer")
	}
}

// pwgTestImageData returns the decompressed image stream of the given object number.
func pwgTestImageData(t *testing.T, pdf []byte, objNum int) []byte {
	t.Helper()
	marker := []byte("\n" + strconv.Itoa(objNum) + " 0 obj\n")
	idx := bytes.Index(pdf, marker)
	if idx < 0 {
		t.Fatalf("object %d not found", objNum)
	}
	start := idx + len(marker)
	streamIdx := bytes.Index(pdf[start:], []byte("stream\n"))
	if streamIdx < 0 {
		t.Fatalf("object %d has no stream", objNum)
	}
	dict := pdf[start : start+streamIdx]
	li := bytes.Index(dict, []byte("/Length "))
	if li < 0 {
		t.Fatalf("object %d has no /Length", objNum)
	}
	rest := bytes.TrimLeft(dict[li+len("/Length "):], " ")
	sp := bytes.IndexByte(rest, ' ')
	if sp < 0 {
		t.Fatalf("object %d has malformed /Length", objNum)
	}
	n, err := strconv.Atoi(string(rest[:sp]))
	if err != nil {
		t.Fatalf("object %d /Length: %v", objNum, err)
	}
	dataStart := start + streamIdx + len("stream\n")
	if dataStart+n > len(pdf) {
		t.Fatalf("object %d stream is short", objNum)
	}
	zr, err := zlib.NewReader(bytes.NewReader(pdf[dataStart : dataStart+n]))
	if err != nil {
		t.Fatalf("object %d zlib: %v", objNum, err)
	}
	defer zr.Close()
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("object %d inflate: %v", objNum, err)
	}
	return out
}

func TestConvertSinglePageCMYKFixture(t *testing.T) {
	pixel := []byte{0x11, 0x22, 0x33, 0x44}
	data := pwgTestStream(pwgTestTinyCMYKPage(100, 50, 300, 600, 1, pixel))
	pdf, pages, err := Convert(data)
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if pages != 1 {
		t.Fatalf("pages = %d, want 1", pages)
	}
	if n, err := CountPages(data); err != nil || n != 1 {
		t.Fatalf("CountPages = %d, %v; want 1, nil", n, err)
	}
	if n, err := protocol.CountPages(pdf); err != nil || n != 1 {
		t.Fatalf("protocol.CountPages = %d, %v; want 1, nil", n, err)
	}
	if !bytes.HasPrefix(pdf, []byte("%PDF-1.4")) {
		t.Fatal("PDF does not start with the PDF 1.4 header")
	}
	if !bytes.HasSuffix(pdf, []byte("%%EOF")) {
		t.Fatal("PDF does not end with the EOF marker")
	}
	for _, want := range []string{
		"/ColorSpace /DeviceCMYK",
		"/BitsPerComponent 8",
		"/Filter /FlateDecode",
		"/Width 100",
		"/Height 50",
		"/MediaBox [0 0 24 6]",
	} {
		if !bytes.Contains(pdf, []byte(want)) {
			t.Fatalf("PDF is missing %q", want)
		}
	}
	pwgTestValidatePDFXref(t, pdf)
	want := make([]byte, 100*50*4)
	for i := 0; i < len(want); i += 4 {
		copy(want[i:i+4], pixel)
	}
	if got := pwgTestImageData(t, pdf, 4); !bytes.Equal(got, want) {
		t.Fatalf("image data mismatch: got %d bytes, want %d", len(got), len(want))
	}
}

func TestConvertSinglePageSRGBFixture(t *testing.T) {
	data := pwgTestStream(pwgTestSRGBSamplePage(1))
	pdf, pages, err := Convert(data)
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if pages != 1 {
		t.Fatalf("pages = %d, want 1", pages)
	}
	if n, err := CountPages(data); err != nil || n != 1 {
		t.Fatalf("CountPages = %d, %v; want 1, nil", n, err)
	}
	if n, err := protocol.CountPages(pdf); err != nil || n != 1 {
		t.Fatalf("protocol.CountPages = %d, %v; want 1, nil", n, err)
	}
	for _, want := range []string{
		"/ColorSpace /DeviceRGB",
		"/BitsPerComponent 8",
		"/Filter /FlateDecode",
		"/Width 8",
		"/Height 8",
		"/MediaBox [0 0 1.92 1.92]",
	} {
		if !bytes.Contains(pdf, []byte(want)) {
			t.Fatalf("PDF is missing %q", want)
		}
	}
	pwgTestValidatePDFXref(t, pdf)
	if got := pwgTestImageData(t, pdf, 4); !bytes.Equal(got, pwgTestSRGBSampleExpected()) {
		t.Fatalf("image data mismatch: got %d bytes, want %d", len(got), len(pwgTestSRGBSampleExpected()))
	}
}

func TestConvertTwoPageCMYKFixture(t *testing.T) {
	page1 := pwgTestTinyCMYKPage(100, 50, 100, 100, 2, []byte{0, 0, 0, 0})
	page2 := pwgTestTinyCMYKPage(100, 50, 100, 100, 2, []byte{1, 2, 3, 4})
	data := pwgTestStream(page1, page2)
	pdf, pages, err := Convert(data)
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if pages != 2 {
		t.Fatalf("pages = %d, want 2", pages)
	}
	if n, err := CountPages(data); err != nil || n != 2 {
		t.Fatalf("CountPages = %d, %v; want 2, nil", n, err)
	}
	if n, err := protocol.CountPages(pdf); err != nil || n != 2 {
		t.Fatalf("protocol.CountPages = %d, %v; want 2, nil", n, err)
	}
	if !bytes.HasPrefix(pdf, []byte("%PDF-1.4")) || !bytes.HasSuffix(pdf, []byte("%%EOF")) {
		t.Fatal("PDF header or EOF marker is wrong")
	}
	if got := bytes.Count(pdf, []byte("/Type /Page ")); got != 2 {
		t.Fatalf("page objects = %d, want 2", got)
	}
	if got := bytes.Count(pdf, []byte("/MediaBox [0 0 72 36]")); got != 2 {
		t.Fatalf("MediaBox entries = %d, want 2", got)
	}
	pwgTestValidatePDFXref(t, pdf)
	want1 := make([]byte, 100*50*4)
	if got := pwgTestImageData(t, pdf, 4); !bytes.Equal(got, want1) {
		t.Fatalf("page 1 image data mismatch")
	}
	want2 := make([]byte, 100*50*4)
	for i := 0; i < len(want2); i += 4 {
		copy(want2[i:i+4], []byte{1, 2, 3, 4})
	}
	if got := pwgTestImageData(t, pdf, 7); !bytes.Equal(got, want2) {
		t.Fatalf("page 2 image data mismatch")
	}
}

func TestConvertTwoPageSRGBFixture(t *testing.T) {
	data := pwgTestStream(pwgTestSRGBSamplePage(2), pwgTestSRGBSamplePage(2))
	pdf, pages, err := Convert(data)
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if pages != 2 {
		t.Fatalf("pages = %d, want 2", pages)
	}
	if n, err := CountPages(data); err != nil || n != 2 {
		t.Fatalf("CountPages = %d, %v; want 2, nil", n, err)
	}
	if n, err := protocol.CountPages(pdf); err != nil || n != 2 {
		t.Fatalf("protocol.CountPages = %d, %v; want 2, nil", n, err)
	}
	pwgTestValidatePDFXref(t, pdf)
	want := pwgTestSRGBSampleExpected()
	if got := pwgTestImageData(t, pdf, 4); !bytes.Equal(got, want) {
		t.Fatalf("page 1 image data mismatch")
	}
	if got := pwgTestImageData(t, pdf, 7); !bytes.Equal(got, want) {
		t.Fatalf("page 2 image data mismatch")
	}
}

func TestConvertRepeatedLinesFixture(t *testing.T) {
	h := pwgTestSRGBHeader(2, 5, 72, 72, 1)
	lineA := []byte{0x01, 0x01, 1, 2, 3}
	lineB := []byte{0x02, 0xFF, 4, 5, 6, 7, 8, 9}
	data := pwgTestStream(append(append(h, lineA...), lineB...))
	pdf, pages, err := Convert(data)
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if pages != 1 {
		t.Fatalf("pages = %d, want 1", pages)
	}
	rowA := []byte{1, 2, 3, 1, 2, 3}
	rowB := []byte{4, 5, 6, 7, 8, 9}
	want := pwgTestConcatRows(rowA, rowA, rowB, rowB, rowB)
	if got := pwgTestImageData(t, pdf, 4); !bytes.Equal(got, want) {
		t.Fatalf("image data mismatch: got %v, want %v", got, want)
	}
}

func TestConvertOddWidthAndPaddingFixture(t *testing.T) {
	t.Run("odd width", func(t *testing.T) {
		h := pwgTestSRGBHeader(5, 2, 72, 72, 1)
		row := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
		line := []byte{0x01, 0xFC} // repeat 2 lines, 5 literal pixel values
		line = append(line, row...)
		data := pwgTestStream(append(h, line...))
		pdf, pages, err := Convert(data)
		if err != nil {
			t.Fatalf("Convert: %v", err)
		}
		if pages != 1 {
			t.Fatalf("pages = %d, want 1", pages)
		}
		want := pwgTestConcatRows(row, row)
		if got := pwgTestImageData(t, pdf, 4); !bytes.Equal(got, want) {
			t.Fatalf("image data mismatch: got %v, want %v", got, want)
		}
	})

	t.Run("padded bytes per line", func(t *testing.T) {
		h := pwgTestBuildHeader(pwgTestHeaderOpts{
			magic:        "PwgRaster",
			colorSpace:   colorSpaceSRGB,
			width:        3,
			height:       2,
			resX:         72,
			resY:         72,
			bytesPerLine: 12,
			totalPages:   1,
			bitsPerColor: 8,
			bitsPerPixel: 24,
			numColors:    3,
		})
		p1 := []byte{10, 20, 30}
		p2 := []byte{40, 50, 60}
		p3 := []byte{70, 80, 90}
		pad := []byte{0xAA, 0xBB, 0xCC}
		line := []byte{0x01, 0xFD} // repeat 2 lines, 4 literal pixel values
		line = append(line, p1...)
		line = append(line, p2...)
		line = append(line, p3...)
		line = append(line, pad...)
		data := pwgTestStream(append(h, line...))
		pdf, pages, err := Convert(data)
		if err != nil {
			t.Fatalf("Convert: %v", err)
		}
		if pages != 1 {
			t.Fatalf("pages = %d, want 1", pages)
		}
		row := pwgTestConcatRows(p1, p2, p3)
		want := pwgTestConcatRows(row, row)
		if got := pwgTestImageData(t, pdf, 4); !bytes.Equal(got, want) {
			t.Fatalf("image data mismatch: got %v, want %v", got, want)
		}
	})
}

func TestConvertClearToEndOfLineFixture(t *testing.T) {
	// sRGB: control 128 fills the rest of the line with white.
	srgbData := pwgTestStream(append(pwgTestSRGBHeader(4, 1, 72, 72, 1), 0x00, 0x80))
	pdf, pages, err := Convert(srgbData)
	if err != nil || pages != 1 {
		t.Fatalf("Convert sRGB: pages=%d err=%v", pages, err)
	}
	want := bytes.Repeat([]byte{0xFF}, 4*3)
	if got := pwgTestImageData(t, pdf, 4); !bytes.Equal(got, want) {
		t.Fatalf("sRGB clear line = %v, want %v", got, want)
	}
	// CMYK: control 128 fills the rest of the line with zero (no ink).
	cmykData := pwgTestStream(append(pwgTestCMYKHeader(4, 1, 72, 72, 1), 0x00, 0x80))
	pdf, pages, err = Convert(cmykData)
	if err != nil || pages != 1 {
		t.Fatalf("Convert CMYK: pages=%d err=%v", pages, err)
	}
	want = make([]byte, 4*4)
	if got := pwgTestImageData(t, pdf, 4); !bytes.Equal(got, want) {
		t.Fatalf("CMYK clear line = %v, want %v", got, want)
	}
}

func TestReadLineZeroLengthBuffer(t *testing.T) {
	r := rasterReader{data: []byte{0x02, 0x00, 0xFF}}
	line := make([]byte, 0)
	repeat, err := r.readLine(pageHeader{pixelBytes: 3}, line)
	if err != nil {
		t.Fatalf("readLine: %v", err)
	}
	if repeat != 3 || r.pos != 1 {
		t.Fatalf("first zero-length line: repeat=%d pos=%d, want 3 and 1", repeat, r.pos)
	}
	repeat, err = r.readLine(pageHeader{pixelBytes: 3}, line)
	if err != nil {
		t.Fatalf("readLine: %v", err)
	}
	if repeat != 1 || r.pos != 2 {
		t.Fatalf("second zero-length line: repeat=%d pos=%d, want 1 and 2", repeat, r.pos)
	}
}

func TestConvertDeterministicFixture(t *testing.T) {
	data := pwgTestStream(pwgTestTinyCMYKPage(100, 50, 100, 100, 2, []byte{1, 2, 3, 4}), pwgTestSRGBSamplePage(2))
	pdf1, pages1, err := Convert(data)
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	pdf2, pages2, err := Convert(data)
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if pages1 != 2 || pages2 != 2 {
		t.Fatalf("pages = %d and %d, want 2 and 2", pages1, pages2)
	}
	if !bytes.Equal(pdf1, pdf2) {
		t.Fatal("Convert output is not deterministic")
	}
}

func TestConvertTruncatedAtEveryByteFixture(t *testing.T) {
	data := pwgTestStream(pwgTestTinyCMYKPage(100, 50, 100, 100, 2, []byte{0, 0, 0, 0}), pwgTestSRGBSamplePage(2))
	for cut := 0; cut < len(data); cut++ {
		if _, _, err := Convert(data[:cut]); err == nil {
			t.Fatalf("Convert accepted input truncated at %d of %d", cut, len(data))
		}
		if _, err := CountPages(data[:cut]); err == nil {
			t.Fatalf("CountPages accepted input truncated at %d of %d", cut, len(data))
		}
	}
}

func TestConvertHostileInputsFixture(t *testing.T) {
	hdr := func(o pwgTestHeaderOpts) []byte {
		return pwgTestStream(pwgTestBuildHeader(o))
	}
	srgbBase := pwgTestHeaderOpts{
		magic:        "PwgRaster",
		colorSpace:   colorSpaceSRGB,
		width:        1,
		height:       1,
		resX:         72,
		resY:         72,
		bytesPerLine: 3,
		totalPages:   1,
		bitsPerColor: 8,
		bitsPerPixel: 24,
		numColors:    3,
	}
	with := func(change func(*pwgTestHeaderOpts)) []byte {
		o := srgbBase
		change(&o)
		return hdr(o)
	}
	repeatOverHeight := pwgTestStream(append(pwgTestSRGBHeader(1, 1, 72, 72, 1), 0xFF, 0x00, 1, 2, 3))
	lineOverflow := pwgTestStream(append(pwgTestSRGBHeader(1, 1, 72, 72, 1), 0x00, 0x01, 1, 2, 3))
	tooManyLines := pwgTestStream(append(pwgTestSRGBHeader(1, 3, 72, 72, 1),
		0x01, 0x00, 1, 2, 3,
		0x01, 0x00, 4, 5, 6))
	validPage := pwgTestTinyCMYKPage(100, 50, 100, 100, 1, []byte{0, 0, 0, 0})

	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"short sync", []byte("RaS")},
		{"wrong sync", []byte("XXXX")},
		{"sync only", []byte("RaS2")},
		{"bad page magic", hdr(pwgTestHeaderOpts{
			magic: "NotRaster", colorSpace: colorSpaceSRGB, width: 1, height: 1,
			resX: 72, resY: 72, bytesPerLine: 3, totalPages: 1,
			bitsPerColor: 8, bitsPerPixel: 24, numColors: 3,
		})},
		{"zero width", with(func(o *pwgTestHeaderOpts) { o.width = 0; o.bytesPerLine = 0 })},
		{"zero height", with(func(o *pwgTestHeaderOpts) { o.height = 0 })},
		{"width over limit", with(func(o *pwgTestHeaderOpts) {
			o.width = maxWidth + 1
			o.bytesPerLine = (maxWidth + 1) * 3
		})},
		{"height over limit", with(func(o *pwgTestHeaderOpts) { o.height = maxHeight + 1 })},
		{"huge width", with(func(o *pwgTestHeaderOpts) { o.width = 0xFFFFFFFF })},
		{"huge height", with(func(o *pwgTestHeaderOpts) { o.height = 0xFFFFFFFF })},
		{"pixels over limit", with(func(o *pwgTestHeaderOpts) {
			o.width = 20000
			o.height = 20000
			o.bytesPerLine = 20000 * 3
		})},
		{"bytes per line huge", with(func(o *pwgTestHeaderOpts) { o.bytesPerLine = 0xFFFFFFFF })},
		{"bytes per line zero", with(func(o *pwgTestHeaderOpts) { o.bytesPerLine = 0 })},
		{"bytes per line too small", with(func(o *pwgTestHeaderOpts) { o.bytesPerLine = 2 })},
		{"bytes per line unaligned", with(func(o *pwgTestHeaderOpts) { o.bytesPerLine = 4 })},
		{"resolution x zero", with(func(o *pwgTestHeaderOpts) { o.resX = 0 })},
		{"resolution y zero", with(func(o *pwgTestHeaderOpts) { o.resY = 0 })},
		{"resolution too high", with(func(o *pwgTestHeaderOpts) { o.resX = maxResolution + 1 })},
		{"color space rgb", with(func(o *pwgTestHeaderOpts) { o.colorSpace = 1 })},
		{"color space black", with(func(o *pwgTestHeaderOpts) { o.colorSpace = 3 })},
		{"color space sgray", with(func(o *pwgTestHeaderOpts) { o.colorSpace = 18 })},
		{"color space adobe rgb", with(func(o *pwgTestHeaderOpts) { o.colorSpace = 20 })},
		{"color space device1", with(func(o *pwgTestHeaderOpts) { o.colorSpace = 48 })},
		{"16-bit color", with(func(o *pwgTestHeaderOpts) {
			o.colorSpace = colorSpaceCMYK
			o.bitsPerColor = 16
			o.bitsPerPixel = 64
			o.numColors = 4
			o.bytesPerLine = 8
		})},
		{"bits per pixel mismatch", with(func(o *pwgTestHeaderOpts) {
			o.colorSpace = colorSpaceCMYK
			o.bitsPerPixel = 24
			o.numColors = 4
			o.bytesPerLine = 4
		})},
		{"num colors mismatch", with(func(o *pwgTestHeaderOpts) {
			o.colorSpace = colorSpaceCMYK
			o.bitsPerPixel = 32
			o.numColors = 3
			o.bytesPerLine = 4
		})},
		{"color order not chunky", with(func(o *pwgTestHeaderOpts) { o.colorOrder = 1 })},
		{"declared too many pages", with(func(o *pwgTestHeaderOpts) { o.totalPages = maxPages + 1 })},
		{"repeat over height", repeatOverHeight},
		{"line overflow", lineOverflow},
		{"too many lines", tooManyLines},
		{"page count mismatch", pwgTestStream(pwgTestTinyCMYKPage(100, 50, 100, 100, 2, []byte{0, 0, 0, 0}))},
		{"inconsistent total page count", pwgTestStream(
			pwgTestTinyCMYKPage(100, 50, 100, 100, 1, []byte{0, 0, 0, 0}),
			pwgTestTinyCMYKPage(100, 50, 100, 100, 2, []byte{0, 0, 0, 0}),
		)},
		{"two pages declared one", pwgTestStream(
			pwgTestTinyCMYKPage(100, 50, 100, 100, 1, []byte{0, 0, 0, 0}),
			pwgTestTinyCMYKPage(100, 50, 100, 100, 1, []byte{0, 0, 0, 0}),
		)},
		{"trailing short garbage", pwgTestStream(validPage, []byte{0, 0, 0})},
		{"trailing header garbage", pwgTestStream(validPage, make([]byte, pageHeaderSize))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := Convert(tc.data); err == nil {
				t.Fatal("Convert accepted hostile input")
			}
			if _, err := CountPages(tc.data); err == nil {
				t.Fatal("CountPages accepted hostile input")
			}
		})
	}
}

func TestConvertTooManyPagesFixture(t *testing.T) {
	pages := make([][]byte, 0, maxPages+1)
	for i := 0; i < maxPages+1; i++ {
		pages = append(pages, pwgTestTinySRGBPage(0))
	}
	data := pwgTestStream(pages...)
	if _, _, err := Convert(data); err == nil {
		t.Fatal("Convert accepted too many pages")
	}
	if _, err := CountPages(data); err == nil {
		t.Fatal("CountPages accepted too many pages")
	}
	okData := pwgTestStream(pages[:maxPages]...)
	pdf, n, err := Convert(okData)
	if err != nil {
		t.Fatalf("Convert at page limit: %v", err)
	}
	if n != maxPages {
		t.Fatalf("pages = %d, want %d", n, maxPages)
	}
	if got, err := protocol.CountPages(pdf); err != nil || got != maxPages {
		t.Fatalf("protocol.CountPages = %d, %v; want %d, nil", got, err, maxPages)
	}
}

func TestConvertOutputLimitFixture(t *testing.T) {
	data := pwgTestStream(pwgTestSRGBSamplePage(1))
	full, _, err := Convert(data)
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if _, _, err := convert(data, 16); !errors.Is(err, errOutputTooLarge) {
		t.Fatalf("limit 16: got %v, want output too large", err)
	}
	if _, _, err := convert(data, len(full)-1); !errors.Is(err, errOutputTooLarge) {
		t.Fatalf("limit len-1: got %v, want output too large", err)
	}
	atLimit, _, err := convert(data, len(full))
	if err != nil {
		t.Fatalf("limit len: %v", err)
	}
	if !bytes.Equal(atLimit, full) {
		t.Fatal("output changed at exact limit")
	}
}

func TestConvertHugeDeclaredDimensionsCheap(t *testing.T) {
	data := pwgTestStream(pwgTestCMYKHeader(20000, 20000, 300, 300, 1))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, err := Convert(data)
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatal("Convert accepted huge declared dimensions")
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 4<<20 {
		t.Fatalf("rejected huge page allocated %d bytes", allocated)
	}
}
