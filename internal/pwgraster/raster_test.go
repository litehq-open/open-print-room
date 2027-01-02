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

// pwgTestSgrayHeader builds an 8-bit sGray header. PWG 5102.4 Table 3 page 15
// gives ColorSpace 18 (Sgray); Table 12 page 30 gives Sgray_8 as BitsPerColor 8,
// BitsPerPixel 8, ColorSpace 18, NumColors 1.
func pwgTestSgrayHeader(width, height, resX, resY, totalPages uint32) []byte {
	return pwgTestBuildHeader(pwgTestHeaderOpts{
		magic:        "PwgRaster",
		colorSpace:   colorSpaceSgray,
		width:        width,
		height:       height,
		resX:         resX,
		resY:         resY,
		bytesPerLine: width,
		totalPages:   totalPages,
		bitsPerColor: 8,
		bitsPerPixel: 8,
		numColors:    1,
	})
}

// pwgTestBlackHeader builds a Device black header with bits per color 8 or 1.
// PWG 5102.4 Table 3 page 15 gives ColorSpace 3 (Black); Table 12 page 30 gives
// Black_8 as 8/8/3/1 and Black_1 as 1/1/3/1. Black is ink: 0 is no ink and the
// maximum value is black (section 4.3.2.10 page 20).
func pwgTestBlackHeader(width, height, resX, resY, totalPages, bits uint32) []byte {
	bpl := width
	if bits == 1 {
		bpl = (width + 7) / 8
	}
	return pwgTestBuildHeader(pwgTestHeaderOpts{
		magic:        "PwgRaster",
		colorSpace:   colorSpaceBlack,
		width:        width,
		height:       height,
		resX:         resX,
		resY:         resY,
		bytesPerLine: bpl,
		totalPages:   totalPages,
		bitsPerColor: bits,
		bitsPerPixel: bits,
		numColors:    1,
	})
}

// pwgTestExpandInkBits expands a packed 1-bit ink row (MSB first) to 8-bit
// DeviceGray bytes: 0 ink bits are white (0xFF), 1 ink bits are black (0x00).
// Bits past width are padding and are ignored (PWG 5102.4 section 4.4.1
// page 24).
func pwgTestExpandInkBits(row []byte, width int) []byte {
	out := make([]byte, width)
	for x := 0; x < width; x++ {
		if row[x/8]&(1<<uint(7-x%8)) != 0 {
			out[x] = 0x00
		} else {
			out[x] = 0xFF
		}
	}
	return out
}

