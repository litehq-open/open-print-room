package protocol

import (
	"bytes"
	"compress/zlib"
	"errors"
	"io"
	"strconv"
	"time"
)

// Errors returned by CountPages.
var (
	// ErrLocked means the PDF has an /Encrypt entry (password or locked).
	ErrLocked = errors.New("pdf is locked")
	// ErrUnreadable means the PDF cannot be parsed or has no usable page tree.
	ErrUnreadable = errors.New("pdf cannot be read")
)

// errPDFCycle marks a loop in the page tree. It is not allowed to fall back
// to a declared /Count.
var errPDFCycle = errors.New("pdf page tree cycle")

const (
	// MaxPages is the page limit shared by PDF counting (the web upload path)
	// and the PWG Raster converter. It is the only page cap in both.
	MaxPages = 1 << 20

	maxPDFNesting     = 64
	maxPDFStreamBytes = 128 << 20
	maxPDFObjects     = 1 << 24
	maxPDFTreeNodes   = 2 * MaxPages
	maxPDFMemory      = 64 << 20
	maxPDFTime        = 5 * time.Second
	// xrefEntryCost is the memory charged for one xref map entry, including
	// map growth. It keeps a hostile xref stream inside maxPDFMemory.
	xrefEntryCost = 128
)

// CountPages counts the pages of a PDF from the PDF itself: classic xref
// tables, PDF 1.5 xref streams and object streams, with Flate-compressed
// streams. It never guesses a number. A PDF with /Encrypt returns ErrLocked;
// anything that cannot be parsed returns ErrUnreadable.
func CountPages(pdf []byte) (int, error) {
	if len(pdf) == 0 {
		return 0, ErrUnreadable
	}
	headLen := len(pdf)
	if headLen > 1024 {
		headLen = 1024
	}
	if !bytes.Contains(pdf[:headLen], []byte("%PDF-")) {
		return 0, ErrUnreadable
	}
	p := &pdfParser{
		data:          pdf,
		xref:          make(map[int]xrefEntry),
		objCache:      make(map[int]pdfValue),
		objLoading:    make(map[int]bool),
		objStmData:    make(map[int][]byte),
		objStmOffsets: make(map[int]map[int]int),
		objStmIndexes: make(map[int][]int),
		xrefSeen:      make(map[int64]bool),
		deadline:      time.Now().Add(maxPDFTime),
		memLimit:      maxPDFMemory,
	}
	start, err := p.findStartXref()
	if err != nil {
		return 0, ErrUnreadable
	}
	if err := p.loadXref(start); err != nil {
		if errors.Is(err, ErrLocked) {
			return 0, ErrLocked
		}
		return 0, ErrUnreadable
	}
	if !p.hasRoot {
		return 0, ErrUnreadable
	}
	n, err := p.pageCount()
	if err != nil || n <= 0 {
		return 0, ErrUnreadable
	}
	return n, nil
}

type pdfValue interface{}

type (
	pdfName   string
	pdfString []byte
	pdfNumber float64
	pdfBool   bool
	pdfNull   struct{}
)

type pdfRef struct {
	num int
	gen int
}

type pdfArray []pdfValue

type pdfDict map[string]pdfValue

type pdfStream struct {
	dict pdfDict
	data []byte
}

type xrefEntry struct {
	typ      byte // 0 free, 1 at offset, 2 in object stream
	offset   int64
	gen      int
	stmNum   int
	stmIndex int
}

type pdfParser struct {
	data          []byte
	xref          map[int]xrefEntry
	trailerRoot   pdfValue
	hasRoot       bool
	objCache      map[int]pdfValue
	objLoading    map[int]bool
	objStmData    map[int][]byte
	objStmOffsets map[int]map[int]int
	objStmIndexes map[int][]int
	xrefSeen      map[int64]bool
	deadline      time.Time
	memUsed       int64
	memLimit      int64
	ticks         int
	pageNodes     int
}

// charge adds n bytes to the call's memory budget and fails once the budget
// is used up.
func (p *pdfParser) charge(n int64) error {
	if n < 0 || p.memUsed > p.memLimit-n {
		return ErrUnreadable
	}
	p.memUsed += n
	return nil
}

// chargeGrow charges twice the capacity growth of a slice built with append,
// so the budget also covers the old arrays that append leaves behind.
func (p *pdfParser) chargeGrow(charged *int64, capacity int) error {
	if int64(capacity) <= *charged {
		return nil
	}
	delta := int64(capacity) - *charged
	if err := p.charge(delta * 2); err != nil {
		return err
	}
	*charged = int64(capacity)
	return nil
}

func (p *pdfParser) checkDeadline() error {
	if time.Now().After(p.deadline) {
		return ErrUnreadable
	}
	return nil
}

// tick checks the call deadline every 1024 ticks so long loops stop in time.
func (p *pdfParser) tick() error {
	p.ticks++
	if p.ticks&1023 == 0 {
		return p.checkDeadline()
	}
	return nil
}

func isPDFWhitespace(b byte) bool {
	switch b {
	case 0, '\t', '\n', '\f', '\r', ' ':
		return true
	}
	return false
}

func isPDFDelimiter(b byte) bool {
	switch b {
	case '(', ')', '<', '>', '[', ']', '{', '}', '/', '%':
		return true
	}
	return false
}

// maxPDFCommentChunk bounds each step of a comment scan. A comment runs to the
// next CR or LF, or to the end of the data (ISO 32000-1 7.2.3); scanning in
// chunks keeps a long comment linear and lets the call deadline be checked.
const maxPDFCommentChunk = 64 << 10

// skipWS skips PDF whitespace and comments. p may be nil when no deadline
// applies. A comment longer than maxPDFCommentChunk is scanned to its real end
// of line in bounded chunks; only a comment that reaches the end of the data
// with no CR or LF consumes the rest of the input.
func skipWS(data []byte, pos int, p *pdfParser) int {
	for pos < len(data) {
		b := data[pos]
		if isPDFWhitespace(b) {
			pos++
			continue
		}
		if b == '%' {
			for {
				limit := pos + maxPDFCommentChunk
				if limit > len(data) {
					limit = len(data)
				}
				rel := bytes.IndexByte(data[pos:limit], '\n')
				if cr := bytes.IndexByte(data[pos:limit], '\r'); cr >= 0 && (rel < 0 || cr < rel) {
					rel = cr
				}
				if rel >= 0 {
					pos += rel
					break
				}
				pos = limit
				if pos >= len(data) {
					return len(data)
				}
				if p != nil {
					if err := p.checkDeadline(); err != nil {
						return len(data)
					}
				}
			}
			continue
		}
		break
	}
	return pos
}

