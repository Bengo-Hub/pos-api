package approvals

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"modernc.org/sqlite"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/enttest"
	"github.com/bengobox/pos-service/internal/modules/tenantconfig"
)

type sqlite3Driver struct{ *sqlite.Driver }

func (d sqlite3Driver) Open(name string) (driver.Conn, error) { return d.Driver.Open(name) }

func init() { sql.Register("sqlite3", sqlite3Driver{Driver: &sqlite.Driver{}}) }

func setup(t *testing.T) (*ent.Client, *Service, uuid.UUID) {
	t.Helper()
	client := enttest.Open(t, "sqlite3", fmt.Sprintf("file:appr_%s?mode=memory&cache=shared&_pragma=foreign_keys(1)", uuid.NewString()))
	t.Cleanup(func() { client.Close() })
	tid := uuid.New()
	ladder := tenantconfig.DefaultApprovalLadder()
	ladder.Rules = append(ladder.Rules, tenantconfig.Rule{
		Action: tenantconfig.ActionCreditSale, MinAmount: 50000,
		Levels: []string{"branch_manager", "hq_accounts"}, ApprovalsPerLevel: 2,
	})
	raw, _ := json.Marshal(ladder)
	if err := tenantconfig.Customise(context.Background(), client, tid, tenantconfig.KeyApprovalLadder, raw); err != nil {
		t.Fatal(err)
	}
	return client, NewService(client, nil, nil), tid
}

func TestApprovalLadder_MultiLevelMultiApproverThenConsumeOnce(t *testing.T) {
	_, svc, tid := setup(t)
	ctx := context.Background()
	cashier := uuid.New()
	req, err := svc.Create(ctx, CreateInput{TenantID: tid, Action: tenantconfig.ActionCreditSale, Amount: 60000, RequestedBy: cashier})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(req.Levels) != "[branch_manager hq_accounts]" || req.ApprovalsPerLevel != 2 {
		t.Fatalf("routing: %v %d", req.Levels, req.ApprovalsPerLevel)
	}
	mgr1 := Approver{UserID: uuid.New(), Roles: []string{"manager"}, Method: "pin"}
	mgr2 := Approver{UserID: uuid.New(), Roles: []string{"store_manager"}, Method: "card"}
	acct1 := Approver{UserID: uuid.New(), Roles: []string{"accountant"}, Method: "session"}
	acct2 := Approver{UserID: uuid.New(), Roles: []string{"brand_manager"}, Method: "code"}

	if _, err := svc.Approve(ctx, tid, req.ID, Approver{UserID: cashier, Roles: []string{"manager"}}); !errors.Is(err, ErrOwnRequest) {
		t.Fatalf("own request: %v", err)
	}
	if _, err := svc.Approve(ctx, tid, req.ID, acct1); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("hq before branch: %v", err)
	}
	r, err := svc.Approve(ctx, tid, req.ID, mgr1)
	if err != nil || r.CurrentLevel != 0 {
		t.Fatalf("first branch approval should stay on level 0: %v %d", err, r.CurrentLevel)
	}
	if _, err := svc.Approve(ctx, tid, req.ID, mgr1); !errors.Is(err, ErrAlreadyVoted) {
		t.Fatalf("double vote: %v", err)
	}
	if _, ok := svc.Consume(ctx, tid, req.ID, cashier, tenantconfig.ActionCreditSale, 60000); ok {
		t.Fatal("pending request must not be consumable")
	}
	r, _ = svc.Approve(ctx, tid, req.ID, mgr2)
	if r.CurrentLevel != 1 {
		t.Fatalf("level should advance: %d", r.CurrentLevel)
	}
	_, _ = svc.Approve(ctx, tid, req.ID, acct1)
	r, err = svc.Approve(ctx, tid, req.ID, acct2)
	if err != nil || r.Status != "approved" {
		t.Fatalf("should be approved: %v %s", err, r.Status)
	}
	if _, ok := svc.Consume(ctx, tid, req.ID, cashier, tenantconfig.ActionCreditSale, 70000); ok {
		t.Fatal("a bigger amount than approved must not consume")
	}
	if _, ok := svc.Consume(ctx, tid, req.ID, uuid.New(), tenantconfig.ActionCreditSale, 60000); ok {
		t.Fatal("another cashier must not use someone else's approval")
	}
	if approver, ok := svc.Consume(ctx, tid, req.ID, cashier, tenantconfig.ActionCreditSale, 60000); !ok || approver != acct2.UserID {
		t.Fatalf("consume: %v %v", approver, ok)
	}
	if _, ok := svc.Consume(ctx, tid, req.ID, cashier, tenantconfig.ActionCreditSale, 60000); ok {
		t.Fatal("consumed twice")
	}
}

func TestApproval_CriticalNeedsOwnerAndDecline(t *testing.T) {
	_, svc, tid := setup(t)
	ctx := context.Background()
	req, _ := svc.Create(ctx, CreateInput{TenantID: tid, Action: tenantconfig.ActionCreditAboveLimit, Amount: 10, RequestedBy: uuid.New()})
	if !req.Critical || req.Levels[len(req.Levels)-1] != "owner" {
		t.Fatalf("critical routing: %v", req.Levels)
	}
	mgr := Approver{UserID: uuid.New(), Roles: []string{"manager"}}
	r, _ := svc.Approve(ctx, tid, req.ID, mgr)
	if r.Status != "pending" {
		t.Fatal("manager alone must not approve a critical action")
	}
	if _, err := svc.Decline(ctx, tid, req.ID, mgr, "x"); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("manager cannot decide at owner level: %v", err)
	}
	owner := Approver{UserID: uuid.New(), Roles: []string{"owner"}}
	if _, err := svc.Decline(ctx, tid, req.ID, owner, ""); err == nil {
		t.Fatal("decline needs a reason")
	}
	r, err := svc.Decline(ctx, tid, req.ID, owner, "over the customer's limit")
	if err != nil || r.Status != "declined" || r.DeclineReason == "" {
		t.Fatalf("decline: %v %+v", err, r)
	}
	inbox, _ := svc.List(ctx, tid, ListFilter{Status: "pending", ActorRoles: []string{"owner"}})
	if len(inbox) != 0 {
		t.Fatal("declined request still in inbox")
	}
}
