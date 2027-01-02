// Package pwgraster converts PWG Raster (PWG 5102.4) print streams to PDF.
//
// It supports the page bitmap layouts of PWG 5102.4 Table 12 (page 30) that
// IPP Everywhere clients send: 8-bit DeviceCMYK (color space 6), 8-bit sRGB
// (color space 19), 8-bit sGray (color space 18, DeviceGray), 8-bit Device
// black (color space 3, ink) and 1-bit Device black (color space 3, packed
// rows, ink). Gray and black pages are written as 8-bit DeviceGray PDF images.
package pwgraster

import (
	"encoding/binary"
	"errors"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const (
	syncWord       = 0x52615332 // "RaS2"
	pageHeaderSize = 1796

	maxWidth         = 20000
	maxHeight        = 20000
	maxPixelsPerPage = 80_000_000
	maxBytesPerLine  = 1 << 20
	maxResolution    = 100000
	maxOutputBytes   = 256 << 20

	// ColorSpaceEnum values from PWG 5102.4 Table 3 (page 15).
	colorSpaceBlack = 3
	colorSpaceCMYK  = 6
	colorSpaceSgray = 18
	colorSpaceSRGB  = 19
)

var (
	errBadSync        = errors.New("pwgraster: missing or bad RaS2 sync word")
	errTruncated      = errors.New("pwgraster: input is truncated")
	errNoPages        = errors.New("pwgraster: input has no pages")
	errPageHeader     = errors.New("pwgraster: invalid page header")
	errColorSpace     = errors.New("pwgraster: unsupported color space")
	errBits           = errors.New("pwgraster: unsupported bits per color")
	errLayout         = errors.New("pwgraster: unsupported pixel layout")
	errPageSize       = errors.New("pwgraster: invalid page dimensions")
	errResolution     = errors.New("pwgraster: invalid resolution")
	errBytesPerLine   = errors.New("pwgraster: invalid bytes per line")
	errLineOverflow   = errors.New("pwgraster: decoded line is too long")
	errTooManyLines   = errors.New("pwgraster: too many lines for page height")
	errTooManyPages   = errors.New("pwgraster: too many pages")
	errPageCount      = errors.New("pwgraster: page count does not match total page count")
	errOutputTooLarge = errors.New("pwgraster: output exceeds size limit")
)

// pageHeader is the validated part of a 1796-octet PWG Raster page header.
type pageHeader struct {
	width        int
	height       int
	resX         int
	resY         int
	bytesPerLine int
	pixelBytes   int
	rowBytes     int
	bitsPerColor int
	colorSpace   uint32
	totalPages   uint32
}

// parsePageHeader validates one page header. Field offsets follow PWG 5102.4
// Table 1. Reserved and informational fields are ignored.
func parsePageHeader(b []byte) (pageHeader, error) {
	var h pageHeader
	if len(b) < pageHeaderSize {
		return h, errTruncated
	}
	if string(b[:9]) != "PwgRaster" || b[9] != 0 {
		return h, errPageHeader
	}
	u32 := func(off int) uint32 {
		return binary.BigEndian.Uint32(b[off : off+4])
	}
	resX := u32(276)
	resY := u32(280)
	width := u32(372)
	height := u32(376)
	bitsPerColor := u32(384)
	bitsPerPixel := u32(388)
	bytesPerLine := u32(392)
	colorOrder := u32(396)
	colorSpace := u32(400)
	numColors := u32(420)
	totalPages := u32(452)

	var pixelBytes int
	var wantBitsPerColor, wantBitsPerPixel, wantColors uint32
	switch colorSpace {
	case colorSpaceCMYK:
		wantBitsPerColor = 8
		pixelBytes = 4
		wantBitsPerPixel = 32
		wantColors = 4
	case colorSpaceSRGB:
		wantBitsPerColor = 8
		pixelBytes = 3
		wantBitsPerPixel = 24
		wantColors = 3
	case colorSpaceSgray:
		// sGray (color space 18): 8 bits, 1 color, 8 bpp, DeviceGray
		// semantics, 0 black and 255 white. PWG 5102.4 Table 3 page 15 and
		// Table 12 page 30.
		wantBitsPerColor = 8
		pixelBytes = 1
		wantBitsPerPixel = 8
		wantColors = 1
	case colorSpaceBlack:
		// Black (color space 3) is ink: 0 is no ink (white), max is black.
		// PWG 5102.4 section 4.3.2.10 page 20 and Table 12 page 30.
		switch bitsPerColor {
		case 8:
			pixelBytes = 1
			wantBitsPerPixel = 8
		case 1:
			// 1 bit per color: 8 pixels packed MSB first per octet; the
			// run-length unit is one packed octet. PWG 5102.4 section 4.4
			// page 23 and section 4.4.1 page 24.
			pixelBytes = 1
			wantBitsPerPixel = 1
		default:
			return h, errBits
		}
		wantBitsPerColor = bitsPerColor
		wantColors = 1
	default:
		return h, errColorSpace
	}
	if bitsPerColor != wantBitsPerColor {
		return h, errBits
	}
	// Color order 0 is the only defined value (chunky pixels, PWG 5102.4
	// Table 2 page 15). Zero means the producer left the optional consistency
	// fields unset; any other value must match the color space exactly.
	if colorOrder != 0 {
		return h, errLayout
	}
	if bitsPerPixel != 0 && bitsPerPixel != wantBitsPerPixel {
		return h, errLayout
	}
	if numColors != 0 && numColors != wantColors {
		return h, errLayout
	}
	if width == 0 || height == 0 || width > maxWidth || height > maxHeight {
		return h, errPageSize
	}
	if int64(width)*int64(height) > maxPixelsPerPage {
		return h, errPageSize
	}
	if resX == 0 || resY == 0 || resX > maxResolution || resY > maxResolution {
		return h, errResolution
	}
	// BytesPerLine is the minimum line size from PWG 5102.4 section 4.3.2.6
	// page 19: TRUNCATE((BitsPerPixel * Width + 7) / 8). For 1-bit black that
	// is one packed octet per 8 pixels; for the 8-bit spaces it is one octet
	// per color component. Larger lines are padding, which the decoder
	// ignores; the line must still align to the run-length unit.
	var rowBytes int64
	if colorSpace == colorSpaceBlack && bitsPerColor == 1 {
		rowBytes = (int64(width) + 7) / 8
	} else {
		rowBytes = int64(width) * int64(pixelBytes)
	}
	required := rowBytes
	if int64(bytesPerLine) < required || int64(bytesPerLine) > maxBytesPerLine ||
		int64(bytesPerLine)%int64(pixelBytes) != 0 {
		return h, errBytesPerLine
	}
	if totalPages > uint32(protocol.MaxPages) {
		return h, errTooManyPages
	}
	return pageHeader{
		width:        int(width),
		height:       int(height),
		resX:         int(resX),
		resY:         int(resY),
		bytesPerLine: int(bytesPerLine),
		pixelBytes:   pixelBytes,
		rowBytes:     int(rowBytes),
		bitsPerColor: int(bitsPerColor),
		colorSpace:   colorSpace,
		totalPages:   totalPages,
	}, nil
}

// rasterReader walks the page headers and line data of a raster stream.
type rasterReader struct {
	data []byte
	pos  int
}

// readLine reads one encoded line: the line repeat count followed by the
// PackBits-like run-length data. The decoded bytes are written to line, which
// must have the page's BytesPerLine length. It returns the repeat count
// (1..256). A zero-length line consumes only the repeat count.
func (r *rasterReader) readLine(h pageHeader, line []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, errTruncated
	}
	repeat := int(r.data[r.pos]) + 1
	r.pos++
	pb := h.pixelBytes
	filled := 0
	for filled < len(line) {
		if r.pos >= len(r.data) {
			return 0, errTruncated
		}
		ctrl := r.data[r.pos]
		r.pos++
		if ctrl == 128 {
			// Clear the rest of the line: white for sRGB and sGray, no ink
			// for CMYK and black. For 1-bit black, zero octets carry no ink
			// bits and also clear to white.
			fill := byte(0x00)
			if h.colorSpace == colorSpaceSRGB || h.colorSpace == colorSpaceSgray {
				fill = 0xFF
			}
			for i := filled; i < len(line); i++ {
				line[i] = fill
			}
			filled = len(line)
		} else if ctrl < 128 {
			// 1..128 repeated pixels, followed by one pixel value.
			count := int(ctrl) + 1
			if r.pos+pb > len(r.data) {
				return 0, errTruncated
			}
			pixel := r.data[r.pos : r.pos+pb]
			r.pos += pb
			if count > (len(line)-filled)/pb {
				return 0, errLineOverflow
			}
			for i := 0; i < count; i++ {
				copy(line[filled:filled+pb], pixel)
				filled += pb
			}
		} else {
			// 2..128 literal pixels, followed by the pixel values.
			count := 257 - int(ctrl)
			n := count * pb
			if n > len(r.data)-r.pos {
				return 0, errTruncated
			}
			if n > len(line)-filled {
				return 0, errLineOverflow
			}
			copy(line[filled:filled+n], r.data[r.pos:r.pos+n])
			r.pos += n
			filled += n
		}
	}
	return repeat, nil
}