func hexVal(b byte) int {
	switch {
	case b >= '0' && b <= '9':
		return int(b - '0')
	case b >= 'a' && b <= 'f':
		return int(b-'a') + 10
	case b >= 'A' && b <= 'F':
		return int(b-'A') + 10
	}
	return -1
}

// parseSignedInt reads an integer token and returns its value and the
// position just after it. The token must be followed by whitespace, a
// delimiter or the end of the data. Digits are parsed in place, without
// copying the token, so a long number cannot allocate.
func parseSignedInt(p *pdfParser, data []byte, pos int) (int64, int, bool) {
	pos = skipWS(data, pos, p)
	start := pos
	neg := false
	if pos < len(data) && (data[pos] == '+' || data[pos] == '-') {
		neg = data[pos] == '-'
		pos++
	}
	digits := pos
	var n uint64
	for pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
		if pos-digits >= 19 {
			return 0, start, false
		}
		n = n*10 + uint64(data[pos]-'0')
		pos++
	}
	if pos == digits {
		return 0, start, false
	}
	if pos < len(data) && !isPDFWhitespace(data[pos]) && !isPDFDelimiter(data[pos]) {
		return 0, start, false
	}
	const maxInt64 = int64(^uint64(0) >> 1)
	if neg {
		if n > uint64(maxInt64)+1 {
			return 0, start, false
		}
		if n == uint64(maxInt64)+1 {
			return -maxInt64 - 1, pos, true
		}
		return -int64(n), pos, true
	}
	if n > uint64(maxInt64) {
		return 0, start, false
	}
	return int64(n), pos, true
}

func (p *pdfParser) parseName(data []byte, pos int) (pdfName, int, error) {
	pos++ // '/'
	var b []byte
	var charged int64
	for pos < len(data) {
		if err := p.tick(); err != nil {
			return "", pos, err
		}
		c := data[pos]
		if isPDFWhitespace(c) || isPDFDelimiter(c) {
			break
		}
		if c == '#' && pos+2 < len(data) {
			h1 := hexVal(data[pos+1])
			h2 := hexVal(data[pos+2])
			if h1 >= 0 && h2 >= 0 {
				b = append(b, byte(h1<<4|h2))
				pos += 3
				if err := p.chargeGrow(&charged, cap(b)); err != nil {
					return "", pos, err
				}
				continue
			}
		}
		b = append(b, c)
		pos++
		if err := p.chargeGrow(&charged, cap(b)); err != nil {
			return "", pos, err
		}
	}
	if err := p.charge(int64(len(b))); err != nil {
		return "", pos, err
	}
	return pdfName(b), pos, nil
}

func (p *pdfParser) parseLiteralString(data []byte, pos int) (pdfString, int, error) {
	pos++ // '('
	depth := 1
	var b []byte
	var charged int64
	for pos < len(data) && depth > 0 {
		if err := p.tick(); err != nil {
			return nil, pos, err
		}
		c := data[pos]
		pos++
		switch c {
		case '(':
			depth++
			b = append(b, c)
		case ')':
			depth--
			if depth > 0 {
				b = append(b, c)
			}
		case '\\':
			if pos >= len(data) {
				return nil, pos, ErrUnreadable
			}
			e := data[pos]
			pos++
			switch e {
			case 'n':
				b = append(b, '\n')
			case 'r':
				b = append(b, '\r')
			case 't':
				b = append(b, '\t')
			case 'b':
				b = append(b, '\b')
			case 'f':
				b = append(b, '\f')
			case '(', ')', '\\':
				b = append(b, e)
			case '\r':
				if pos < len(data) && data[pos] == '\n' {
					pos++
				}
			case '\n':
				// line continuation
			default:
				if e >= '0' && e <= '7' {
					val := int(e - '0')
					for k := 0; k < 2 && pos < len(data) && data[pos] >= '0' && data[pos] <= '7'; k++ {
						val = val*8 + int(data[pos]-'0')
						pos++
					}
					b = append(b, byte(val))
				} else {
					b = append(b, e)
				}
			}
		default:
			b = append(b, c)
		}
		if err := p.chargeGrow(&charged, cap(b)); err != nil {
			return nil, pos, err
		}
	}
	if depth != 0 {
		return nil, pos, ErrUnreadable
	}
	return b, pos, nil
}

func (p *pdfParser) parseHexString(data []byte, pos int) (pdfString, int, error) {
	pos++ // '<'
	var digits []byte
	var charged int64
	for pos < len(data) && data[pos] != '>' {
		if err := p.tick(); err != nil {
			return nil, pos, err
		}
		c := data[pos]
		if !isPDFWhitespace(c) {
			if hexVal(c) < 0 {
				return nil, pos, ErrUnreadable
			}
			digits = append(digits, c)
			if err := p.chargeGrow(&charged, cap(digits)); err != nil {
				return nil, pos, err
			}
		}
		pos++
	}
	if pos >= len(data) {
		return nil, pos, ErrUnreadable
	}
	pos++ // '>'
	if len(digits)%2 == 1 {
		digits = append(digits, '0')
		if err := p.chargeGrow(&charged, cap(digits)); err != nil {
			return nil, pos, err
		}
	}
	outLen := len(digits) / 2
	if err := p.charge(int64(outLen)); err != nil {
		return nil, pos, err
	}
	out := make([]byte, outLen)
	for i := 0; i < outLen; i++ {
		out[i] = byte(hexVal(digits[2*i])<<4 | hexVal(digits[2*i+1]))
	}
	return out, pos, nil
}

