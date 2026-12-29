package staffcredit

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent/enttest"
)

// The HR record sets the employee number, and a person who left the company is deactivated at the
// till. A return to staff does not activate them by itself: that takes a seat of the plan.
func TestSyncEmployee(t *testing.T) {
	client := enttest.Open(t, "sqlite3", fmt.Sprintf("file:staffcredit_employee_%s?mode=memory&cache=shared", uuid.NewString()))
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	svc := &Service{db: client, log: zap.NewNop()}
	tenant, login := uuid.New(), uuid.New()
	cashier := client.StaffMember.Create().SetTenantID(tenant).SetUserID(login).SetName("Amina").SaveX(ctx)
	other := client.StaffMember.Create().SetTenantID(uuid.New()).SetUserID(login).SetName("Amina elsewhere").SaveX(ctx)

	for _, step := range []struct {
		name, number string
		left, active bool
	}{
		{"on staff", "E-7", false, true},
		{"left", "E-7", true, false},
		{"back on staff", "E-7", false, false},
	} {
		if err := svc.SyncEmployee(ctx, tenant, login, step.number, step.left); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		m := client.StaffMember.GetX(ctx, cashier.ID)
		if m.IsActive != step.active || m.ErpEmployeeNumber == nil || *m.ErpEmployeeNumber != step.number {
			t.Fatalf("%s: active %v (want %v), number %v", step.name, m.IsActive, step.active, m.ErpEmployeeNumber)
		}
	}
	if m := client.StaffMember.GetX(ctx, other.ID); !m.IsActive || m.ErpEmployeeNumber != nil {
		t.Fatal("the same person's place in another company changed")
	}

	// Somebody without a staff number still loses the till, and an unknown person changes nothing.
	client.StaffMember.UpdateOneID(cashier.ID).SetIsActive(true).ExecX(ctx)
	if err := svc.SyncEmployee(ctx, tenant, login, "", true); err != nil || client.StaffMember.GetX(ctx, cashier.ID).IsActive {
		t.Fatalf("left without a staff number: still active (%v)", err)
	}
	if err := svc.SyncEmployee(ctx, tenant, uuid.New(), "E-9", true); err != nil {
		t.Fatal(err)
	}
}
