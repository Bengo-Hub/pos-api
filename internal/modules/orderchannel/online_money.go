package orderchannel

// Metadata keys of an online order's money, as ordering last reported it. ordering owns this money;
// the POS only shows it and counts it against the bill.
const (
	MetaPrepaid       = "prepaid"            // the customer paid online (a changed order can still owe a balance)
	MetaAmountDue     = "amount_due"         // what is still to collect before or at hand-over
	MetaGrandTotal    = "online_grand_total" // the order total in ordering
	MetaAmountPaid    = "online_amount_paid" // what ordering holds, once the order's items were changed
	MetaPaymentStatus = "payment_status"
)

// PaidOnline is the money the customer already paid online for an order whose bill is total. It
// counts against the bill like a payment at the till. Zero for till orders and for online orders
// that are not paid yet.
func PaidOnline(meta map[string]any, total float64) float64 {
	if !IsOnline(meta) {
		return 0
	}
	if prepaid, _ := meta[MetaPrepaid].(bool); !prepaid {
		return 0
	}
	if paid, ok := meta[MetaAmountPaid].(float64); ok {
		return paid
	}
	if t, _ := meta[MetaGrandTotal].(float64); t > 0 {
		return t
	}
	return total
}

// AmountDue is what the customer still pays for an online order before or at hand-over.
func AmountDue(meta map[string]any) float64 {
	due, _ := meta[MetaAmountDue].(float64)
	return due
}