func (p *pdfParser) parsePDFValue(data []byte, pos int, depth int) (pdfValue, int, error) {
	if depth > maxPDFNesting {
		return nil, pos, ErrUnreadable
	}
	if err := p.tick(); err != nil {
		return nil, pos, err
	}
	if err := p.charge(16); err != nil {
		return nil, pos, err
	}
	pos = skipWS(data, pos, p)
	if pos >= len(data) {
		return nil, pos, ErrUnreadable
	}
	c := data[pos]
	switch {
	case c == '/':
		name, npos, err := p.parseName(data, pos)
		if err != nil {
			return nil, npos, err
		}
		return name, npos, nil
	case c == '(':
		s, npos, err := p.parseLiteralString(data, pos)
		if err != nil {
			return nil, npos, err
		}
		return s, npos, nil
	case c == '<':
		if pos+1 < len(data) && data[pos+1] == '<' {
			return p.parseDict(data, pos+2, depth+1)
		}
		s, npos, err := p.parseHexString(data, pos)
		if err != nil {
			return nil, npos, err
		}
		return s, npos, nil
	case c == '[':
		return p.parseArray(data, pos+1, depth+1)
	case c == '+', c == '-', c == '.', (c >= '0' && c <= '9'):
		return parseNumberOrRef(p, data, pos)
	default:
		start := pos
		for pos < len(data) && !isPDFWhitespace(data[pos]) && !isPDFDelimiter(data[pos]) {
			pos++
		}
		if pos == start {
			return nil, pos, ErrUnreadable
		}
		tok := data[start:pos]
		switch {
		case bytes.Equal(tok, []byte("true")):
			return pdfBool(true), pos, nil
		case bytes.Equal(tok, []byte("false")):
			return pdfBool(false), pos, nil
		case bytes.Equal(tok, []byte("null")):
			return pdfNull{}, pos, nil
		}
		return nil, pos, ErrUnreadable
	}
}

func (p *pdfParser) parseDict(data []byte, pos int, depth int) (pdfValue, int, error) {
	if err := p.charge(48); err != nil {
		return nil, pos, err
	}
	d := make(pdfDict)
	for {
		if err := p.tick(); err != nil {
			return nil, pos, err
		}
		pos = skipWS(data, pos, p)
		if pos >= len(data) {
			return nil, pos, ErrUnreadable
		}
		if pos+1 < len(data) && data[pos] == '>' && data[pos+1] == '>' {
			return d, pos + 2, nil
		}
		if data[pos] != '/' {
			return nil, pos, ErrUnreadable
		}
		key, npos, err := p.parseName(data, pos)
		if err != nil {
			return nil, npos, err
		}
		val, npos2, err := p.parsePDFValue(data, npos, depth)
		if err != nil {
			return nil, npos2, err
		}
		if err := p.charge(int64(len(key)) + 64); err != nil {
			return nil, npos2, err
		}
		d[string(key)] = val
		pos = npos2
	}
}

func (p *pdfParser) parseArray(data []byte, pos int, depth int) (pdfValue, int, error) {
	if err := p.charge(24); err != nil {
		return nil, pos, err
	}
	arr := make(pdfArray, 0)
	var charged int64
	for {
		if err := p.tick(); err != nil {
			return nil, pos, err
		}
		pos = skipWS(data, pos, p)
		if pos >= len(data) {
			return nil, pos, ErrUnreadable
		}
		if data[pos] == ']' {
			return arr, pos + 1, nil
		}
		val, npos, err := p.parsePDFValue(data, pos, depth)
		if err != nil {
			return nil, npos, err
		}
		arr = append(arr, val)
		if err := p.chargeGrow(&charged, cap(arr)*16); err != nil {
			return nil, npos, err
		}
		pos = npos
	}
}

// parseNumberOrRef parses a number or "num gen R" reference. Integers are
// parsed in place, without copying the token; a fractional token longer than
// maxPDFNumberBytes is refused rather than copied.
func parseNumberOrRef(p *pdfParser, data []byte, pos int) (pdfValue, int, error) {
	start := pos
	isInt := true
	neg := false
	if pos < len(data) && (data[pos] == '+' || data[pos] == '-') {
		neg = data[pos] == '-'
		pos++
	}
	digits := 0
	var n uint64
	overflow := false
	for pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
		if digits >= 19 {
			overflow = true
		} else {
			n = n*10 + uint64(data[pos]-'0')
		}
		pos++
		digits++
	}
	if pos < len(data) && data[pos] == '.' {
		isInt = false
		pos++
		for pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
			pos++
			digits++
		}
	}
	if digits == 0 {
		return nil, start, ErrUnreadable
	}
	if pos < len(data) && !isPDFWhitespace(data[pos]) && !isPDFDelimiter(data[pos]) {
		return nil, start, ErrUnreadable
	}
	if isInt {
		if overflow {
			return nil, start, ErrUnreadable
		}
		const maxInt64 = int64(^uint64(0) >> 1)
		var in int64
		if neg {
			if n > uint64(maxInt64)+1 {
				return nil, start, ErrUnreadable
			}
			if n == uint64(maxInt64)+1 {
				in = -maxInt64 - 1
			} else {
				in = -int64(n)
			}
		} else {
			if n > uint64(maxInt64) {
				return nil, start, ErrUnreadable
			}
			in = int64(n)
		}
		p2 := skipWS(data, pos, p)
		gen, n2, ok := parseSignedInt(p, data, p2)
		if ok && gen >= 0 {
			p3 := skipWS(data, n2, p)
			if p3 < len(data) && data[p3] == 'R' &&
				(p3+1 >= len(data) || isPDFWhitespace(data[p3+1]) || isPDFDelimiter(data[p3+1])) {
				if in >= 0 && in <= maxPDFObjects {
					return pdfRef{num: int(in), gen: int(gen)}, p3 + 1, nil
				}
			}
		}
		return pdfNumber(float64(in)), pos, nil
	}
	const maxPDFNumberBytes = 64
	if pos-start > maxPDFNumberBytes {
		return nil, start, ErrUnreadable
	}
	f, err := strconv.ParseFloat(string(data[start:pos]), 64)
	if err != nil {
		return nil, start, ErrUnreadable
	}
	return pdfNumber(f), pos, nil
}

