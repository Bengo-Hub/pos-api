package layouts

import (
	"bytes"
	"fmt"
	"math"
	"strings"

	"github.com/go-pdf/fpdf"
	qrcode "github.com/skip2/go-qrcode"

	"github.com/bengobox/pos-service/internal/modules/printing"
)

// renderA4PDF renders the boxed invoice-style receipt as a real A4 PDF (fpdf) —
// same design as renderA4HTML.
func renderA4PDF(rec Receipt, brand Brand) ([]byte, error) {
	const pageW = 210.0
	const margin = 12.0
	contentW := pageW - 2*margin

	pdf := fpdf.New("P", "mm", "A4", "")
	pdf.SetCompression(true)
	pdf.SetMargins(margin, margin, margin)
	pdf.SetAutoPageBreak(true, 12)
	// A reprint carries a large diagonal COPY watermark on every page (the header func runs on
	// each AddPage, so a receipt that breaks onto a second sheet is marked too).
	if rec.IsCopy {
		pdf.SetHeaderFuncMode(func() { drawCopyWatermark(pdf) }, true)
	}
	pdf.AddPage()
	if rec.IsCopy {
		pdf.SetFont("Helvetica", "B", 14)
		pdf.CellFormat(contentW, 8, printing.CopyBanner(rec.IsReturn), "1", 1, "C", false, 0, "")
		pdf.Ln(2)
	}

	// ── Boxed business header ──
	headTop := pdf.GetY()
	pdf.SetX(margin)
	if logo, lt := FetchLogo(brand.LogoURL); logo != nil && rec.ShowLogo {
		const logoW = 26.0
		if info := pdf.RegisterImageOptionsReader("brandlogo", fpdf.ImageOptions{ImageType: lt}, bytes.NewReader(logo)); info != nil && info.Width() > 0 {
			pdf.ImageOptions("brandlogo", (pageW-logoW)/2, pdf.GetY()+2, logoW, 0, true, fpdf.ImageOptions{ImageType: lt}, 0, "")
			pdf.Ln(2)
		} else {
			pdf.ClearError()
		}
	}
	name := rec.DisplayName
	if name == "" {
		name = rec.OutletName
	}
	if name == "" {
		name = "RECEIPT"
	}
	pdf.SetFont("Helvetica", "B", 18)
	tr := pdf.UnicodeTranslatorFromDescriptor("") // accented names, in the encoding of the built-in fonts
	pdf.MultiCell(contentW, 8, tr(strings.ToUpper(name)), "", "C", false)
	if rec.OutletAddress != "" {
		pdf.SetFont("Helvetica", "", 10)
		pdf.MultiCell(contentW, 5, tr(strings.ToUpper(rec.OutletAddress)), "", "C", false)
	}
	if rec.OutletPhones != "" {
		pdf.SetFont("Helvetica", "B", 10)
		pdf.MultiCell(contentW, 5, "Mobile: "+rec.OutletPhones, "", "C", false)
	}
	if rec.OutletEmail != "" {
		pdf.SetFont("Helvetica", "", 10)
		pdf.MultiCell(contentW, 5, "Email: "+rec.OutletEmail, "", "C", false)
	}
	if rec.EtimsKraPin != "" {
		pdf.SetFont("Helvetica", "B", 10)
		pdf.MultiCell(contentW, 5, "KRA PIN: "+rec.EtimsKraPin, "", "C", false)
	}
	// Custom header text configured in POS settings — skipped when it just repeats the business
	// name/outlet identity already printed above it (the BOI Enterprises case: a header set to
	// literally the tenant's own name repeating `name`). Mirrors thermal_pdf.go/a4_html.go.
	if h := strings.TrimSpace(rec.ReceiptHeader); h != "" && !headerDuplicatesLocation(h, name, rec.OutletName, rec.OutletAddress) {
		pdf.SetFont("Helvetica", "B", 10)
		pdf.MultiCell(contentW, 5, tr(h), "", "C", false)
	}
	pdf.Ln(1)
	pdf.SetLineWidth(0.4)
	pdf.Rect(margin, headTop, contentW, pdf.GetY()-headTop, "D")
	pdf.Ln(3)

	// ── Customer | INVOICE.NO | DATE table ──
	billLabel := rec.BillToLabel
	if billLabel == "" {
		billLabel = "Customer"
	}
	// A refund document has no order number of its own — the boxed number cell carries the
	// return/credit-note number, and the sale it reverses is named on the line below.
	docLabel, docNumber := "INVOICE.NO", rec.OrderNumber
	if rec.IsReturn {
		docLabel, docNumber = "REFUND NO", rec.ReceiptNumber
	}
	custW, invW, dateW := contentW*0.45, contentW*0.22, contentW*0.33
	pdf.SetFont("Helvetica", "B", 11)
	pdf.CellFormat(custW, 7, billLabel, "1", 0, "L", false, 0, "")
	pdf.CellFormat(invW, 7, docLabel, "1", 0, "C", false, 0, "")
	pdf.CellFormat(dateW, 7, "DATE", "1", 1, "C", false, 0, "")
	pdfRow(pdf, "Helvetica", 10, 5, 8, "1",
		pdfCell{text: strings.ToUpper(rec.BillTo), w: custW, align: "L", style: "B"},
		pdfCell{text: docNumber, w: invW, align: "C"},
		pdfCell{text: shortDateTime(rec.IssuedAt, rec.Timezone), w: dateW, align: "C"})
	if ra := returnAgainstLine(rec); ra != "" {
		pdf.SetFont("Helvetica", "B", 10)
		pdf.CellFormat(contentW, 6, ra, "", 1, "L", false, 0, "")
	}
	pdf.Ln(2)

	// ── SERVED BY ──
	if rec.ServedBy != "" {
		pdf.SetFont("Helvetica", "B", 10)
		pdf.CellFormat(contentW/2, 6, "SERVED BY", "B", 0, "L", false, 0, "")
		pdf.SetFont("Helvetica", "", 10)
		pdf.CellFormat(contentW/2, 6, rec.ServedBy, "B", 1, "R", false, 0, "")
		pdf.Ln(2)
	}

	// ── Items table ──
	itemW, qtyW, priceW, subW := contentW*0.48, contentW*0.14, contentW*0.18, contentW*0.20
	pdf.SetFont("Helvetica", "B", 11)
	pdf.CellFormat(itemW, 7, "Item Name", "1", 0, "L", false, 0, "")
	pdf.CellFormat(qtyW, 7, "Qty", "1", 0, "C", false, 0, "")
	pdf.CellFormat(priceW, 7, "Price", "1", 0, "R", false, 0, "")
	pdf.CellFormat(subW, 7, "Subtotal", "1", 1, "R", false, 0, "")
	pdf.SetFont("Helvetica", "", 10)
	var totalQty float64
	for _, l := range rec.Lines {
		totalQty += l.Quantity
		lineName := l.Name
		if lineName == "" {
			lineName = l.SKU
		}
		price := amount(l.UnitPrice)
		total := amount(l.TotalPrice)
		if l.TotalPrice == 0 {
			price, total = "FREE", "FREE"
		}
		pdfRow(pdf, "Helvetica", 10, 5, 7, "1",
			pdfCell{text: strings.ToUpper(lineName), w: itemW, align: "L"},
			pdfCell{text: fmt.Sprintf("%g", l.Quantity), w: qtyW, align: "C"},
			pdfCell{text: price, w: priceW, align: "R"},
			pdfCell{text: total, w: subW, align: "R"})
		choicesPDF(pdf, l, contentW, 5, "1")
	}
	pdf.Ln(2)

	// ── Totals block ──
	trow := func(label, value string, bold bool) {
		style := ""
		if bold {
			style = "B"
		}
		pdf.SetFont("Helvetica", style, 10.5)
		pdf.CellFormat(contentW*0.6, 5.5, label, "", 0, "L", false, 0, "")
		pdf.CellFormat(contentW*0.4, 5.5, value, "", 1, "R", false, 0, "")
	}
	trow("Total Quantity", fmt.Sprintf("%g", totalQty), false)
	trow("TOTAL ITEMS", fmt.Sprintf("%d", len(rec.Lines)), false)
	trow("Subtotal:", money(rec.Currency, rec.Subtotal), true)
	if rec.DiscountAmount > 0 {
		trow("Discount(-):", "-"+money(rec.Currency, rec.DiscountAmount), false)
	}
	if rec.VatEnabled && rec.TaxAmount > 0 {
		tl := "Tax(+):"
		if rec.VatRate > 0 {
			tl = fmt.Sprintf("VAT %g%%(+):", rec.VatRate)
		}
		trow(tl, money(rec.Currency, rec.TaxAmount), false)
	}
	for _, cr := range chargeRows(rec) {
		trow(cr[0].(string)+":", money(rec.Currency, cr[1].(float64)), false)
	}
	if rec.RoundOff > 0 {
		trow("Round Off:", money(rec.Currency, rec.RoundOff), false)
	}
	trow(totalLabel(rec, ":"), money(rec.Currency, rec.TotalAmount), true)
	for _, vr := range vatSummaryRows(rec) {
		trow(vr[0], vr[1], false)
	}
	if pl := paymentMethodLabel(rec); pl != "" && rec.AmountPaid > 0 {
		trow(pl, money(rec.Currency, rec.AmountPaid), false)
	}
	trow("AMOUNT PAID", money(rec.Currency, rec.AmountPaid), false)
	if rec.ChangeDue > 0 {
		trow("Change", money(rec.Currency, rec.ChangeDue), false)
	}
	if math.Abs(rec.BalanceDue) >= 0.005 {
		trow("Total Due with Current", money(rec.Currency, rec.BalanceDue), false)
	}
	if rec.CustomerAccountBalance != nil {
		trow(rec.CustomerAccountBalanceLabel, money(rec.Currency, *rec.CustomerAccountBalance), false)
	}

	// ── KRA TIMS Details, adapted from the KRA-issued paper ETR receipt (see the Jazaribu
	// Retail reference): SCU ID + CU Inv No, then the verification QR, then — right after,
	// no other content between — the fiscal barcode below. The receipt SIGNATURE is printed
	// dash-chunked (spec §6.23.7 requires it in the clear on every receipt) — being ALSO
	// encoded in the QR doesn't make the printed plaintext line optional. ──
	if rec.EtimsCuInvNo != "" || rec.EtimsInvoiceNumber != "" || rec.EtimsQRCodeURL != "" {
		pdf.Ln(4)
		pdf.SetFont("Helvetica", "B", 12)
		pdf.CellFormat(contentW, 6, "KRA TIMS Details", "", 1, "C", false, 0, "")
		pdf.SetFont("Helvetica", "", 10)
		pdf.CellFormat(contentW, 5, "Receipt Type: "+kraReceiptLabel(rec), "", 1, "C", false, 0, "")
		if rec.EtimsScuID != "" {
			pdf.CellFormat(contentW, 5, "SCU ID: "+rec.EtimsScuID, "", 1, "C", false, 0, "")
		}
		if rec.EtimsCuInvNo != "" {
			pdf.CellFormat(contentW, 5, "CU_Inv No.: "+rec.EtimsCuInvNo, "", 1, "C", false, 0, "")
		} else if rec.EtimsInvoiceNumber != "" {
			pdf.CellFormat(contentW, 5, "CU No.: "+rec.EtimsInvoiceNumber, "", 1, "C", false, 0, "")
		}
		if rec.EtimsRcptSign != "" {
			pdf.CellFormat(contentW, 5, "Receipt Sign: "+printing.DashChunk(rec.EtimsRcptSign), "", 1, "C", false, 0, "")
		}
		if rec.EtimsInternalData != "" {
			pdf.CellFormat(contentW, 5, "Internal Data: "+printing.DashChunk(rec.EtimsInternalData), "", 1, "C", false, 0, "")
		}
		if rec.EtimsQRCodeURL != "" {
			if qrPNG, qerr := qrcode.Encode(rec.EtimsQRCodeURL, qrcode.Medium, 256); qerr == nil {
				const qrW = 28.0
				if info := pdf.RegisterImageOptionsReader("etimsqr", fpdf.ImageOptions{ImageType: "PNG"}, bytes.NewReader(qrPNG)); info != nil && info.Width() > 0 {
					// flow=false: the SetY below already advances past the QR by qrW+1. flow=true
					// double-advanced Y (image height PLUS the manual SetY), leaving a full QR-height
					// blank gap before the barcode. See thermal_pdf.go for the same fix.
					pdf.ImageOptions("etimsqr", (pageW-qrW)/2, pdf.GetY()+1, qrW, qrW, false, fpdf.ImageOptions{ImageType: "PNG"}, 0, "")
					pdf.SetY(pdf.GetY() + qrW + 1)
				} else {
					pdf.ClearError()
				}
			}
		}
	}

	// ── Fiscal barcode: encodes rec.BarcodeValue (the eTIMS CU Invoice Number once
	// fiscalised, else the order number for non-fiscalised retail — ReceiptView.
	// FiscalBarcodeValue, the ONE place this decision is made). ──
	if rec.BarcodeValue != "" {
		if bcPNG, err := printing.Code128PNG(rec.BarcodeValue, 400, 70); err == nil {
			const bcW, bcH = 55.0, 12.0
			pdf.Ln(4)
			if info := pdf.RegisterImageOptionsReader("orderbarcode", fpdf.ImageOptions{ImageType: "PNG"}, bytes.NewReader(bcPNG)); info != nil && info.Width() > 0 {
				pdf.ImageOptions("orderbarcode", (pageW-bcW)/2, pdf.GetY(), bcW, bcH, true, fpdf.ImageOptions{ImageType: "PNG"}, 0, "")
				pdf.SetFont("Helvetica", "", 10)
				pdf.CellFormat(contentW, 5, rec.BarcodeValue, "", 1, "C", false, 0, "")
			} else {
				pdf.ClearError()
			}
		}
	}

	// ── Configurable footer text (flows below the barcode) ──
	footer := rec.ReceiptFooter
	if footer == "" {
		footer = "Thank you for your business!"
	}
	pdf.Ln(4)
	pdf.SetFont("Helvetica", "", 11)
	pdf.MultiCell(contentW, 5.5, strings.ToUpper(footer), "", "L", false)

	// ── Provider advertisement — platform default ON, per-tenant opt-out. Smaller print, but
	// never below ~8pt (sub-7pt text disappears entirely on low-quality office printers) ──
	if rec.ShowProviderFooter {
		lead, contact := providerFooter(rec)
		pdf.Ln(3)
		pdf.SetFont("Helvetica", "B", 8.2)
		pdf.MultiCell(contentW, 4, lead, "", "C", false)
		pdf.SetFont("Helvetica", "", 7.6)
		pdf.MultiCell(contentW, 3.8, contact, "", "C", false)
	}

	var buf bytes.Buffer
	if err := pdf.Output(&buf); err != nil {
		return nil, fmt.Errorf("render a4 receipt pdf: %w", err)
	}
	return buf.Bytes(), nil
}

