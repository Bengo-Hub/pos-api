package payments

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/modules/orders"
)

// The till must be told when a payment did not cover the order. Orders 001719 and 001721 on
// alpha-china-market (2026-12-29) took 1,600 against an 1,800 order, the till showed them as paid,
// and staff rang the sale up again when they found it unpaid.
func TestOrderBalance(t *testing.T) {
	type pay struct {
		amount         float64
		status, method string
	}
	tests := []struct {
		name            string
		orderStatus     string
		pays            []pay
		wantOutstanding float64
	}{
		{"nothing paid", orders.StatusDraft, nil, 1800},
		{"short payment", orders.StatusDraft, []pay{{1600, StatusCompleted, "mpesa_manual"}}, 200},
		{"an online payment still pending is not money yet", orders.StatusDraft, []pay{{1800, StatusPending, "payhero"}}, 1800},
		{"paid in full", orders.StatusCompleted, []pay{{1800, StatusCompleted, "cash"}}, 0},
		{"credit sale closes the order with the money still in receivables", orders.StatusCompleted, []pay{{1800, StatusCompleted, TenderOnAccount}}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, client := newTestPaymentsService(t)
			ctx := context.Background()
			tid := uuid.New()
			order, err := client.POSOrder.Create().
				SetTenantID(tid).SetOutletID(uuid.New()).SetDeviceID(uuid.New()).SetUserID(uuid.New()).
				SetOrderNumber("ORD-" + uuid.NewString()[:8]).SetStatus(tt.orderStatus).
				SetSubtotal(1800).SetTaxTotal(0).SetTotalAmount(1800).
				Save(ctx)
			if err != nil {
				t.Fatalf("seed order: %v", err)
			}
			for _, p := range tt.pays {
				if _, err := client.POSPayment.Create().
					SetOrderID(order.ID).SetTenderID(uuid.New()).SetAmount(p.amount).SetCurrency("KES").SetStatus(p.status).
					SetPaymentData(map[string]any{"method": p.method}).
					Save(ctx); err != nil {
					t.Fatalf("seed payment: %v", err)
				}
			}

			got, err := svc.OrderBalance(ctx, tid, order.ID)
			if err != nil {
				t.Fatalf("OrderBalance: %v", err)
			}
			if got.Status != tt.orderStatus || got.Outstanding != tt.wantOutstanding {
				t.Fatalf("got %+v, want status %s outstanding %v", got, tt.orderStatus, tt.wantOutstanding)
			}
			if _, err := svc.OrderBalance(ctx, uuid.New(), order.ID); err == nil {
				t.Fatal("another tenant read this order's balance")
			}
		})
	}
}