func pdfInt(v pdfValue) (int, bool) {
	n, ok := v.(pdfNumber)
	if !ok {
		return 0, false
	}
	f := float64(n)
	if f != float64(int64(f)) {
		return 0, false
	}
	i := int64(f)
	if i < 0 || i > maxPDFObjects {
		return 0, false
	}
	return int(i), true
}

// pdfPageCount reads a page tree /Count. A huge declared count is refused.
func pdfPageCount(v pdfValue) (int, bool) {
	n, ok := pdfInt(v)
	if !ok || n <= 0 || n > MaxPages {
		return 0, false
	}
	return n, true
}

func pdfInt64(v pdfValue) (int64, bool) {
	n, ok := v.(pdfNumber)
	if !ok {
		return 0, false
	}
	f := float64(n)
	if f != float64(int64(f)) {
		return 0, false
	}
	return int64(f), true
}

// maxStartxrefCandidates bounds how many "startxref" markers are tried before
// giving up. A hostile file can repeat the marker so that each candidate runs
// a long comment scan; a cap keeps the whole search linear.
const maxStartxrefCandidates = 64

// findStartXref scans backwards for the last "startxref" that is followed by
// an in-range offset. It checks the call deadline on every iteration so a
// hostile file full of "startxref" markers cannot run past the time limit.
func (p *pdfParser) findStartXref() (int64, error) {
	data := p.data
	searchEnd := len(data)
	for checked := 0; checked < maxStartxrefCandidates; checked++ {
		if err := p.checkDeadline(); err != nil {
			return 0, err
		}
		idx := bytes.LastIndex(data[:searchEnd], []byte("startxref"))
		if idx < 0 {
			return 0, ErrUnreadable
		}
		pos := idx + len("startxref")
		off, _, ok := parseSignedInt(p, data, pos)
		if ok && off >= 0 && off < int64(len(data)) {
			return off, nil
		}
		searchEnd = idx
	}
	return 0, ErrUnreadable
}

func (p *pdfParser) addXrefEntry(num int, e xrefEntry) error {
	if num < 0 || num > maxPDFObjects {
		return nil
	}
	if _, exists := p.xref[num]; exists {
		return nil
	}
	if err := p.charge(xrefEntryCost); err != nil {
		return err
	}
	p.xref[num] = e
	return nil
}

func (p *pdfParser) loadXref(start int64) error {
	offset := start
	for steps := 0; ; steps++ {
		if steps > maxPDFNesting {
			return ErrUnreadable
		}
		if offset < 0 || offset >= int64(len(p.data)) {
			return ErrUnreadable
		}
		if p.xrefSeen[offset] {
			return ErrUnreadable
		}
		p.xrefSeen[offset] = true
		pos := skipWS(p.data, int(offset), p)
		if pos+4 <= len(p.data) && bytes.Equal(p.data[pos:pos+4], []byte("xref")) &&
			(pos+4 == len(p.data) || isPDFWhitespace(p.data[pos+4]) || isPDFDelimiter(p.data[pos+4])) {
			entries, trailer, err := p.parseClassicXref(pos)
			if err != nil {
				return err
			}
			if _, ok := trailer["Encrypt"]; ok {
				return ErrLocked
			}
			for num, e := range entries {
				if err := p.addXrefEntry(num, e); err != nil {
					return err
				}
			}
			if root, ok := trailer["Root"]; ok && !p.hasRoot {
				p.trailerRoot = root
				p.hasRoot = true
			}
			if stmOff, ok := pdfInt64(trailer["XRefStm"]); ok && stmOff >= 0 {
				if err := p.mergeXrefStream(stmOff); err != nil {
					return err
				}
			}
			prev, ok := pdfInt64(trailer["Prev"])
			if !ok {
				return nil
			}
			offset = prev
			continue
		}
		// PDF 1.5 xref stream.
		val, err := p.parseObjectAt(offset)
		if err != nil {
			return err
		}
		stm, ok := val.(pdfStream)
		if !ok {
			return ErrUnreadable
		}
		dict := stm.dict
		if t, ok := dict["Type"]; ok {
			name, ok := t.(pdfName)
			if !ok || string(name) != "XRef" {
				return ErrUnreadable
			}
		}
		if _, ok := dict["Encrypt"]; ok {
			return ErrLocked
		}
		if root, ok := dict["Root"]; ok && !p.hasRoot {
			p.trailerRoot = root
			p.hasRoot = true
		}
		entries, err := p.decodeXrefStream(stm)
		if err != nil {
			return err
		}
		for num, e := range entries {
			if err := p.addXrefEntry(num, e); err != nil {
				return err
			}
		}
		prev, ok := pdfInt64(dict["Prev"])
		if !ok {
			return nil
		}
		offset = prev
	}
}

// mergeXrefStream reads the hybrid /XRefStm entries without following /Prev.
// Classic table entries already added win unless they are free entries, which
// is how a classic table marks objects that live in an object stream.
func (p *pdfParser) mergeXrefStream(offset int64) error {
	if offset < 0 || offset >= int64(len(p.data)) {
		return ErrUnreadable
	}
	val, err := p.parseObjectAt(offset)
	if err != nil {
		return err
	}
	stm, ok := val.(pdfStream)
	if !ok {
		return ErrUnreadable
	}
	if _, ok := stm.dict["Encrypt"]; ok {
		return ErrLocked
	}
	if root, ok := stm.dict["Root"]; ok && !p.hasRoot {
		p.trailerRoot = root
		p.hasRoot = true
	}
	entries, err := p.decodeXrefStream(stm)
	if err != nil {
		return err
	}
	for num, e := range entries {
		if num < 0 || num > maxPDFObjects {
			continue
		}
		old, exists := p.xref[num]
		if exists && old.typ != 0 {
			continue
		}
		if !exists {
			if err := p.charge(xrefEntryCost); err != nil {
				return err
			}
		}
		p.xref[num] = e
	}
	return nil
}

