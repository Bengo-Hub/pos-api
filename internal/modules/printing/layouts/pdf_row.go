package layouts

import (
	"strings"

	"github.com/go-pdf/fpdf"
)

// pdfCell is one cell of a receipt row.
type pdfCell struct {
	text  string
	w     float64 // mm
	align string  // "L", "C" or "R"
	style string  // "" or "B"
}

// minRowFont is the smallest font a cell shrinks to before one of its words is broken.
const minRowFont = 5.0

// pdfRow draws cells side by side at the cursor. Text wraps inside its cell and the row grows with it,
// so a long item or customer name is never cut. A cell whose longest word does not fit takes a smaller
// font instead, so an amount stays in one piece. minH is the height of a row of one line; border is
// "1" for a boxed row, or empty.
func pdfRow(pdf *fpdf.Fpdf, font string, size, lineH, minH float64, border string, cells ...pdfCell) {
	tr := pdf.UnicodeTranslatorFromDescriptor("")
	lines := make([][][]byte, len(cells))
	sizes := make([]float64, len(cells))
	most := 1
	for i, c := range cells {
		text := tr(c.text)
		sizes[i] = wordSize(pdf, font, c.style, size, text, c.w-2*pdf.GetCellMargin())
		pdf.SetFont(font, c.style, sizes[i])
		lines[i] = pdf.SplitLines([]byte(text), c.w)
		most = max(most, len(lines[i]))
	}
	pad := (minH - lineH) / 2
	rowH := float64(most)*lineH + 2*pad

	_, pageH := pdf.GetPageSize()
	if auto, bottom := pdf.GetAutoPageBreak(); auto && pdf.GetY()+rowH > pageH-bottom {
		pdf.AddPage()
	}
	left, y := pdf.GetXY()
	x := left
	for i, c := range cells {
		if border != "" {
			pdf.Rect(x, y, c.w, rowH, "D")
		}
		pdf.SetFont(font, c.style, sizes[i])
		for k, l := range lines[i] {
			pdf.SetXY(x, y+pad+float64(k)*lineH)
			pdf.CellFormat(c.w, lineH, string(l), "", 0, c.align, false, 0, "")
		}
		x += c.w
	}
	pdf.SetFont(font, "", size)
	pdf.SetXY(left, y+rowH)
}

// wordSize is the font size, from size down to minRowFont, at which every word of text fits w.
func wordSize(pdf *fpdf.Fpdf, font, style string, size float64, text string, w float64) float64 {
	for _, word := range strings.Fields(text) {
		for size > minRowFont {
			pdf.SetFont(font, style, size)
			if pdf.GetStringWidth(word) <= w {
				break
			}
			size = max(size-0.25, minRowFont)
		}
	}
	return size
}

// pdfPair draws a label and its value on one row: the label takes the room it needs, up to two thirds,
// and the value wraps in the rest.
func pdfPair(pdf *fpdf.Fpdf, font, style string, size, lineH, width float64, border string, label, value string) {
	pdf.SetFont(font, style, size)
	labelW := min(pdf.GetStringWidth(label)+2*pdf.GetCellMargin()+1, width*2/3)
	pdfRow(pdf, font, size, lineH, lineH, border,
		pdfCell{text: label, w: labelW, align: "L", style: style},
		pdfCell{text: value, w: width - labelW, align: "R", style: style})
}
