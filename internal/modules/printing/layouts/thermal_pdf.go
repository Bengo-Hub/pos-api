package layouts

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/go-pdf/fpdf"
	qrcode "github.com/skip2/go-qrcode"

	"github.com/bengobox/pos-service/internal/modules/printing"
)

// thermalPDFFont maps the thermal layout variant to an fpdf core font family.
// Classic = Courier (monospace, the classic POS look); Modern/Grid = Helvetica.
func thermalPDFFont(layout string) string {
	if layout == ThermalClassic {
		return "Courier"
	}
	return "Helvetica"
}

// thermalItemNameWidth is the practical (not hard) truncation limit for an item name on the
// receipt-roll PDF, proportioned to the ~72mm content width at 9pt Helvetica/Courier — wide
// enough that ordinary item names never clip; only pathologically long names still ellipsize
// (fpdf CellFormat is a fixed single-line cell with no wrap, so SOME limit is unavoidable).
const thermalItemNameWidth = 34

// renderThermalPDF renders the receipt-roll layout as a real PDF on an 80mm-wide strip,
// applying tenant branding (logo). Mirrors renderThermalHTML.
//
// Grid mode (layout == ThermalGrid, opt-in per tenant): the customer/order/date meta and the
// item list render as bordered fpdf cells (border code "1", same as a4_pdf.go's grid) instead
// of the plain line()/center() flow — the clearest layout for less-tech-savvy customers.
func renderThermalPDF(rec Receipt, brand Brand, layout string) ([]byte, error) {
	const pageW = 80.0 // 80mm thermal paper
	const margin = 4.0
	contentW := pageW - 2*margin
	font := thermalPDFFont(layout)
	isGrid := layout == ThermalGrid

	pdf := fpdf.NewCustom(&fpdf.InitType{
		UnitStr: "mm",
		Size:    fpdf.SizeType{Wd: pageW, Ht: 297},
	})
	pdf.SetCompression(true) // zlib/FlateDecode the content streams
	pdf.SetMargins(margin, 6, margin)
	pdf.SetAutoPageBreak(true, 6)
	// A copy carries the COPY mark behind the content all the way down the roll (KRA review
	// 2026-11-18), drawn by the page header so every page of a long receipt has it.
	if rec.IsCopy {
		pdf.SetHeaderFuncMode(func() { drawThermalCopyWatermarks(pdf, pageW, 297) }, true)
	}
	pdf.AddPage()

	moneyLine := func(v float64) string { return money(rec.Currency, v) }

	center := func(s string, style string, size float64) {
		pdf.SetFont(font, style, size)
		pdf.MultiCell(contentW, size*0.5+1.0, s, "", "C", false)
	}
	line := func(label, value string, style string, size float64) {
		pdf.SetFont(font, style, size)
		half := contentW / 2
		pdf.CellFormat(half, size*0.5+1.0, label, "", 0, "L", false, 0, "")
		pdf.CellFormat(half, size*0.5+1.0, value, "", 1, "R", false, 0, "")
	}
	hr := func() {
		y := pdf.GetY() + 0.5
		pdf.SetLineWidth(0.2)
		pdf.Line(margin, y, pageW-margin, y)
		pdf.SetY(y + 1.2)
	}
	// A copy is titled RECEIPT COPY at the top and the bottom (KRA copy marking), boxed so it
	// reads as a stamp rather than another receipt line.
	copyBanner := func() {
		if !rec.IsCopy {
			return
		}
		pdf.SetFont(font, "B", 13)
		pdf.CellFormat(contentW, 7, printing.CopyBanner(rec.IsReturn), "1", 1, "C", false, 0, "")
		pdf.Ln(1)
	}
	copyBanner()

	// Header — tenant logo (centered, honours the "show logo" receipt setting) + company name
	if logo, lt := FetchLogo(brand.LogoURL); logo != nil && rec.ShowLogo {
		const logoW = 22.0
		// Guard against a mislabeled/unsupported logo poisoning the whole receipt: only draw
		// it if fpdf registered it cleanly, otherwise clear the error and skip the logo.
		if info := pdf.RegisterImageOptionsReader("brandlogo", fpdf.ImageOptions{ImageType: lt}, bytes.NewReader(logo)); info != nil && info.Width() > 0 {
			pdf.ImageOptions("brandlogo", (pageW-logoW)/2, pdf.GetY(), logoW, 0, true, fpdf.ImageOptions{ImageType: lt}, 0, "")
			pdf.Ln(1)
		} else {
			pdf.ClearError()
		}
	}
	headerName := rec.DisplayName
	if headerName == "" {
		headerName = brand.CompanyName
	}
	if headerName != "" {
		// Keep the company name black, not the brand colour — POS receipts print on thermal/non-colour
		// printers where coloured text comes out faint.
		center(headerName, "B", 12)
	}
	if rec.OutletName != "" && rec.OutletName != headerName {
		center(rec.OutletName, "B", 11)
	}
	if rec.OutletAddress != "" {
		center(rec.OutletAddress, "", 9)
	}
	if rec.OutletPhones != "" {
		center("Mobile: "+rec.OutletPhones, "", 9)
	}
	if rec.OutletEmail != "" {
		center("Email: "+rec.OutletEmail, "", 9)
	}
	if rec.EtimsKraPin != "" {
		center("KRA PIN: "+rec.EtimsKraPin, "B", 9)
	}
	// Custom header LAST, same canonical order every other renderer uses (Name → Outlet →
	// Address → Phones → KRA PIN → Header) — this used to print SECOND, ahead of the outlet's
	// own name/address, which is how a header configured with a full address (e.g. "Red Hill -
	// Westbay Mall, Gachie") ended up reading as a confusing extra location line stacked on top
	// of the real outlet name + address instead of a trailing note. Also skip it outright when
	// it just repeats info already shown above (contains the outlet name, or exactly matches the
	// company name/outlet address) — the outlet's own name/address already say it once.
	if h := strings.TrimSpace(rec.ReceiptHeader); h != "" && !headerDuplicatesLocation(h, headerName, rec.OutletName, rec.OutletAddress) {
		center(h, "B", 9)
	}
	pdf.Ln(1)

	if isGrid {
		// Bordered Customer | Receipt No mini-table (mirrors a4_pdf.go's grid, narrowed).
		billLabel := rec.BillToLabel
		if billLabel == "" {
			billLabel = "Customer"
		}
		half := contentW / 2
		pdf.SetFont(font, "B", 8)
		pdf.CellFormat(half, 5, billLabel, "1", 0, "L", false, 0, "")
		pdf.CellFormat(half, 5, "RECEIPT NO", "1", 1, "C", false, 0, "")
		pdf.SetFont(font, "", 8)
		billTo := rec.BillTo
		if billTo == "" {
			billTo = "Walk-in customer"
		}
		pdf.CellFormat(half, 5.5, truncate(billTo, 20), "1", 0, "L", false, 0, "")
		pdf.CellFormat(half, 5.5, rec.ReceiptNumber, "1", 1, "C", false, 0, "")
		if ra := returnAgainstLine(rec); ra != "" {
			center(ra, "", 8)
		}
		pdf.Ln(1)
		center(receiptTime(rec.IssuedAt, rec.Timezone), "", 8)
		if rec.ServedBy != "" {
			pdf.SetFont(font, "B", 8)
			pdf.CellFormat(half, 5, "SERVED BY", "B", 0, "L", false, 0, "")
			pdf.SetFont(font, "", 8)
			pdf.CellFormat(half, 5, rec.ServedBy, "B", 1, "R", false, 0, "")
		}
		pdf.Ln(1)
	} else {
		hr()
		// Meta
		line("Receipt:", rec.ReceiptNumber, "", 9)
		if rec.IsReturn {
			// A refund document is against the ORIGINAL sale — print that, not a blank
			// "Order:" row (a return has no order number of its own).
			if rec.OriginalOrderNumber != "" {
				line("Return against Order #", rec.OriginalOrderNumber, "", 9)
			}
		} else {
			line("Order:", rec.OrderNumber, "", 9)
		}
		line("Date:", shortDateTime(rec.IssuedAt, rec.Timezone), "", 9)
		if rec.BillTo != "" {
			custLabel := rec.BillToLabel
			if custLabel == "" {
				custLabel = "Customer"
			}
			line(custLabel+":", rec.BillTo, "", 9)
		}
		if rec.ServedBy != "" {
			line("Served by:", rec.ServedBy, "", 9)
		}
		hr()
	}

	// Line items
	if isGrid {
		// Bordered Item | Qty | Price | Total table — Qty and Price are their own columns,
		// so (unlike the flex/line layout) no separate qty-subline is needed here.
		itemW, qtyW, priceW, totW := contentW*0.42, contentW*0.14, contentW*0.20, contentW*0.24
		pdf.SetFont(font, "B", 8)
		pdf.CellFormat(itemW, 5, "Item", "1", 0, "L", false, 0, "")
		pdf.CellFormat(qtyW, 5, "Qty", "1", 0, "C", false, 0, "")
		pdf.CellFormat(priceW, 5, "Price", "1", 0, "R", false, 0, "")
		pdf.CellFormat(totW, 5, "Total", "1", 1, "R", false, 0, "")
		pdf.SetFont(font, "", 8)
		for _, l := range rec.Lines {
			name := l.Name
			if name == "" {
				name = l.SKU
			}
			price, total := amount(l.UnitPrice), amount(l.TotalPrice)
			if l.TotalPrice == 0 {
				price, total = "FREE", "FREE"
			}
			pdf.CellFormat(itemW, 5, truncate(name, 20), "1", 0, "L", false, 0, "")
			pdf.CellFormat(qtyW, 5, fmt.Sprintf("%g", l.Quantity), "1", 0, "C", false, 0, "")
			pdf.CellFormat(priceW, 5, price, "1", 0, "R", false, 0, "")
			pdf.CellFormat(totW, 5, total, "1", 1, "R", false, 0, "")
			choicesPDF(pdf, l, contentW, 4, "1")
		}
		pdf.Ln(1)
	} else {
		pdf.SetFont(font, "B", 9)
		pdf.CellFormat(contentW*0.5, 4, "Item", "", 0, "L", false, 0, "")
		pdf.CellFormat(contentW*0.2, 4, "Qty", "", 0, "R", false, 0, "")
		pdf.CellFormat(contentW*0.3, 4, "Total", "", 1, "R", false, 0, "")
		for _, l := range rec.Lines {
			pdf.SetFont(font, "", 9)
			name := l.Name
			if name == "" {
				name = l.SKU
			}
			total := amount(l.TotalPrice)
			if l.TotalPrice == 0 {
				total = "FREE"
			}
			pdf.CellFormat(contentW*0.5, 4, truncate(name, thermalItemNameWidth), "", 0, "L", false, 0, "")
			pdf.CellFormat(contentW*0.2, 4, fmt.Sprintf("%.0f", l.Quantity), "", 0, "R", false, 0, "")
			pdf.CellFormat(contentW*0.3, 4, total, "", 1, "R", false, 0, "")
			// Qty × unit-price sub-line on EVERY item (always visible, not just multi-qty).
			pdf.SetFont(font, "", 7.5)
			choicesPDF(pdf, l, contentW, 3.5, "")
			pdf.CellFormat(contentW, 3.5, fmt.Sprintf("  %g x %s", l.Quantity, amount(l.UnitPrice)), "", 1, "L", false, 0, "")
		}
		hr()
	}

	// Item-count summary (Total Quantity = summed units across all lines, TOTAL ITEMS = line
	// count) — printed right above the money totals. Label casing/order matches the existing
	// a4_pdf.go/a4_html.go retail-invoice layouts exactly, so every receipt surface agrees.
	if len(rec.Lines) > 0 {
		var totalQty float64
		for _, l := range rec.Lines {
			totalQty += l.Quantity
		}
		line("Total Quantity", fmt.Sprintf("%g", totalQty), "", 9)
		line("TOTAL ITEMS", fmt.Sprintf("%d", len(rec.Lines)), "", 9)
	}

	// Totals
	line("Subtotal", moneyLine(rec.Subtotal), "", 9)
	if rec.DiscountAmount > 0 {
		line("Discount", "-"+moneyLine(rec.DiscountAmount), "", 9)
	}
	if rec.VatEnabled && rec.TaxAmount > 0 {
		line(taxLabel(rec), moneyLine(rec.TaxAmount), "", 9)
	}
	for _, cr := range chargeRows(rec) {
		line(cr[0].(string), moneyLine(cr[1].(float64)), "", 9)
	}
	if rec.RoundOff > 0 {
		line("Round Off", moneyLine(rec.RoundOff), "", 9)
	}
	line(totalLabel(rec, ""), moneyLine(rec.TotalAmount), "B", 12)
	for _, vr := range vatSummaryRows(rec) {
		line(vr[0], vr[1], "", 8)
	}
	hr()

	// Payment
	if rec.PaymentMethod != "" {
		label := strings.ReplaceAll(rec.PaymentMethod, "_", " ")
		if rec.UseCase == "retail" {
			if pl := paymentMethodLabel(rec); pl != "" {
				label = pl
			}
		}
		line("Paid via", label, "", 9)
	}
	if rec.AmountPaid > 0 {
		line("Amount paid", moneyLine(rec.AmountPaid), "", 9)
	}
	if rec.AmountTendered > 0 && !(rec.UseCase == "retail" && rec.AmountTendered == rec.AmountPaid) {
		line("Tendered", moneyLine(rec.AmountTendered), "", 9)
	}
	if rec.ChangeDue > 0 {
		line("Change", moneyLine(rec.ChangeDue), "", 9)
	}
	if rec.BalanceDue > 0.004 || rec.BalanceDue < -0.004 {
		line("Balance Due", moneyLine(rec.BalanceDue), "", 9)
	}
	if rec.CustomerAccountBalance != nil {
		line(rec.CustomerAccountBalanceLabel, moneyLine(*rec.CustomerAccountBalance), "", 9)
	}

	// Payment display ("HOW TO PAY") — M-Pesa/bank details, same block as the HTML/ESC-POS receipts.
	if pm := rec.PaymentMethods; pm != nil {
		hr()
		center("HOW TO PAY", "B", 9)
		if pm.MpesaPaybill != "" {
			line("M-PESA Paybill", pm.MpesaPaybill, "", 9)
		}
		if pm.MpesaAccountRef != "" {
			line("Account No.", pm.MpesaAccountRef, "", 9)
		}
		if pm.MpesaTill != "" {
			line("M-PESA Till", pm.MpesaTill, "", 9)
		}
		if pm.MpesaPochi != "" {
			line("M-PESA Pochi", pm.MpesaPochi, "", 9)
		}
		if pm.AirtelMoneyNumber != "" {
			line("Airtel Money", pm.AirtelMoneyNumber, "", 9)
		}
		if pm.MtnMomoNumber != "" {
			line("MTN Mobile Money", pm.MtnMomoNumber, "", 9)
		}
		if pm.BankName != "" || pm.BankAccountNumber != "" {
			label := pm.BankName
			if label == "" {
				label = "Bank"
			}
			line(label, pm.BankAccountNumber, "", 9)
		}
		if pm.BankAccountName != "" {
			center(pm.BankAccountName, "", 8)
		}
	}

	// "KRA TIMS Details" fiscal block, adapted from the KRA-issued paper ETR receipt (see the
	// Jazaribu Retail reference): SCU ID + CU Inv No, then the verification QR, then — right
	// after, no other content between — the fiscal barcode below. The receipt SIGNATURE is
	// printed dash-chunked (spec §6.23.7 requires it in the clear on every receipt) — being
	// ALSO encoded in the QR doesn't make the printed plaintext line optional.
	if rec.EtimsInvoiceNumber != "" || rec.EtimsCuInvNo != "" {
		hr()
		center("KRA TIMS Details", "B", 9)
		line("Receipt Type", kraReceiptLabel(rec), "", 8)
		if rec.EtimsScuID != "" {
			line("SCU ID", rec.EtimsScuID, "", 8)
		}
		if rec.EtimsCuInvNo != "" {
			line("CU Inv No.", rec.EtimsCuInvNo, "", 8)
		} else if rec.EtimsInvoiceNumber != "" {
			line("eTIMS Inv", rec.EtimsInvoiceNumber, "", 8)
		}
		if rec.EtimsRcptSign != "" {
			line("Receipt Sign", printing.DashChunk(rec.EtimsRcptSign), "", 8)
		}
		if rec.EtimsInternalData != "" {
			line("Internal Data", printing.DashChunk(rec.EtimsInternalData), "", 8)
		}
		if rec.EtimsQRCodeURL != "" {
			if qrPNG, qerr := qrcode.Encode(rec.EtimsQRCodeURL, qrcode.Medium, 256); qerr == nil {
				const qrW = 22.0
				if info := pdf.RegisterImageOptionsReader("etimsqr", fpdf.ImageOptions{ImageType: "PNG"}, bytes.NewReader(qrPNG)); info != nil && info.Width() > 0 {
					// flow=false: the image must NOT auto-advance Y, because the SetY below already
					// advances past it by exactly qrW+1. flow=true here double-advanced Y (image height
					// PLUS the manual SetY), leaving a full QR-height blank gap before the barcode that
					// made the fiscal receipt needlessly long.
					pdf.ImageOptions("etimsqr", (pageW-qrW)/2, pdf.GetY()+1, qrW, qrW, false, fpdf.ImageOptions{ImageType: "PNG"}, 0, "")
					pdf.SetY(pdf.GetY() + qrW + 1)
				} else {
					pdf.ClearError()
				}
			}
		}
	}

	// Fiscal barcode: encodes rec.BarcodeValue (the eTIMS CU Invoice Number once fiscalised,
	// else the order number for non-fiscalised retail — ReceiptView.FiscalBarcodeValue, the
	// ONE place this decision is made; no longer independently regenerated here from OrderNumber).
	if rec.BarcodeValue != "" {
		if bcPNG, err := printing.Code128PNG(rec.BarcodeValue, 400, 70); err == nil {
			const bcW, bcH = 48.0, 10.0
			pdf.Ln(2)
			if info := pdf.RegisterImageOptionsReader("orderbarcode", fpdf.ImageOptions{ImageType: "PNG"}, bytes.NewReader(bcPNG)); info != nil && info.Width() > 0 {
				pdf.ImageOptions("orderbarcode", (pageW-bcW)/2, pdf.GetY(), bcW, bcH, true, fpdf.ImageOptions{ImageType: "PNG"}, 0, "")
				pdf.SetFont(font, "", 9)
				pdf.CellFormat(contentW, 4.5, rec.BarcodeValue, "", 1, "C", false, 0, "")
			} else {
				pdf.ClearError()
			}
		}
	}

	// Footer
	if rec.ReceiptFooter != "" {
		pdf.Ln(2)
		center(rec.ReceiptFooter, "I", 8)
	}

	// Platform-owner (Codevertex) advertisement — platform default ON, per-tenant opt-out.
	// Never below ~8pt — sub-7pt text disappears on low-quality/low-toner printers.
	if rec.ShowProviderFooter {
		lead, contact := providerFooter(rec)
		pdf.Ln(1)
		hr()
		center(lead, "B", 8.2)
		center(contact, "", 7.6)
	}
	if rec.IsCopy {
		pdf.Ln(2)
	}
	copyBanner()

	var buf bytes.Buffer
	if err := pdf.Output(&buf); err != nil {
		return nil, fmt.Errorf("render thermal receipt pdf: %w", err)
	}
	return buf.Bytes(), nil
}