func (p *pdfParser) parseClassicXref(pos int) (map[int]xrefEntry, pdfDict, error) {
	if err := p.charge(48); err != nil {
		return nil, nil, err
	}
	entries := make(map[int]xrefEntry)
	pos += 4 // "xref"
	for {
		if err := p.tick(); err != nil {
			return nil, nil, err
		}
		pos = skipWS(p.data, pos, p)
		if pos >= len(p.data) {
			return nil, nil, ErrUnreadable
		}
		if bytes.HasPrefix(p.data[pos:], []byte("trailer")) {
			after := pos + len("trailer")
			if after < len(p.data) && !isPDFWhitespace(p.data[after]) && !isPDFDelimiter(p.data[after]) {
				return nil, nil, ErrUnreadable
			}
			val, _, err := p.parsePDFValue(p.data, after, 0)
			if err != nil {
				return nil, nil, err
			}
			d, ok := val.(pdfDict)
			if !ok {
				return nil, nil, ErrUnreadable
			}
			return entries, d, nil
		}
		start, next, ok := parseSignedInt(p, p.data, pos)
		if !ok || start < 0 || start > maxPDFObjects {
			return nil, nil, ErrUnreadable
		}
		count, next2, ok := parseSignedInt(p, p.data, next)
		if !ok || count < 0 || count > maxPDFObjects {
			return nil, nil, ErrUnreadable
		}
		if count > 0 && start+count-1 > int64(maxPDFObjects) {
			return nil, nil, ErrUnreadable
		}
		// Each entry needs at least "0 0 n"; refuse a count that cannot fit.
		if count > int64(len(p.data)-next2)/4 {
			return nil, nil, ErrUnreadable
		}
		pos = next2
		for i := int64(0); i < count; i++ {
			if err := p.tick(); err != nil {
				return nil, nil, err
			}
			off, n1, ok := parseSignedInt(p, p.data, pos)
			if !ok || off < 0 {
				return nil, nil, ErrUnreadable
			}
			gen, n2, ok := parseSignedInt(p, p.data, n1)
			if !ok || gen < 0 || gen > 65535 {
				return nil, nil, ErrUnreadable
			}
			pos = skipWS(p.data, n2, p)
			if pos >= len(p.data) {
				return nil, nil, ErrUnreadable
			}
			kind := p.data[pos]
			pos++
			if kind != 'n' && kind != 'f' {
				return nil, nil, ErrUnreadable
			}
			if err := p.charge(xrefEntryCost); err != nil {
				return nil, nil, err
			}
			num := int(start + i)
			if kind == 'n' {
				entries[num] = xrefEntry{typ: 1, offset: off, gen: int(gen)}
			} else {
				entries[num] = xrefEntry{typ: 0}
			}
		}
	}
}

func (p *pdfParser) decodeXrefStream(stm pdfStream) (map[int]xrefEntry, error) {
	data, err := p.decodePDFStream(stm)
	if err != nil {
		return nil, err
	}
	wv, ok := stm.dict["W"]
	if !ok {
		return nil, ErrUnreadable
	}
	wArr, ok := wv.(pdfArray)
	if !ok || len(wArr) != 3 {
		return nil, ErrUnreadable
	}
	var w [3]int
	for i := 0; i < 3; i++ {
		n, ok := pdfInt(wArr[i])
		if !ok || n < 0 || n > 8 {
			return nil, ErrUnreadable
		}
		w[i] = n
	}
	rowSize := w[0] + w[1] + w[2]
	if rowSize <= 0 {
		return nil, ErrUnreadable
	}
	size, ok := pdfInt64(stm.dict["Size"])
	if !ok || size < 0 || size > maxPDFObjects {
		return nil, ErrUnreadable
	}
	type indexPair struct {
		start int64
		count int64
	}
	var index []indexPair
	if iv, ok := stm.dict["Index"]; ok {
		arr, ok := iv.(pdfArray)
		if !ok || len(arr)%2 != 0 {
			return nil, ErrUnreadable
		}
		for i := 0; i < len(arr); i += 2 {
			s, ok1 := pdfInt64(arr[i])
			c, ok2 := pdfInt64(arr[i+1])
			if !ok1 || !ok2 || s < 0 || s > int64(maxPDFObjects) || c < 0 || c > maxPDFObjects {
				return nil, ErrUnreadable
			}
			if c > 0 && c-1 > int64(maxPDFObjects)-s {
				return nil, ErrUnreadable
			}
			index = append(index, indexPair{start: s, count: c})
		}
	} else {
		index = append(index, indexPair{start: 0, count: size})
	}
	// Cap the number of rows against the real decoded data length, not only
	// maxPDFObjects, and against the call's memory budget before building a map.
	maxRows := int64(len(data) / rowSize)
	var totalRows int64
	for _, pair := range index {
		if pair.count > maxRows-totalRows {
			return nil, ErrUnreadable
		}
		totalRows += pair.count
	}
	if totalRows > int64(maxPDFObjects)+1 {
		return nil, ErrUnreadable
	}
	if err := p.charge(totalRows * xrefEntryCost); err != nil {
		return nil, err
	}
	entries := make(map[int]xrefEntry)
	pos := 0
	readField := func(row []byte, width int, off int) int64 {
		var v int64
		for k := 0; k < width; k++ {
			v = v<<8 | int64(row[off+k])
		}
		return v
	}
	for _, pair := range index {
		for i := int64(0); i < pair.count; i++ {
			if err := p.tick(); err != nil {
				return nil, err
			}
			if pos+rowSize > len(data) {
				return nil, ErrUnreadable
			}
			row := data[pos : pos+rowSize]
			pos += rowSize
			typ := int64(1)
			off := 0
			if w[0] > 0 {
				typ = readField(row, w[0], 0)
				off += w[0]
			}
			f2 := readField(row, w[1], off)
			off += w[1]
			f3 := readField(row, w[2], off)
			num := int(pair.start + i)
			if num < 0 || num > maxPDFObjects {
				return nil, ErrUnreadable
			}
			switch typ {
			case 0:
				entries[num] = xrefEntry{typ: 0}
			case 1:
				if f2 < 0 || f3 < 0 || f3 > 65535 {
					return nil, ErrUnreadable
				}
				entries[num] = xrefEntry{typ: 1, offset: f2, gen: int(f3)}
			case 2:
				if f2 < 0 || f2 > maxPDFObjects || f3 < 0 || f3 > maxPDFObjects {
					return nil, ErrUnreadable
				}
				entries[num] = xrefEntry{typ: 2, stmNum: int(f2), stmIndex: int(f3)}
			default:
				return nil, ErrUnreadable
			}
		}
	}
	return entries, nil
}

