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
//	@PJL SET COPIES=2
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
	if opts.Duplex {
		duplex = "ON"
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
	b.WriteString("@PJL SET COPIES=" + copies + "\r\n")
	b.WriteString("@PJL SET DUPLEX=" + duplex + "\r\n")
	b.WriteString("@PJL SET BINDING=LONGEDGE\r\n")
	b.WriteString("@PJL SET RENDERMODE=" + render + "\r\n")
	b.WriteString("@PJL SET PAPER=" + paper + "\r\n")
	b.WriteString("@PJL ENTER LANGUAGE=PDF\r\n")
	return b.Bytes(), nil
}