// drawCopyWatermark draws the diagonal COPY mark across the current page, along the page
// diagonal and about three quarters of its length, dark grey at 15% opacity. It runs as the page
// header, before any content, so the receipt prints over it.
func drawCopyWatermark(pdf *fpdf.Fpdf) {
	pageW, pageH := pdf.GetPageSize()
	diag := math.Hypot(pageW, pageH)
	angle := math.Atan2(pageH, pageW) * 180 / math.Pi
	drawWatermarkAt(pdf, pageW/2, pageH/2, angle, copyWatermarkSize(pdf, diag*printing.CopyWatermarkDiagonalShare))
}

// copyWatermarkSize returns the font size (points) at which the COPY mark is width mm wide.
func copyWatermarkSize(pdf *fpdf.Fpdf, width float64) float64 {
	pdf.SetFont("Helvetica", "B", 100)
	w100 := pdf.GetStringWidth(printing.CopyWatermark)
	if w100 <= 0 {
		return 100
	}
	return 100 * width / w100
}

// thermalCopyBand is the length of roll (mm) that carries one COPY mark.
const thermalCopyBand = 74.25 // a quarter of the 297 mm page, so four marks per page

// drawThermalCopyWatermarks repeats the COPY mark down a roll page of the given size: one mark per
// band, each along its band's diagonal and about three quarters of it.
func drawThermalCopyWatermarks(pdf *fpdf.Fpdf, pageW, pageH float64) {
	diag := math.Hypot(pageW, thermalCopyBand)
	angle := math.Atan2(thermalCopyBand, pageW) * 180 / math.Pi
	size := copyWatermarkSize(pdf, diag*printing.CopyWatermarkDiagonalShare)
	for cy := thermalCopyBand / 2; cy < pageH; cy += thermalCopyBand {
		drawWatermarkAt(pdf, pageW/2, cy, angle, size)
	}
}

// drawWatermarkAt draws the COPY mark centred on (cx, cy), rotated by angle degrees, at size points.
func drawWatermarkAt(pdf *fpdf.Fpdf, cx, cy, angle, size float64) {
	g := printing.CopyWatermarkGrey
	pdf.SetFont("Helvetica", "B", size)
	w := pdf.GetStringWidth(printing.CopyWatermark)
	capH := size * 0.3528 * 0.72 // Helvetica cap height in mm, to centre the word vertically
	pdf.SetAlpha(printing.CopyWatermarkAlpha, "Normal")
	pdf.SetTextColor(g, g, g)
	pdf.TransformBegin()
	pdf.TransformRotate(angle, cx, cy)
	pdf.Text(cx-w/2, cy+capH/2, printing.CopyWatermark)
	pdf.TransformEnd()
	pdf.SetAlpha(1.0, "Normal")
	pdf.SetTextColor(0, 0, 0)
}