func (p *pdfParser) decodePDFStream(stm pdfStream) ([]byte, error) {
	var filters []string
	if filterVal, hasFilter := stm.dict["Filter"]; hasFilter {
		resolved, err := p.resolve(filterVal)
		if err != nil {
			return nil, err
		}
		switch f := resolved.(type) {
		case pdfName:
			filters = []string{string(f)}
		case pdfArray:
			for _, v := range f {
				ev, err := p.resolve(v)
				if err != nil {
					return nil, err
				}
				name, ok := ev.(pdfName)
				if !ok {
					return nil, ErrUnreadable
				}
				filters = append(filters, string(name))
			}
		default:
			return nil, ErrUnreadable
		}
	}
	var params pdfDict
	if dp, ok := stm.dict["DecodeParms"]; ok {
		resolved, err := p.resolve(dp)
		if err != nil {
			return nil, err
		}
		switch d := resolved.(type) {
		case pdfDict:
			params = d
		case pdfArray:
			if len(d) > 0 {
				pv, err := p.resolve(d[0])
				if err != nil {
					return nil, err
				}
				if pd, ok := pv.(pdfDict); ok {
					params = pd
				}
			}
		}
	}
	data := stm.data
	for _, f := range filters {
		if f != "FlateDecode" && f != "Fl" {
			return nil, ErrUnreadable
		}
		out, err := p.inflate(data)
		if err != nil {
			return nil, ErrUnreadable
		}
		if params != nil {
			out, err = p.applyPredictor(out, params)
			if err != nil {
				return nil, ErrUnreadable
			}
		}
		data = out
	}
	return data, nil
}

// deadlineReader checks the call deadline on every read so a stream cannot
// run past the time limit without a goroutine.
type deadlineReader struct {
	p *pdfParser
	r io.Reader
}

func (d deadlineReader) Read(b []byte) (int, error) {
	if err := d.p.tick(); err != nil {
		return 0, err
	}
	return d.r.Read(b)
}

