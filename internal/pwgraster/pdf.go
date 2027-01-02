package pwgraster

import (
	"compress/zlib"
	"fmt"
	"math"
	"strconv"
)

// pdfBuilder collects the PDF output and refuses to grow past limit.
type pdfBuilder struct {
	buf   []byte
	limit int
	err   error
}

func newPDFBuilder(limit int) *pdfBuilder {
	cap0 := 4096
	if cap0 > limit {
		cap0 = limit
	}
	if cap0 < 0 {
		cap0 = 0
	}
	return &pdfBuilder{buf: make([]byte, 0, cap0), limit: limit}
}

func (b *pdfBuilder) len() int { return len(b.buf) }

func (b *pdfBuilder) appendBytes(p []byte) {
	if b.err != nil {
		return
	}
	if len(b.buf)+len(p) > b.limit {
		b.err = errOutputTooLarge
		return
	}
	need := len(b.buf) + len(p)
	if need > cap(b.buf) {
		newCap := cap(b.buf) * 2
		if newCap < need {
			newCap = need
		}
		if newCap > b.limit {
			newCap = b.limit
		}
		nb := make([]byte, len(b.buf), newCap)
		copy(nb, b.buf)
		b.buf = nb
	}
	b.buf = append(b.buf, p...)
}

func (b *pdfBuilder) writeString(s string) {
	b.appendBytes([]byte(s))
}

// Write implements io.Writer so compress/zlib streams straight into the PDF.
func (b *pdfBuilder) Write(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	if len(b.buf)+len(p) > b.limit {
		b.err = errOutputTooLarge
		return 0, b.err
	}
	b.appendBytes(p)
	if b.err != nil {
		return 0, b.err
	}
	return len(p), nil
}

// formatPoints rounds a point value to 0.0001 pt and formats it without an
// exponent, which PDF real numbers do not allow.
func formatPoints(v float64) string {
	r := math.Round(v*10000) / 10000
	if r <= 0 {
		r = v
	}
	return strconv.FormatFloat(r, 'f', -1, 64)
}

func pagePoints(pixels, dpi int) string {
	return formatPoints(float64(pixels) * 72 / float64(dpi))
}

// pdfDoc tracks object offsets for the classic xref table.
type pdfDoc struct {
	b       *pdfBuilder
	offsets []int
}

func (d *pdfDoc) setOffset(num, off int) {
	for len(d.offsets) <= num {
		d.offsets = append(d.offsets, 0)
	}
	d.offsets[num] = off
}

// Convert converts a PWG Raster stream to a deterministic PDF 1.4 document
// with one page per raster page. It returns the PDF bytes and the page count.
func Convert(data []byte) (pdf []byte, pages int, err error) {
	return convert(data, maxOutputBytes)
}

func convert(data []byte, limit int) ([]byte, int, error) {
	if limit <= 0 {
		return nil, 0, errOutputTooLarge
	}
	b := newPDFBuilder(limit)
	b.writeString("%PDF-1.4\n%\xE2\xE3\xCF\xD3\n")
	doc := &pdfDoc{b: b}

	// Object 1: catalog. Object 2 (the page tree) is written after the pages
	// so its /Count and /Kids are known from the stream itself.
	doc.setOffset(1, b.len())
	b.writeString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	if b.err != nil {
		return nil, 0, b.err
	}

	w := &pdfPageWriter{doc: doc}
	pages, err := scanPages(data, w)
	if err != nil {
		return nil, 0, err
	}
	if b.err != nil {
		return nil, 0, b.err
	}

	doc.setOffset(2, b.len())
	b.writeString("2 0 obj\n<< /Type /Pages /Kids [")
	for i := 0; i < pages; i++ {
		if i > 0 {
			b.writeString(" ")
		}
		b.writeString(strconv.Itoa(3 + 3*i))
		b.writeString(" 0 R")
	}
	b.writeString("] /Count ")
	b.writeString(strconv.Itoa(pages))
	b.writeString(" >>\nendobj\n")
	if b.err != nil {
		return nil, 0, b.err
	}

	xrefOff := b.len()
	size := 3 + 3*pages
	b.writeString("xref\n0 ")
	b.writeString(strconv.Itoa(size))
	b.writeString("\n0000000000 65535 f \n")
	for num := 1; num < size; num++ {
		off := 0
		if num < len(doc.offsets) {
			off = doc.offsets[num]
		}
		b.writeString(fmt.Sprintf("%010d 00000 n \n", off))
	}
	b.writeString("trailer\n<< /Size ")
	b.writeString(strconv.Itoa(size))
	b.writeString(" /Root 1 0 R >>\nstartxref\n")
	b.writeString(strconv.Itoa(xrefOff))
	b.writeString("\n%%EOF")
	if b.err != nil {
		return nil, 0, b.err
	}
	return b.buf, pages, nil
}

// pdfPageWriter emits one Page object, one Image XObject and one content
// stream per raster page. The image stream is compressed directly into the
// PDF buffer with a fixed-width length placeholder that is patched on close.
type pdfPageWriter struct {
	doc         *pdfDoc
	pageIdx     int
	h           pageHeader
	grayRow     []byte
	zw          *zlib.Writer
	lenStart    int
	streamStart int
}