// pwgTestCheckGrayPDF verifies the DeviceGray image dictionary, page count,
// xref table and pixel data of a one-page gray PDF.
func pwgTestCheckGrayPDF(t *testing.T, pdf []byte, width, height int, want []byte) {
	t.Helper()
	if len(want) != width*height {
		t.Fatalf("expected image has %d bytes, want %d", len(want), width*height)
	}
	if n, err := protocol.CountPages(pdf); err != nil || n != 1 {
		t.Fatalf("protocol.CountPages = %d, %v; want 1, nil", n, err)
	}
	for _, s := range []string{
		"/ColorSpace /DeviceGray",
		"/BitsPerComponent 8",
		"/Filter /FlateDecode",
		"/Width " + strconv.Itoa(width),
		"/Height " + strconv.Itoa(height),
	} {
		if !bytes.Contains(pdf, []byte(s)) {
			t.Fatalf("PDF is missing %q", s)
		}
	}
	pwgTestValidatePDFXref(t, pdf)
	got := pwgTestImageData(t, pdf, 4)
	if len(got) != width*height {
		t.Fatalf("image data is %d bytes, want %d", len(got), width*height)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("image data mismatch: got %v, want %v", got, want)
	}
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

func TestConvertSgrayFixture(t *testing.T) {
	// PWG 5100.14 section 6 page 45 requires image/pwg-raster support, and its
	// printer description table (page 37) points
	// pwg-raster-document-type-supported at PWG 5102.4. sGray is ColorSpace 18
	// (Table 3 page 15) and Sgray_8 in Table 12 page 30; it is DeviceGray in
	// PDF with 0 black and 255 white.
	t.Run("literal repeated and clear", func(t *testing.T) {
		h := pwgTestSgrayHeader(5, 4, 300, 300, 1)
		row0 := []byte{0x00, 0x40, 0x80, 0xC0, 0xFF}
		line0 := []byte{0x00, 0xFC} // repeat 1 line, 5 literal pixel values
		line0 = append(line0, row0...)
		line12 := []byte{0x01, 0x04, 0x7F} // repeat 2 lines, 5 copies of 0x7F
		line3 := []byte{0x00, 0x80}        // repeat 1 line, clear rest to 0xFF
		data := pwgTestStream(append(h, pwgTestConcatRows(line0, line12, line3)...))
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
		mid := []byte{0x7F, 0x7F, 0x7F, 0x7F, 0x7F}
		want := pwgTestConcatRows(
			row0,
			mid,
			mid,
			[]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
		)
		pwgTestCheckGrayPDF(t, pdf, 5, 4, want)
		if !bytes.Contains(pdf, []byte("/MediaBox [0 0 1.2 0.96]")) {
			t.Fatal("PDF MediaBox is wrong")
		}
		pdf2, _, err := Convert(data)
		if err != nil {
			t.Fatalf("Convert second run: %v", err)
		}
		if !bytes.Equal(pdf, pdf2) {
			t.Fatal("Convert output is not deterministic")
		}
	})

	t.Run("partial clear to end of line", func(t *testing.T) {
		h := pwgTestSgrayHeader(5, 1, 72, 72, 1)
		// repeat 1 line, one 0x00 pixel, then clear the rest to white.
		line := []byte{0x00, 0x00, 0x00, 0x80}
		data := pwgTestStream(append(h, line...))
		pdf, pages, err := Convert(data)
		if err != nil || pages != 1 {
			t.Fatalf("Convert: pages=%d err=%v", pages, err)
		}
		pwgTestCheckGrayPDF(t, pdf, 5, 1, []byte{0x00, 0xFF, 0xFF, 0xFF, 0xFF})
	})

	t.Run("padded bytes per line", func(t *testing.T) {
		h := pwgTestBuildHeader(pwgTestHeaderOpts{
			magic:        "PwgRaster",
			colorSpace:   colorSpaceSgray,
			width:        3,
			height:       2,
			resX:         72,
			resY:         72,
			bytesPerLine: 5,
			totalPages:   1,
			bitsPerColor: 8,
			bitsPerPixel: 8,
			numColors:    1,
		})
		// repeat 2 lines, 5 literal bytes (3 pixels plus 2 padding bytes).
		line := []byte{0x01, 0xFC, 0x10, 0x20, 0x30, 0xAA, 0xBB}
		data := pwgTestStream(append(h, line...))
		pdf, pages, err := Convert(data)
		if err != nil || pages != 1 {
			t.Fatalf("Convert: pages=%d err=%v", pages, err)
		}
		row := []byte{0x10, 0x20, 0x30}
		pwgTestCheckGrayPDF(t, pdf, 3, 2, pwgTestConcatRows(row, row))
	})
}

func TestConvertBlack8Fixture(t *testing.T) {
	// Device black 8-bit is ColorSpace 3 (Table 3 page 15) and Black_8 in
	// Table 12 page 30. It is ink: 0 is no ink and 255 is black (section
	// 4.3.2.10 page 20). PDF DeviceGray is the reverse, so gray = 255 - ink.
	t.Run("literal repeated and clear", func(t *testing.T) {
		h := pwgTestBlackHeader(5, 4, 200, 200, 1, 8)
		ink0 := []byte{0x00, 0x40, 0x80, 0xC0, 0xFF}
		line0 := []byte{0x00, 0xFC} // repeat 1 line, 5 literal ink values
		line0 = append(line0, ink0...)
		line12 := []byte{0x01, 0x04, 0x0F} // repeat 2 lines, 5 copies of ink 0x0F
		line3 := []byte{0x00, 0x80}        // repeat 1 line, clear to no ink
		data := pwgTestStream(append(h, pwgTestConcatRows(line0, line12, line3)...))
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
		gray0 := []byte{0xFF, 0xBF, 0x7F, 0x3F, 0x00}
		gray12 := []byte{0xF0, 0xF0, 0xF0, 0xF0, 0xF0}
		want := pwgTestConcatRows(
			gray0,
			gray12,
			gray12,
			[]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
		)
		pwgTestCheckGrayPDF(t, pdf, 5, 4, want)
		if !bytes.Contains(pdf, []byte("/MediaBox [0 0 1.8 1.44]")) {
			t.Fatal("PDF MediaBox is wrong")
		}
		pdf2, _, err := Convert(data)
		if err != nil {
			t.Fatalf("Convert second run: %v", err)
		}
		if !bytes.Equal(pdf, pdf2) {
			t.Fatal("Convert output is not deterministic")
		}
	})

	t.Run("partial clear to end of line", func(t *testing.T) {
		h := pwgTestBlackHeader(5, 1, 72, 72, 1, 8)
		// repeat 1 line, one ink 0x20 pixel, then clear the rest to no ink.
		line := []byte{0x00, 0x00, 0x20, 0x80}
		data := pwgTestStream(append(h, line...))
		pdf, pages, err := Convert(data)
		if err != nil || pages != 1 {
			t.Fatalf("Convert: pages=%d err=%v", pages, err)
		}
		pwgTestCheckGrayPDF(t, pdf, 5, 1, []byte{0xDF, 0xFF, 0xFF, 0xFF, 0xFF})
	})

	t.Run("padded bytes per line", func(t *testing.T) {
		h := pwgTestBuildHeader(pwgTestHeaderOpts{
			magic:        "PwgRaster",
			colorSpace:   colorSpaceBlack,
			width:        3,
			height:       1,
			resX:         72,
			resY:         72,
			bytesPerLine: 4,
			totalPages:   1,
			bitsPerColor: 8,
			bitsPerPixel: 8,
			numColors:    1,
		})
		// repeat 1 line, 4 literal bytes (3 ink pixels plus one padding byte).
		line := []byte{0x00, 0xFD, 0x01, 0x02, 0x03, 0xEE}
		data := pwgTestStream(append(h, line...))
		pdf, pages, err := Convert(data)
		if err != nil || pages != 1 {
			t.Fatalf("Convert: pages=%d err=%v", pages, err)
		}
		pwgTestCheckGrayPDF(t, pdf, 3, 1, []byte{0xFE, 0xFD, 0xFC})
	})
}

func TestConvertBlack1Fixture(t *testing.T) {
	// Device black 1-bit is Black_1: BitsPerColor 1, BitsPerPixel 1,
	// ColorSpace 3, NumColors 1 (PWG 5102.4 Table 12 page 30, Table 3
	// page 15). Pixels are packed 8 per octet, MSB first, and the PackBits-like
	// run-length unit is one packed octet, not one pixel (section 4.4 page 23
	// and the 23x8 sample in section 4.4.1 page 24). Ink bits are 1 = black and
	// 0 = white (section 4.3.2.10 page 20); trailing bits past width are
	// ignored (section 4.4.1 page 24).
	t.Run("section 4.4.1 sample bitmap", func(t *testing.T) {
		h := pwgTestBlackHeader(23, 8, 300, 300, 1, 1)
		// The 21-octet sample from PWG 5102.4 section 4.4.1 page 24.
		sample := []byte{
			0x00, 0xFE, 0x8F, 0x78, 0xF7,
			0x00, 0xFE, 0x76, 0x77, 0x67,
			0x03, 0x02, 0x77,
			0x00, 0xFE, 0x8E, 0x38, 0xE3,
			0x00, 0x02, 0xFF,
		}
		data := pwgTestStream(append(h, sample...))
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
		row0Packed := []byte{0x8F, 0x78, 0xF7}
		row1Packed := []byte{0x76, 0x77, 0x67}
		row2Packed := []byte{0x77, 0x77, 0x77}
		row6Packed := []byte{0x8E, 0x38, 0xE3}
		row7Packed := []byte{0xFF, 0xFF, 0xFF}
		row0 := pwgTestExpandInkBits(row0Packed, 23)
		// Spot-check MSB-first expansion and the ignored trailing bit.
		wantRow0 := []byte{
			0x00, 0xFF, 0xFF, 0xFF, 0x00, 0x00, 0x00, 0x00,
			0xFF, 0x00, 0x00, 0x00, 0x00, 0xFF, 0xFF, 0xFF,
			0x00, 0x00, 0x00, 0x00, 0xFF, 0x00, 0x00,
		}
		if !bytes.Equal(row0, wantRow0) {
			t.Fatalf("row 0 expansion = %v, want %v", row0, wantRow0)
		}
		row2 := pwgTestExpandInkBits(row2Packed, 23)
		want := pwgTestConcatRows(
			row0,
			pwgTestExpandInkBits(row1Packed, 23),
			row2,
			row2,
			row2,
			row2,
			pwgTestExpandInkBits(row6Packed, 23),
			pwgTestExpandInkBits(row7Packed, 23),
		)
		pwgTestCheckGrayPDF(t, pdf, 23, 8, want)
		pdf2, _, err := Convert(data)
		if err != nil {
			t.Fatalf("Convert second run: %v", err)
		}
		if !bytes.Equal(pdf, pdf2) {
			t.Fatal("Convert output is not deterministic")
		}
	})

	t.Run("clear to end of line", func(t *testing.T) {
		// Width 11 is two packed octets. One repeated octet 0x80 makes pixel 0
		// black and pixels 1..7 white; 0x80 clears the remaining octet to
		// 0x00, so pixels 8..10 are white.
		h := pwgTestBlackHeader(11, 1, 72, 72, 1, 1)
		line := []byte{0x00, 0x00, 0x80, 0x80}
		data := pwgTestStream(append(h, line...))
		pdf, pages, err := Convert(data)
		if err != nil || pages != 1 {
			t.Fatalf("Convert: pages=%d err=%v", pages, err)
		}
		want := append([]byte{0x00}, bytes.Repeat([]byte{0xFF}, 10)...)
		pwgTestCheckGrayPDF(t, pdf, 11, 1, want)
	})

	t.Run("partial clear to end of line", func(t *testing.T) {
		// Width 11: one repeated octet 0xFF (pixels 0..7 black), then clear the
		// rest of the line to no ink (pixels 8..10 white).
		h := pwgTestBlackHeader(11, 1, 72, 72, 1, 1)
		line := []byte{0x00, 0x00, 0xFF, 0x80}
		data := pwgTestStream(append(h, line...))
		pdf, pages, err := Convert(data)
		if err != nil || pages != 1 {
			t.Fatalf("Convert: pages=%d err=%v", pages, err)
		}
		want := append(bytes.Repeat([]byte{0x00}, 8), 0xFF, 0xFF, 0xFF)
		pwgTestCheckGrayPDF(t, pdf, 11, 1, want)
	})

	t.Run("padding bytes ignored", func(t *testing.T) {
		// Width 9 needs 2 packed octets; BytesPerLine 4 adds two padding
		// octets. 0xFF makes pixels 0..7 black and 0x80 makes pixel 8 black;
		// the padding octets are ignored.
		h := pwgTestBuildHeader(pwgTestHeaderOpts{
			magic:        "PwgRaster",
			colorSpace:   colorSpaceBlack,
			width:        9,
			height:       1,
			resX:         72,
			resY:         72,
			bytesPerLine: 4,
			totalPages:   1,
			bitsPerColor: 1,
			bitsPerPixel: 1,
			numColors:    1,
		})
		line := []byte{0x00, 0xFD, 0xFF, 0x80, 0xAA, 0xBB}
		data := pwgTestStream(append(h, line...))
		pdf, pages, err := Convert(data)
		if err != nil || pages != 1 {
			t.Fatalf("Convert: pages=%d err=%v", pages, err)
		}
		pwgTestCheckGrayPDF(t, pdf, 9, 1, bytes.Repeat([]byte{0x00}, 9))
	})

	t.Run("padding bits ignored", func(t *testing.T) {
		// Width 9: bit 7 of the second octet is pixel 8 and its low 7 bits are
		// padding. 0x7F has pixel 8 clear (white) and padding bits set; the
		// padding bits must not become black pixels.
		h := pwgTestBlackHeader(9, 1, 72, 72, 1, 1)
		line := []byte{0x00, 0xFF, 0x00, 0x7F}
		data := pwgTestStream(append(h, line...))
		pdf, pages, err := Convert(data)
		if err != nil || pages != 1 {
			t.Fatalf("Convert: pages=%d err=%v", pages, err)
		}
		pwgTestCheckGrayPDF(t, pdf, 9, 1, bytes.Repeat([]byte{0xFF}, 9))
	})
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
		{"declared too many pages", with(func(o *pwgTestHeaderOpts) { o.totalPages = protocol.MaxPages + 1 })},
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

func TestConvertHostileGrayInputsFixture(t *testing.T) {
	hdr := func(o pwgTestHeaderOpts) []byte {
		return pwgTestStream(pwgTestBuildHeader(o))
	}
	sgrayBase := pwgTestHeaderOpts{
		magic:        "PwgRaster",
		colorSpace:   colorSpaceSgray,
		width:        1,
		height:       1,
		resX:         72,
		resY:         72,
		bytesPerLine: 1,
		totalPages:   1,
		bitsPerColor: 8,
		bitsPerPixel: 8,
		numColors:    1,
	}
	black8Base := sgrayBase
	black8Base.colorSpace = colorSpaceBlack
	black1Base := pwgTestHeaderOpts{
		magic:        "PwgRaster",
		colorSpace:   colorSpaceBlack,
		width:        9,
		height:       1,
		resX:         72,
		resY:         72,
		bytesPerLine: 2,
		totalPages:   1,
		bitsPerColor: 1,
		bitsPerPixel: 1,
		numColors:    1,
	}
	with := func(base pwgTestHeaderOpts, change func(*pwgTestHeaderOpts)) []byte {
		o := base
		change(&o)
		return hdr(o)
	}
	cases := []struct {
		name string
		data []byte
		want error
	}{
		{"sgray bits per color 16", with(sgrayBase, func(o *pwgTestHeaderOpts) { o.bitsPerColor = 16 }), errBits},
		{"sgray bits per color 1", with(sgrayBase, func(o *pwgTestHeaderOpts) {
			o.bitsPerColor = 1
			o.bitsPerPixel = 1
		}), errBits},
		{"sgray bits per pixel 24", with(sgrayBase, func(o *pwgTestHeaderOpts) { o.bitsPerPixel = 24 }), errLayout},
		{"sgray num colors 3", with(sgrayBase, func(o *pwgTestHeaderOpts) { o.numColors = 3 }), errLayout},
		{"sgray color order 1", with(sgrayBase, func(o *pwgTestHeaderOpts) { o.colorOrder = 1 }), errLayout},
		{"sgray bytes per line zero", with(sgrayBase, func(o *pwgTestHeaderOpts) { o.bytesPerLine = 0 }), errBytesPerLine},
		{"sgray bytes per line too small", with(sgrayBase, func(o *pwgTestHeaderOpts) {
			o.width = 2
			o.bytesPerLine = 1
		}), errBytesPerLine},
		{"sgray bytes per line huge", with(sgrayBase, func(o *pwgTestHeaderOpts) { o.bytesPerLine = 0xFFFFFFFF }), errBytesPerLine},
		{"black 8 bits per color 2", with(black8Base, func(o *pwgTestHeaderOpts) { o.bitsPerColor = 2 }), errBits},
		{"black 8 bits per color 16", with(black8Base, func(o *pwgTestHeaderOpts) {
			o.bitsPerColor = 16
			o.bitsPerPixel = 16
		}), errBits},
		{"black 8 bits per pixel 1", with(black8Base, func(o *pwgTestHeaderOpts) { o.bitsPerPixel = 1 }), errLayout},
		{"black 8 bits per pixel 32", with(black8Base, func(o *pwgTestHeaderOpts) { o.bitsPerPixel = 32 }), errLayout},
		{"black 8 num colors 3", with(black8Base, func(o *pwgTestHeaderOpts) { o.numColors = 3 }), errLayout},
		{"black 8 color order 1", with(black8Base, func(o *pwgTestHeaderOpts) { o.colorOrder = 1 }), errLayout},
		{"black 8 bytes per line zero", with(black8Base, func(o *pwgTestHeaderOpts) { o.bytesPerLine = 0 }), errBytesPerLine},
		{"black 8 bytes per line too small", with(black8Base, func(o *pwgTestHeaderOpts) {
			o.width = 2
			o.bytesPerLine = 1
		}), errBytesPerLine},
		{"black 1 bits per color 0", with(black1Base, func(o *pwgTestHeaderOpts) { o.bitsPerColor = 0 }), errBits},
		{"black 1 bits per color 2", with(black1Base, func(o *pwgTestHeaderOpts) { o.bitsPerColor = 2 }), errBits},
		{"black 1 bits per pixel 8", with(black1Base, func(o *pwgTestHeaderOpts) { o.bitsPerPixel = 8 }), errLayout},
		{"black 1 num colors 4", with(black1Base, func(o *pwgTestHeaderOpts) { o.numColors = 4 }), errLayout},
		{"black 1 color order 1", with(black1Base, func(o *pwgTestHeaderOpts) { o.colorOrder = 1 }), errLayout},
		{"black 1 bytes per line zero", with(black1Base, func(o *pwgTestHeaderOpts) { o.bytesPerLine = 0 }), errBytesPerLine},
		{"black 1 bytes per line too small", with(black1Base, func(o *pwgTestHeaderOpts) {
			o.width = 17
			o.bytesPerLine = 2
		}), errBytesPerLine},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := Convert(tc.data); !errors.Is(err, tc.want) {
				t.Fatalf("Convert error = %v, want %v", err, tc.want)
			}
			if _, err := CountPages(tc.data); !errors.Is(err, tc.want) {
				t.Fatalf("CountPages error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestConvertPageLimitFixture(t *testing.T) {
	// The page limit is the shared protocol.MaxPages constant, the same cap
	// the web upload path applies through protocol.CountPages. A stream with
	// protocol.MaxPages pages is not feasible to build here, so the stream-side
	// pages >= protocol.MaxPages safety bound is covered by the same constant;
	// these cases exercise the header boundary.
	atLimit := pwgTestTinySRGBPage(protocol.MaxPages)
	if _, _, err := Convert(pwgTestStream(atLimit)); !errors.Is(err, errPageCount) {
		t.Fatalf("Convert at declared page limit: got %v, want page count mismatch", err)
	}
	if _, err := CountPages(pwgTestStream(atLimit)); !errors.Is(err, errPageCount) {
		t.Fatalf("CountPages at declared page limit: got %v, want page count mismatch", err)
	}
	overLimit := pwgTestTinySRGBPage(protocol.MaxPages + 1)
	if _, _, err := Convert(pwgTestStream(overLimit)); !errors.Is(err, errTooManyPages) {
		t.Fatalf("Convert over page limit: got %v, want too many pages", err)
	}
	if _, err := CountPages(pwgTestStream(overLimit)); !errors.Is(err, errTooManyPages) {
		t.Fatalf("CountPages over page limit: got %v, want too many pages", err)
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
