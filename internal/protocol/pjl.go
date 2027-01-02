package protocol

import (
	"bytes"
	"strconv"
)

// BuildPJLHead builds the PJL head that goes in front of a PDF sent to a
// printer. It is built from typed option values only; every value comes from
// a fixed list, so no value can add a line or a control character. PJL
// command lines end with CRLF.
//
// The head is:
//
//	@PJL JOB
//	@PJL SET QTY=2
//	@PJL SET DUPLEX=ON
//	@PJL SET BINDING=LONGEDGE
//	@PJL SET RENDERMODE=COLOR
//	@PJL SET PAPER=A4
//	@PJL ENTER LANGUAGE=PDF
func BuildPJLHead(opts Options) ([]byte, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	duplex := "OFF"
	binding := "LONGEDGE"
	if opts.Duplex {
		duplex = "ON"
	}
	if opts.DuplexBinding == "short-edge" {
		binding = "SHORTEDGE"
	}
	render := "GRAYSCALE"
	if opts.Color {
		render = "COLOR"
	}
	paper := PaperA4
	if opts.Paper == PaperA3 {
		paper = PaperA3
	}
	copies := strconv.Itoa(opts.Copies)

	var b bytes.Buffer
	b.WriteString("@PJL JOB\r\n")
	// HP Printer Job Language Technical Reference, page 6-40: the QTY environment command sets quantity.
	b.WriteString("@PJL SET QTY=" + copies + "\r\n")
	b.WriteString("@PJL SET DUPLEX=" + duplex + "\r\n")
	b.WriteString("@PJL SET BINDING=" + binding + "\r\n")
	b.WriteString("@PJL SET RENDERMODE=" + render + "\r\n")
	b.WriteString("@PJL SET PAPER=" + paper + "\r\n")
	b.WriteString("@PJL ENTER LANGUAGE=PDF\r\n")
	return b.Bytes(), nil
}