// pageWriter receives the decoded rows of each page.
type pageWriter interface {
	begin(h pageHeader) error
	row(row []byte) error
	end(h pageHeader) error
}

type nopWriter struct{}

func (nopWriter) begin(pageHeader) error { return nil }
func (nopWriter) row([]byte) error       { return nil }
func (nopWriter) end(pageHeader) error   { return nil }

// CountPages counts the pages in a PWG Raster stream without building a PDF.
func CountPages(data []byte) (int, error) {
	return scanPages(data, nopWriter{})
}

// scanPages validates and decodes a whole raster stream, feeding each page to
// w. It rejects malformed, truncated or over-limit input with a plain error.
func scanPages(data []byte, w pageWriter) (int, error) {
	if len(data) < 4 || binary.BigEndian.Uint32(data[:4]) != syncWord {
		return 0, errBadSync
	}
	r := rasterReader{data: data, pos: 4}
	pages := 0
	declared := uint32(0)
	for r.pos < len(r.data) {
		if pages >= protocol.MaxPages {
			return 0, errTooManyPages
		}
		if len(r.data)-r.pos < pageHeaderSize {
			return 0, errTruncated
		}
		h, err := parsePageHeader(r.data[r.pos : r.pos+pageHeaderSize])
		if err != nil {
			return 0, err
		}
		r.pos += pageHeaderSize
		if h.totalPages != 0 {
			if declared == 0 {
				declared = h.totalPages
			} else if declared != h.totalPages {
				return 0, errPageCount
			}
		}
		if err := w.begin(h); err != nil {
			return 0, err
		}
		line := make([]byte, h.bytesPerLine)
		rows := 0
		for rows < h.height {
			repeat, err := r.readLine(h, line)
			if err != nil {
				return 0, err
			}
			if repeat > h.height-rows {
				return 0, errTooManyLines
			}
			row := line[:h.rowBytes]
			for i := 0; i < repeat; i++ {
				if err := w.row(row); err != nil {
					return 0, err
				}
			}
			rows += repeat
		}
		if err := w.end(h); err != nil {
			return 0, err
		}
		pages++
	}
	if pages == 0 {
		return 0, errNoPages
	}
	if declared != 0 && int(declared) != pages {
		return 0, errPageCount
	}
	return pages, nil
}