func (p *pdfParser) inflate(data []byte) ([]byte, error) {
	limit := int64(maxPDFStreamBytes)
	if rem := p.memLimit - p.memUsed; rem/2 < limit {
		limit = rem / 2
	}
	if limit <= 0 {
		return nil, ErrUnreadable
	}
	maxLen := int(limit)
	zr, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	initCap := len(data)*2 + 512
	if initCap > maxLen {
		initCap = maxLen
	}
	if initCap < 1 {
		initCap = 1
	}
	if err := p.charge(int64(initCap)); err != nil {
		return nil, err
	}
	out := make([]byte, 0, initCap)
	buf := make([]byte, 32<<10)
	if err := p.charge(int64(len(buf))); err != nil {
		return nil, err
	}
	dr := deadlineReader{p: p, r: zr}
	for {
		if err := p.tick(); err != nil {
			return nil, err
		}
		n, rerr := dr.Read(buf)
		if n > 0 {
			if len(out)+n > maxLen {
				return nil, ErrUnreadable
			}
			if len(out)+n > cap(out) {
				newCap := cap(out) * 2
				if newCap < len(out)+n {
					newCap = len(out) + n
				}
				if newCap > maxLen {
					newCap = maxLen
				}
				nb := make([]byte, len(out), newCap)
				copy(nb, out)
				out = nb
				if err := p.charge(int64(newCap)); err != nil {
					return nil, err
				}
			}
			out = append(out, buf[:n]...)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
	}
	return out, nil
}

func (p *pdfParser) applyPredictor(data []byte, params pdfDict) ([]byte, error) {
	pred := 1
	if v, ok := params["Predictor"]; ok {
		n, ok := pdfInt(v)
		if !ok {
			return nil, ErrUnreadable
		}
		pred = n
	}
	if pred == 1 {
		return data, nil
	}
	if pred < 10 || pred > 15 {
		return nil, ErrUnreadable
	}
	colors := 1
	if v, ok := params["Colors"]; ok {
		n, ok := pdfInt(v)
		if !ok || n <= 0 {
			return nil, ErrUnreadable
		}
		colors = n
	}
	bpc := 8
	if v, ok := params["BitsPerComponent"]; ok {
		n, ok := pdfInt(v)
		if !ok || n <= 0 {
			return nil, ErrUnreadable
		}
		bpc = n
	}
	columns := 1
	if v, ok := params["Columns"]; ok {
		n, ok := pdfInt(v)
		if !ok || n <= 0 {
			return nil, ErrUnreadable
		}
		columns = n
	}
	bitsPerPixel := int64(colors) * int64(bpc)
	bytesPerPixel := int((bitsPerPixel + 7) / 8)
	if bytesPerPixel < 1 {
		bytesPerPixel = 1
	}
	rowLen64 := (int64(columns)*bitsPerPixel + 7) / 8
	if rowLen64 <= 0 || rowLen64 > maxPDFStreamBytes {
		return nil, ErrUnreadable
	}
	rowLen := int(rowLen64)
	stride := rowLen + 1
	if len(data)%stride != 0 {
		return nil, ErrUnreadable
	}
	rows := len(data) / stride
	outCap := rows * rowLen
	// Charge the output buffer, the per-row buffers and the previous row
	// before allocating any of them. A hostile /Columns can make rowLen large
	// even when the decoded stream is empty.
	if err := p.charge(int64(outCap)*2 + int64(rowLen)); err != nil {
		return nil, err
	}
	out := make([]byte, 0, outCap)
	prev := make([]byte, rowLen)
	for r := 0; r < rows; r++ {
		if err := p.tick(); err != nil {
			return nil, err
		}
		row := data[r*stride : (r+1)*stride]
		ft := row[0]
		src := row[1:]
		cur := make([]byte, rowLen)
		switch ft {
		case 0:
			copy(cur, src)
		case 1:
			for i := 0; i < rowLen; i++ {
				var left byte
				if i >= bytesPerPixel {
					left = cur[i-bytesPerPixel]
				}
				cur[i] = src[i] + left
			}
		case 2:
			for i := 0; i < rowLen; i++ {
				cur[i] = src[i] + prev[i]
			}
		case 3:
			for i := 0; i < rowLen; i++ {
				var left byte
				if i >= bytesPerPixel {
					left = cur[i-bytesPerPixel]
				}
				cur[i] = src[i] + byte((int(left)+int(prev[i]))/2)
			}
		case 4:
			for i := 0; i < rowLen; i++ {
				var a, c byte
				if i >= bytesPerPixel {
					a = cur[i-bytesPerPixel]
					c = prev[i-bytesPerPixel]
				}
				b := prev[i]
				cur[i] = src[i] + paethPredictor(a, b, c)
			}
		default:
			return nil, ErrUnreadable
		}
		out = append(out, cur...)
		prev = cur
	}
	return out, nil
}

func paethPredictor(a, b, c byte) byte {
	p := int(a) + int(b) - int(c)
	pa := p - int(a)
	if pa < 0 {
		pa = -pa
	}
	pb := p - int(b)
	if pb < 0 {
		pb = -pb
	}
	pc := p - int(c)
	if pc < 0 {
		pc = -pc
	}
	if pa <= pb && pa <= pc {
		return a
	}
	if pb <= pc {
		return b
	}
	return c
}

func (p *pdfParser) parseObjectAt(offset int64) (pdfValue, error) {
	if offset < 0 || offset >= int64(len(p.data)) {
		return nil, ErrUnreadable
	}
	pos := skipWS(p.data, int(offset), p)
	num, npos, ok := parseSignedInt(p, p.data, pos)
	if !ok || num < 0 || num > maxPDFObjects {
		return nil, ErrUnreadable
	}
	gen, npos2, ok := parseSignedInt(p, p.data, npos)
	if !ok || gen < 0 || gen > 65535 {
		return nil, ErrUnreadable
	}
	pos = skipWS(p.data, npos2, p)
	if pos+3 > len(p.data) || !bytes.Equal(p.data[pos:pos+3], []byte("obj")) {
		return nil, ErrUnreadable
	}
	pos += 3
	if pos < len(p.data) && !isPDFWhitespace(p.data[pos]) && !isPDFDelimiter(p.data[pos]) {
		return nil, ErrUnreadable
	}
	val, pos, err := p.parsePDFValue(p.data, pos, 0)
	if err != nil {
		return nil, err
	}
	pos = skipWS(p.data, pos, p)
	if d, ok := val.(pdfDict); ok && pos+6 <= len(p.data) && bytes.Equal(p.data[pos:pos+6], []byte("stream")) {
		if pos+6 == len(p.data) || isPDFWhitespace(p.data[pos+6]) {
			sdata, err := p.readStream(d, pos+6)
			if err != nil {
				return nil, err
			}
			return pdfStream{dict: d, data: sdata}, nil
		}
	}
	return val, nil
}

// findEndstream searches p.data from pos for "endstream" in bounded chunks,
// checking the deadline between chunks. It returns -1 when not found.
func (p *pdfParser) findEndstream(pos int) (int, error) {
	const chunk = 1 << 20
	marker := []byte("endstream")
	for off := pos; off < len(p.data); off += chunk {
		end := off + chunk + len(marker)
		if end > len(p.data) {
			end = len(p.data)
		}
		if idx := bytes.Index(p.data[off:end], marker); idx >= 0 {
			return off + idx, nil
		}
		if err := p.checkDeadline(); err != nil {
			return -1, err
		}
	}
	return -1, nil
}

func (p *pdfParser) readStream(d pdfDict, after int) ([]byte, error) {
	pos := after
	if pos < len(p.data) && p.data[pos] == '\r' {
		pos++
	}
	if pos < len(p.data) && p.data[pos] == '\n' {
		pos++
	}
	length := -1
	if lv, ok := d["Length"]; ok {
		if n, ok := pdfInt64(lv); ok && n >= 0 && n <= int64(len(p.data)) {
			length = int(n)
		} else if ref, ok := lv.(pdfRef); ok {
			if v, err := p.loadObject(ref.num); err == nil {
				if n, ok := pdfInt64(v); ok && n >= 0 && n <= int64(len(p.data)) {
					length = int(n)
				}
			}
		}
	}
	if length >= 0 && pos+length <= len(p.data) {
		end := pos + length
		checkEnd := end + 32
		if checkEnd > len(p.data) {
			checkEnd = len(p.data)
		}
		if bytes.Contains(p.data[end:checkEnd], []byte("endstream")) {
			return p.data[pos:end], nil
		}
	}
	idx, err := p.findEndstream(pos)
	if err != nil {
		return nil, err
	}
	if idx < 0 {
		return nil, ErrUnreadable
	}
	end := idx
	if end > pos && p.data[end-1] == '\n' {
		end--
	}
	if end > pos && p.data[end-1] == '\r' {
		end--
	}
	return p.data[pos:end], nil
}

func (p *pdfParser) loadObject(num int) (pdfValue, error) {
	if v, ok := p.objCache[num]; ok {
		return v, nil
	}
	if p.objLoading[num] {
		return nil, ErrUnreadable
	}
	entry, ok := p.xref[num]
	if !ok || entry.typ == 0 {
		return nil, ErrUnreadable
	}
	p.objLoading[num] = true
	defer delete(p.objLoading, num)
	var val pdfValue
	var err error
	switch entry.typ {
	case 1:
		val, err = p.parseObjectAt(entry.offset)
	case 2:
		val, err = p.loadCompressedObject(num, entry.stmNum, entry.stmIndex)
	default:
		return nil, ErrUnreadable
	}
	if err != nil {
		return nil, err
	}
	if err := p.charge(64); err != nil {
		return nil, err
	}
	p.objCache[num] = val
	return val, nil
}

func (p *pdfParser) loadCompressedObject(num, stmNum, stmIndex int) (pdfValue, error) {
	data, err := p.loadObjStm(stmNum)
	if err != nil {
		return nil, err
	}
	offset, ok := p.objStmOffsets[stmNum][num]
	if !ok {
		indexes := p.objStmIndexes[stmNum]
		if stmIndex < 0 || stmIndex >= len(indexes) {
			return nil, ErrUnreadable
		}
		offset = indexes[stmIndex]
	}
	if offset < 0 || offset >= len(data) {
		return nil, ErrUnreadable
	}
	val, _, err := p.parsePDFValue(data, offset, 0)
	if err != nil {
		return nil, err
	}
	return val, nil
}

func (p *pdfParser) loadObjStm(stmNum int) ([]byte, error) {
	if data, ok := p.objStmData[stmNum]; ok {
		return data, nil
	}
	v, err := p.loadObject(stmNum)
	if err != nil {
		return nil, err
	}
	stm, ok := v.(pdfStream)
	if !ok {
		return nil, ErrUnreadable
	}
	data, err := p.decodePDFStream(stm)
	if err != nil {
		return nil, err
	}
	nVal, ok := pdfInt(stm.dict["N"])
	if !ok || nVal < 0 || nVal > maxPDFObjects {
		return nil, ErrUnreadable
	}
	first, ok := pdfInt(stm.dict["First"])
	if !ok || first < 0 || first > len(data) {
		return nil, ErrUnreadable
	}
	// Reject a header that cannot fit in the stream before allocating
	// anything from the untrusted /N hint.
	if nVal > len(data)/2 {
		return nil, ErrUnreadable
	}
	if first > 0 && nVal*3 > first {
		return nil, ErrUnreadable
	}
	if err := p.charge(int64(nVal) * 96); err != nil {
		return nil, err
	}
	offsets := make(map[int]int)
	indexes := make([]int, 0)
	pos := 0
	for i := 0; i < nVal; i++ {
		if err := p.tick(); err != nil {
			return nil, err
		}
		objNum, npos, ok := parseSignedInt(p, data, pos)
		if !ok || objNum < 0 || objNum > maxPDFObjects {
			return nil, ErrUnreadable
		}
		off, npos2, ok := parseSignedInt(p, data, npos)
		if !ok || off < 0 || off > int64(len(data)) {
			return nil, ErrUnreadable
		}
		abs := first + int(off)
		if abs < first || abs > len(data) {
			return nil, ErrUnreadable
		}
		offsets[int(objNum)] = abs
		indexes = append(indexes, abs)
		pos = npos2
	}
	if err := p.charge(192); err != nil {
		return nil, err
	}
	p.objStmData[stmNum] = data
	p.objStmOffsets[stmNum] = offsets
	p.objStmIndexes[stmNum] = indexes
	return data, nil
}

func (p *pdfParser) resolve(v pdfValue) (pdfValue, error) {
	for i := 0; ; i++ {
		ref, ok := v.(pdfRef)
		if !ok {
			return v, nil
		}
		if i > 32 {
			return nil, ErrUnreadable
		}
		nv, err := p.loadObject(ref.num)
		if err != nil {
			return nil, err
		}
		v = nv
	}
}

func (p *pdfParser) resolveDict(v pdfValue) (pdfDict, error) {
	rv, err := p.resolve(v)
	if err != nil {
		return nil, err
	}
	switch d := rv.(type) {
	case pdfDict:
		return d, nil
	case pdfStream:
		return d.dict, nil
	}
	return nil, ErrUnreadable
}

func (p *pdfParser) pageCount() (int, error) {
	root, err := p.resolveDict(p.trailerRoot)
	if err != nil {
		return 0, err
	}
	pagesVal, ok := root["Pages"]
	if !ok {
		return 0, ErrUnreadable
	}
	visited := make(map[int]bool)
	count, err := p.countPageNode(pagesVal, visited, 0)
	if err != nil || count <= 0 {
		if errors.Is(err, errPDFCycle) {
			return 0, ErrUnreadable
		}
		// Only the page tree's own declared /Count is used, and only when
		// walking the tree failed.
		if d, derr := p.resolveDict(pagesVal); derr == nil {
			if c, ok := pdfPageCount(d["Count"]); ok {
				return c, nil
			}
		}
		return 0, ErrUnreadable
	}
	return count, nil
}

func (p *pdfParser) countPageNode(v pdfValue, visited map[int]bool, depth int) (int, error) {
	if depth > maxPDFNesting {
		return 0, ErrUnreadable
	}
	if err := p.tick(); err != nil {
		return 0, err
	}
	p.pageNodes++
	if p.pageNodes > maxPDFTreeNodes {
		return 0, ErrUnreadable
	}
	if ref, ok := v.(pdfRef); ok {
		if visited[ref.num] {
			return 0, errPDFCycle
		}
		visited[ref.num] = true
		defer delete(visited, ref.num)
	}
	d, err := p.resolveDict(v)
	if err != nil {
		return 0, err
	}
	if kidsVal, ok := d["Kids"]; ok {
		rv, err := p.resolve(kidsVal)
		if err != nil {
			return 0, err
		}
		arr, ok := rv.(pdfArray)
		if !ok {
			return 0, ErrUnreadable
		}
		if len(arr) == 0 {
			if c, ok := pdfPageCount(d["Count"]); ok {
				return c, nil
			}
			return 0, ErrUnreadable
		}
		total := 0
		for _, kid := range arr {
			n, err := p.countPageNode(kid, visited, depth+1)
			if err != nil {
				return 0, err
			}
			total += n
			if total > MaxPages {
				return 0, ErrUnreadable
			}
		}
		return total, nil
	}
	if typ, ok := d["Type"]; ok {
		if name, ok := typ.(pdfName); ok {
			switch string(name) {
			case "Page":
				return 1, nil
			case "Pages":
				if c, ok := pdfPageCount(d["Count"]); ok {
					return c, nil
				}
				return 0, ErrUnreadable
			}
		}
	}
	if _, ok := d["MediaBox"]; ok {
		return 1, nil
	}
	if c, ok := pdfPageCount(d["Count"]); ok {
		return c, nil
	}
	return 0, ErrUnreadable
}