func (w *pdfPageWriter) begin(h pageHeader) error {
	b := w.doc.b
	pageIdx := w.pageIdx
	w.pageIdx++
	w.h = h
	w.grayRow = nil
	if h.colorSpace == colorSpaceBlack {
		w.grayRow = make([]byte, h.width)
	}

	pageNum := 3 + 3*pageIdx
	imageNum := pageNum + 1
	contentNum := pageNum + 2
	wpt := pagePoints(h.width, h.resX)
	hpt := pagePoints(h.height, h.resY)

	w.doc.setOffset(pageNum, b.len())
	b.writeString(strconv.Itoa(pageNum))
	b.writeString(" 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 ")
	b.writeString(wpt)
	b.writeString(" ")
	b.writeString(hpt)
	b.writeString("] /Resources << /XObject << /Im0 ")
	b.writeString(strconv.Itoa(imageNum))
	b.writeString(" 0 R >> >> /Contents ")
	b.writeString(strconv.Itoa(contentNum))
	b.writeString(" 0 R >>\nendobj\n")
	if b.err != nil {
		return b.err
	}

	w.doc.setOffset(imageNum, b.len())
	b.writeString(strconv.Itoa(imageNum))
	b.writeString(" 0 obj\n<< /Type /XObject /Subtype /Image /Width ")
	b.writeString(strconv.Itoa(h.width))
	b.writeString(" /Height ")
	b.writeString(strconv.Itoa(h.height))
	b.writeString(" /ColorSpace /")
	switch h.colorSpace {
	case colorSpaceCMYK:
		b.writeString("DeviceCMYK")
	case colorSpaceSRGB:
		b.writeString("DeviceRGB")
	default:
		// sGray (18) and Device black (3) are both DeviceGray in the PDF.
		b.writeString("DeviceGray")
	}
	b.writeString(" /BitsPerComponent 8 /Filter /FlateDecode /Length ")
	if b.err != nil {
		return b.err
	}
	w.lenStart = b.len()
	b.writeString("            ") // 12-byte right-aligned length placeholder
	b.writeString(" >>\nstream\n")
	if b.err != nil {
		return b.err
	}
	w.streamStart = b.len()
	w.zw = zlib.NewWriter(b)
	return nil
}

func (w *pdfPageWriter) row(row []byte) error {
	if w.zw == nil {
		return errOutputTooLarge
	}
	out := row
	switch {
	case w.h.colorSpace == colorSpaceSgray:
		// 8-bit DeviceGray: 0 is black and 255 is white, already PDF order.
	case w.h.colorSpace == colorSpaceBlack && w.h.bitsPerColor == 8:
		// Ink 0 is white and 255 is black; DeviceGray is the reverse.
		out = w.grayRow
		for i := 0; i < w.h.width; i++ {
			out[i] = 255 - row[i]
		}
	case w.h.colorSpace == colorSpaceBlack && w.h.bitsPerColor == 1:
		// Packed ink bits, MSB first: 0 is no ink (white), 1 is black.
		// Bits past width are padding and are ignored.
		out = w.grayRow
		for x := 0; x < w.h.width; x++ {
			if row[x>>3]&(1<<uint(7-(x&7))) != 0 {
				out[x] = 0x00
			} else {
				out[x] = 0xFF
			}
		}
	}
	if _, err := w.zw.Write(out); err != nil {
		if w.doc.b.err != nil {
			return w.doc.b.err
		}
		return err
	}
	return nil
}

func (w *pdfPageWriter) end(h pageHeader) error {
	b := w.doc.b
	if w.zw == nil {
		return errOutputTooLarge
	}
	zw := w.zw
	w.zw = nil
	if err := zw.Close(); err != nil {
		if b.err != nil {
			return b.err
		}
		return err
	}
	if b.err != nil {
		return b.err
	}
	streamLen := b.len() - w.streamStart
	digits := strconv.Itoa(streamLen)
	if len(digits) > 12 || w.lenStart < 0 || w.lenStart+12 > len(b.buf) {
		return errOutputTooLarge
	}
	start := w.lenStart
	for i := 0; i < 12-len(digits); i++ {
		b.buf[start+i] = ' '
	}
	copy(b.buf[start+12-len(digits):start+12], digits)
	b.writeString("\nendstream\nendobj\n")
	if b.err != nil {
		return b.err
	}

	pageIdx := w.pageIdx - 1
	contentNum := 3 + 3*pageIdx + 2
	content := "q\n" + pagePoints(h.width, h.resX) + " 0 0 " + pagePoints(h.height, h.resY) + " 0 0 cm\n/Im0 Do\nQ\n"
	w.doc.setOffset(contentNum, b.len())
	b.writeString(strconv.Itoa(contentNum))
	b.writeString(" 0 obj\n<< /Length ")
	b.writeString(strconv.Itoa(len(content)))
	b.writeString(" >>\nstream\n")
	b.writeString(content)
	b.writeString("\nendstream\nendobj\n")
	if b.err != nil {
		return b.err
	}
	return nil
}
