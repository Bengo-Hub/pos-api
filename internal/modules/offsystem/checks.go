// Package offsystem holds the checks for off-system receipt sheets (C11): hand-written sales
// keyed in from a receipt book page, flagged before an approver posts them.
package offsystem

import (
	"math"
	"strconv"
	"strings"
)

// Line flags. Blocking flags stop approval until the line is fixed; a warning does not.
const (
	FlagDuplicate       = "duplicate"         // same number, amount and customer was already posted
	FlagRepeatedInSheet = "repeated_in_sheet" // the receipt number appears twice on this sheet
	FlagOutOfSeries     = "out_of_series"     // number outside the receipt book's series
	FlagAmountMismatch  = "amount_mismatch"   // items do not add up to the line amount
	FlagNoItems         = "no_items"          // warning: posts revenue without moving stock
	FlagBadAmount       = "bad_amount"        // amount is zero or negative
)

// Blocking reports whether a flag stops approval.
func Blocking(flag string) bool { return flag != FlagNoItems }

// Item is one product on a hand-written receipt.
type Item struct {
	SKU       string  `json:"sku"`
	Name      string  `json:"name"`
	Quantity  float64 `json:"quantity"`
	UnitPrice float64 `json:"unit_price"`
}

// Line is a receipt as the checks see it.
type Line struct {
	ID            string
	ReceiptNumber string
	CustomerName  string
	CustomerPhone string
	Amount        float64
	Items         []Item
}

// Series is the receipt book range; nil ends mean open.
type Series struct {
	Start *int
	End   *int
}

// DedupeKey is the identity of a posted receipt: number, amount and customer. Separators and case
// in the number and customer are ignored, and the amount is compared to the cent.
func DedupeKey(number string, amount float64, customer string) string {
	norm := func(s string) string {
		var b strings.Builder
		for _, r := range strings.ToUpper(s) {
			if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
				b.WriteRune(r)
			}
		}
		return b.String()
	}
	return norm(number) + "|" + strconv.FormatInt(int64(math.Round(amount*100)), 10) + "|" + norm(customer)
}

// ItemsTotal adds up a line's items.
func ItemsTotal(items []Item) float64 {
	var t float64
	for _, it := range items {
		t += it.Quantity * it.UnitPrice
	}
	return math.Round(t*100) / 100
}

// Flags computes each line's flags. posted holds the dedupe keys of receipts already posted for
// the tenant (from earlier approved sheets).
func Flags(lines []Line, series Series, posted map[string]bool) map[string][]string {
	count := map[string]int{}
	for _, l := range lines {
		count[strings.ToUpper(strings.TrimSpace(l.ReceiptNumber))]++
	}
	out := make(map[string][]string, len(lines))
	for _, l := range lines {
		var f []string
		num := strings.ToUpper(strings.TrimSpace(l.ReceiptNumber))
		if count[num] > 1 {
			f = append(f, FlagRepeatedInSheet)
		}
		if series.Start != nil || series.End != nil {
			n, err := strconv.Atoi(num)
			if err != nil || (series.Start != nil && n < *series.Start) || (series.End != nil && n > *series.End) {
				f = append(f, FlagOutOfSeries) // outside the book, or not a number at all
			}
		}
		if posted[DedupeKey(l.ReceiptNumber, l.Amount, firstNonEmpty(l.CustomerPhone, l.CustomerName))] {
			f = append(f, FlagDuplicate)
		}
		if l.Amount <= 0 {
			f = append(f, FlagBadAmount)
		}
		if len(l.Items) == 0 {
			f = append(f, FlagNoItems)
		} else if math.Abs(ItemsTotal(l.Items)-l.Amount) > 0.01 {
			f = append(f, FlagAmountMismatch)
		}
		out[l.ID] = f
	}
	return out
}

// Reconciliation compares the sheet total, the sum of its lines and the bank, when known.
type Reconciliation struct {
	SheetTotal     float64  `json:"sheet_total"`
	LinesTotal     float64  `json:"lines_total"`
	BankTotal      *float64 `json:"bank_total,omitempty"`
	SheetVsLines   float64  `json:"sheet_vs_lines"`
	LinesVsBank    *float64 `json:"lines_vs_bank,omitempty"`
	Balanced       bool     `json:"balanced"`
	BlockingFlags  int      `json:"blocking_flags"`
	WarningFlags   int      `json:"warning_flags"`
	ReadyToApprove bool     `json:"ready_to_approve"`
}

// Reconcile works out the totals and whether the sheet can be approved.
func Reconcile(sheetTotal float64, bankTotal *float64, lines []Line, flags map[string][]string, tolerance float64) Reconciliation {
	var lt float64
	for _, l := range lines {
		lt += l.Amount
	}
	lt = math.Round(lt*100) / 100
	r := Reconciliation{SheetTotal: sheetTotal, LinesTotal: lt, BankTotal: bankTotal,
		SheetVsLines: math.Round((sheetTotal-lt)*100) / 100}
	r.Balanced = math.Abs(r.SheetVsLines) <= tolerance
	if bankTotal != nil {
		d := math.Round((lt-*bankTotal)*100) / 100
		r.LinesVsBank = &d
		r.Balanced = r.Balanced && math.Abs(d) <= tolerance
	}
	for _, fs := range flags {
		for _, f := range fs {
			if Blocking(f) {
				r.BlockingFlags++
			} else {
				r.WarningFlags++
			}
		}
	}
	r.ReadyToApprove = len(lines) > 0 && r.BlockingFlags == 0 && math.Abs(r.SheetVsLines) <= tolerance
	return r
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
