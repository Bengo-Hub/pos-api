package layouts

import (
	"bytes"
	"compress/zlib"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"
)

var (
	pdfStream = regexp.MustCompile(`(?s)stream\r?\n(.*?)\r?\nendstream`)
	pdfShown  = regexp.MustCompile(`\(((?:\\.|[^\\)])*)\) ?Tj`)
)

// shownText is what a PDF prints, one piece of text per line.
func shownText(t *testing.T, pdf []byte) string {
	t.Helper()
	var out strings.Builder
	for _, m := range pdfStream.FindAllSubmatch(pdf, -1) {
		z, err := zlib.NewReader(bytes.NewReader(m[1]))
		if err != nil {
			continue // a picture, not page content
		}
		page, err := io.ReadAll(z)
		if err != nil {
			continue
		}
		for _, s := range pdfShown.FindAllSubmatch(page, -1) {
			out.Write(s[1])
			out.WriteByte('\n')
		}
	}
	return out.String()
}

// A long item or customer name prints in full on every PDF receipt, and an amount stays in one piece.
// With RECEIPT_SAMPLES set to a folder, the receipts are written there to look at.
func TestPDFReceiptsCutNothing(t *testing.T) {
	rec := fixtureReceipt("retail")
	rec.BillTo = "Wanjiru Njeri Kamau wa Mwangi and Sons General Hardware"
	rec.OutletName = "Mama Njeri's Café"
	rec.Lines = append(rec.Lines, Line{
		SKU: "LONG1", Name: "Urban Country Chicken Pan-Fried With Kachumbari And Masala Chips",
		Quantity: 2.5, UnitPrice: 1234567, TotalPrice: 1234567.5, Choices: []string{"Wet fry", "With: Chips, Kachumbari"},
	})
	for _, id := range []string{ThermalClassic, ThermalModern, ThermalGrid, A4Invoice} {
		rec.Layout = id
		pdf, err := RenderPDF(rec, Brand{CompanyName: "Café Mzima"})
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if dir := os.Getenv("RECEIPT_SAMPLES"); dir != "" {
			if err := os.WriteFile(dir+"/receipt-"+id+".pdf", pdf, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		text := shownText(t, pdf)
		words := strings.ToLower(strings.Join(strings.Fields(text), " "))
		for _, want := range []string{"urban", "kachumbari", "masala", "chips", "wanjiru", "sons", "hardware", "1,234,567.50", "2.5"} {
			if !strings.Contains(words, want) {
				t.Errorf("%s: %q is missing from the receipt", id, want)
			}
		}
		if strings.Contains(text, "\x85") || strings.Contains(text, "\xe2\x80\xa6") {
			t.Errorf("%s: a value was cut", id)
		}
	}
}
