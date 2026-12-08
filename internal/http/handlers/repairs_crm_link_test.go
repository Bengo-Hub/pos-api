package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/modules/customers"
	repairsmod "github.com/bengobox/pos-service/internal/modules/repairs"
)

type fakeLinker struct {
	id    uuid.UUID
	err   error
	calls int
}

func (f *fakeLinker) Link(_ context.Context, _ uuid.UUID, phone, _, name string) (customers.Identity, error) {
	f.calls++
	if f.err != nil {
		return customers.Identity{Phone: phone, Name: name}, f.err
	}
	return customers.Identity{CrmContactID: &f.id, Phone: "+254712345678", Name: name}, nil
}

// A repair job's customer is the CRM contact, linked at intake; the erasure check sees it; a CRM
// that cannot be reached leaves the job with its snapshot only (8 December 2026).
func TestRepairIntakeLinksTheCRMContact(t *testing.T) {
	client := openSQLiteTestClient(t, "repair_crm")
	ctx := context.Background()
	tid := uuid.New()
	linker := &fakeLinker{id: uuid.New()}
	h := NewRepairHandler(zap.NewNop(), client).WithCustomers(linker)

	job, err := h.svc.Create(ctx, tid, repairsmod.CreateInput{CustomerPhone: "0712 345 678", CustomerName: "Otieno (phone repair)",
		DeviceDescription: "Tecno Spark", EstimatedCost: decimal.NewFromInt(1500)})
	if err != nil {
		t.Fatal(err)
	}
	if job.CrmContactID == nil || *job.CrmContactID != linker.id || job.CustomerPhone != "+254712345678" || job.CustomerName != "Otieno (phone repair)" {
		t.Fatalf("job not linked as expected: %+v", job)
	}
	if ok, err := CRMContactReferenced(ctx, client, linker.id); err != nil || !ok {
		t.Fatalf("the erasure check must see the repair job: %v %v", ok, err)
	}

	down := &fakeLinker{err: errors.New("crm down")}
	h2 := NewRepairHandler(zap.NewNop(), client).WithCustomers(down)
	job2, err := h2.svc.Create(ctx, tid, repairsmod.CreateInput{CustomerPhone: "0722000000", CustomerName: "Walk-in"})
	if err != nil || job2.CrmContactID != nil || job2.CustomerPhone != "0722000000" {
		t.Fatalf("a CRM outage must not block intake: %v %+v", err, job2)
	}
}
