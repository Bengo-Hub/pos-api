package printing

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
)

// C12: a credit sale stamped with its paybill account reference prints that reference as the
// account number, so the customer pays straight onto the invoice. Other sales keep the outlet's.
func TestBuildReceiptView_PaybillAccountRef(t *testing.T) {
	paybill, outletRef := "600100", "SHOP"
	setting := &ent.OutletSetting{ShowPaymentInfoOnReceipt: true, MpesaPaybill: &paybill, MpesaAccountReference: &outletRef}
	order := func(meta map[string]any) *ent.POSOrder {
		return &ent.POSOrder{
			ID: uuid.New(), OrderNumber: "POS-77", Status: "completed", Currency: "KES",
			Subtotal: 500, TotalAmount: 500, CreatedAt: time.Now(), Metadata: meta,
		}
	}

	v := BuildReceiptView(order(map[string]any{"on_account": true, "paybill_account_ref": "POS-77"}), nil, nil, setting, ReceiptViewOpts{})
	if v.PaymentMethods == nil || v.PaymentMethods.MpesaAccountRef != "POS-77" || v.PaymentMethods.MpesaPaybill != paybill {
		t.Fatalf("credit sale should print its own reference: %+v", v.PaymentMethods)
	}

	v = BuildReceiptView(order(nil), nil, nil, setting, ReceiptViewOpts{})
	if v.PaymentMethods == nil || v.PaymentMethods.MpesaAccountRef != outletRef {
		t.Fatalf("other sales keep the outlet reference: %+v", v.PaymentMethods)
	}

	// No payment block configured: the reference still shows with the paybill unknown.
	v = BuildReceiptView(order(map[string]any{"paybill_account_ref": "POS-77"}), nil, nil, nil, ReceiptViewOpts{})
	if v.PaymentMethods == nil || v.PaymentMethods.MpesaAccountRef != "POS-77" {
		t.Fatalf("reference must print even without the outlet payment block: %+v", v.PaymentMethods)
	}
}
