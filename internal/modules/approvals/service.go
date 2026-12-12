// Package approvals runs POS approval requests (C32): a cashier action beyond the till's limits is
// routed through the tenant's approval ladder and approved level by level. POS approvals are kept
// here only; other services keep their own approvals.
package approvals

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/audit"
	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/approvalrequest"
	"github.com/bengobox/pos-service/internal/ent/staffmember"
	"github.com/bengobox/pos-service/internal/modules/tenantconfig"
)

// Errors the HTTP layer maps to status codes.
var (
	ErrNotFound     = errors.New("approval request not found")
	ErrNotPending   = errors.New("approval request is no longer pending")
	ErrNotAllowed   = errors.New("you cannot approve at this level")
	ErrOwnRequest   = errors.New("you cannot approve your own request")
	ErrAlreadyVoted = errors.New("you already approved this level")
)

// Service creates, decides and consumes approval requests.
type Service struct {
	client *ent.Client
	log    *zap.Logger
	audit  *audit.Service
	now    func() time.Time
}

// NewService builds the service; auditSvc may be nil in tests.
func NewService(client *ent.Client, log *zap.Logger, auditSvc *audit.Service) *Service {
	if log == nil {
		log = zap.NewNop()
	}
	return &Service{client: client, log: log, audit: auditSvc, now: time.Now}
}

// Ladder returns the tenant's approval ladder.
func (s *Service) Ladder(ctx context.Context, tid uuid.UUID) tenantconfig.ApprovalLadder {
	l := tenantconfig.DefaultApprovalLadder()
	if err := tenantconfig.Decode(ctx, s.client, tid, tenantconfig.KeyApprovalLadder, &l); err != nil {
		s.log.Warn("approval ladder: using default", zap.Error(err))
		return tenantconfig.DefaultApprovalLadder()
	}
	return l
}

// Limits returns the tenant's cashier limits.
func (s *Service) Limits(ctx context.Context, tid uuid.UUID) tenantconfig.CashierLimits {
	c := tenantconfig.DefaultCashierLimits()
	if err := tenantconfig.Decode(ctx, s.client, tid, tenantconfig.KeyCashierLimits, &c); err != nil {
		return tenantconfig.DefaultCashierLimits()
	}
	return c
}

// CreateInput describes the action waiting for approval.
type CreateInput struct {
	TenantID    uuid.UUID
	OutletID    *uuid.UUID
	DeviceID    string
	Action      string
	Amount      float64
	Currency    string
	RequestedBy uuid.UUID
	Name        string
	Reason      string
	EntityType  string
	EntityID    string
	Context     map[string]any
}

// Create routes the action through the ladder and stores the pending request.
func (s *Service) Create(ctx context.Context, in CreateInput) (*ent.ApprovalRequest, error) {
	in.Action = strings.TrimSpace(in.Action)
	if in.Action == "" {
		return nil, fmt.Errorf("action is required")
	}
	if in.Amount < 0 {
		return nil, fmt.Errorf("amount cannot be negative")
	}
	ladder := s.Ladder(ctx, in.TenantID)
	levels, perLevel, critical := ladder.Route(in.Action, in.Amount)
	expiry := ladder.ExpiryMinutes
	if expiry <= 0 {
		expiry = 240
	}
	c := s.client.ApprovalRequest.Create().
		SetTenantID(in.TenantID).SetNillableOutletID(in.OutletID).SetDeviceID(in.DeviceID).
		SetAction(in.Action).SetAmount(in.Amount).SetCurrency(in.Currency).
		SetRequestedBy(in.RequestedBy).SetRequestedByName(in.Name).SetReason(in.Reason).
		SetEntityType(in.EntityType).SetEntityID(in.EntityID).
		SetLevels(levels).SetApprovalsPerLevel(perLevel).SetCritical(critical).
		SetApprovals([]map[string]any{}).
		SetExpiresAt(s.now().Add(time.Duration(expiry) * time.Minute))
	if in.Context != nil {
		c.SetContext(in.Context)
	}
	req, err := c.Save(ctx)
	if err != nil {
		return nil, err
	}
	s.record(ctx, req, in.RequestedBy, "approval.requested", in.Reason, nil, map[string]any{
		"action": req.Action, "amount": req.Amount, "levels": levels, "critical": critical,
	})
	return req, nil
}

// Approver is who decides, and how they proved it.
type Approver struct {
	UserID uuid.UUID
	Name   string
	Roles  []string
	Method string // session | pin | card | code
}

// ResolveStaffRole fills an approver's role from their staff record (step-up and code approvals
// only carry a user id).
func (s *Service) ResolveStaffRole(ctx context.Context, tid uuid.UUID, a *Approver) {
	m, err := s.client.StaffMember.Query().
		Where(staffmember.TenantID(tid), staffmember.UserID(a.UserID), staffmember.IsActive(true)).
		First(ctx)
	if err != nil {
		return
	}
	a.Roles = append(a.Roles, m.Role)
	if a.Name == "" {
		a.Name = m.Name
	}
}

func (s *Service) load(ctx context.Context, tid, id uuid.UUID) (*ent.ApprovalRequest, error) {
	req, err := s.client.ApprovalRequest.Query().
		Where(approvalrequest.ID(id), approvalrequest.TenantID(tid)).Only(ctx)
	if ent.IsNotFound(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if req.Status == approvalrequest.StatusPending && s.now().After(req.ExpiresAt) {
		req, _ = req.Update().SetStatus(approvalrequest.StatusExpired).Save(ctx)
	}
	return req, nil
}

// CanAct reports whether an approver with these roles may decide the request at its current level.
func CanAct(l tenantconfig.ApprovalLadder, req *ent.ApprovalRequest, roles []string) bool {
	if req.CurrentLevel >= len(req.Levels) {
		return false
	}
	level := req.Levels[req.CurrentLevel]
	for _, r := range roles {
		if l.CanApprove(level, r) {
			return true
		}
	}
	return false
}

// Approve records one approval at the current level and moves the request up the ladder.
func (s *Service) Approve(ctx context.Context, tid, id uuid.UUID, a Approver) (*ent.ApprovalRequest, error) {
	req, err := s.load(ctx, tid, id)
	if err != nil {
		return nil, err
	}
	if req.Status != approvalrequest.StatusPending {
		return nil, ErrNotPending
	}
	if a.UserID == req.RequestedBy {
		return nil, ErrOwnRequest
	}
	ladder := s.Ladder(ctx, tid)
	if !CanAct(ladder, req, a.Roles) {
		return nil, ErrNotAllowed
	}
	level := req.Levels[req.CurrentLevel]
	votes := 0
	for _, ap := range req.Approvals {
		if ap["level"] == level {
			if ap["user_id"] == a.UserID.String() {
				return nil, ErrAlreadyVoted
			}
			votes++
		}
	}
	approvals := append(append([]map[string]any{}, req.Approvals...), map[string]any{
		"level": level, "user_id": a.UserID.String(), "name": a.Name, "method": a.Method,
		"at": s.now().UTC().Format(time.RFC3339),
	})
	votes++
	next := req.CurrentLevel
	status := approvalrequest.StatusPending
	if votes >= req.ApprovalsPerLevel {
		next++
		if next >= len(req.Levels) {
			status = approvalrequest.StatusApproved
		}
	}
	upd := s.client.ApprovalRequest.Update().
		Where(approvalrequest.ID(req.ID), approvalrequest.StatusEQ(approvalrequest.StatusPending),
			approvalrequest.CurrentLevel(req.CurrentLevel)).
		SetApprovals(approvals).SetCurrentLevel(next).SetStatus(status)
	if status == approvalrequest.StatusApproved {
		upd.SetDecidedBy(a.UserID).SetDecidedAt(s.now())
	}
	n, err := upd.Save(ctx)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrNotPending // someone else moved it on in the meantime
	}
	s.record(ctx, req, a.UserID, "approval.approved", "",
		map[string]any{"status": string(req.Status), "current_level": req.CurrentLevel},
		map[string]any{"status": string(status), "current_level": next, "level": level, "method": a.Method})
	return s.client.ApprovalRequest.Get(ctx, req.ID)
}

// Decline ends the request with a reason.
func (s *Service) Decline(ctx context.Context, tid, id uuid.UUID, a Approver, reason string) (*ent.ApprovalRequest, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, fmt.Errorf("a reason is required")
	}
	req, err := s.load(ctx, tid, id)
	if err != nil {
		return nil, err
	}
	if req.Status != approvalrequest.StatusPending {
		return nil, ErrNotPending
	}
	if !CanAct(s.Ladder(ctx, tid), req, a.Roles) {
		return nil, ErrNotAllowed
	}
	n, err := s.client.ApprovalRequest.Update().
		Where(approvalrequest.ID(req.ID), approvalrequest.StatusEQ(approvalrequest.StatusPending)).
		SetStatus(approvalrequest.StatusDeclined).SetDeclineReason(reason).
		SetDecidedBy(a.UserID).SetDecidedAt(s.now()).Save(ctx)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrNotPending
	}
	s.record(ctx, req, a.UserID, "approval.declined", reason,
		map[string]any{"status": string(req.Status)}, map[string]any{"status": "declined", "method": a.Method})
	return s.client.ApprovalRequest.Get(ctx, req.ID)
}

// Cancel lets the requester withdraw a pending request.
func (s *Service) Cancel(ctx context.Context, tid, id, userID uuid.UUID) (*ent.ApprovalRequest, error) {
	req, err := s.load(ctx, tid, id)
	if err != nil {
		return nil, err
	}
	if req.RequestedBy != userID {
		return nil, ErrNotAllowed
	}
	if req.Status != approvalrequest.StatusPending {
		return nil, ErrNotPending
	}
	if err := req.Update().SetStatus(approvalrequest.StatusCancelled).Exec(ctx); err != nil {
		return nil, err
	}
	s.record(ctx, req, userID, "approval.cancelled", "", map[string]any{"status": "pending"}, map[string]any{"status": "cancelled"})
	return s.client.ApprovalRequest.Get(ctx, req.ID)
}

// Consume uses an approved request once for the action it was raised for. The action may not be
// bigger than what was approved, and only the person who raised it may use it (by). Returns the
// final approver.
func (s *Service) Consume(ctx context.Context, tid, id, by uuid.UUID, action string, amount float64) (uuid.UUID, bool) {
	req, err := s.load(ctx, tid, id)
	if err != nil || req.Status != approvalrequest.StatusApproved || req.Action != action || amount > req.Amount+0.01 ||
		req.RequestedBy != by {
		return uuid.Nil, false
	}
	n, err := s.client.ApprovalRequest.Update().
		Where(approvalrequest.ID(req.ID), approvalrequest.StatusEQ(approvalrequest.StatusApproved)).
		SetStatus(approvalrequest.StatusConsumed).SetConsumedAt(s.now()).Save(ctx)
	if err != nil || n == 0 {
		return uuid.Nil, false
	}
	approver := uuid.Nil
	if req.DecidedBy != nil {
		approver = *req.DecidedBy
	}
	return approver, true
}

// ListFilter narrows the inbox.
type ListFilter struct {
	Status      string
	RequestedBy *uuid.UUID
	ActorRoles  []string // when set, only requests this person can decide now
	Limit       int
}

// List returns requests for the inbox, newest first.
func (s *Service) List(ctx context.Context, tid uuid.UUID, f ListFilter) ([]*ent.ApprovalRequest, error) {
	q := s.client.ApprovalRequest.Query().Where(approvalrequest.TenantID(tid))
	if f.Status != "" {
		q = q.Where(approvalrequest.StatusEQ(approvalrequest.Status(f.Status)))
	}
	if f.RequestedBy != nil {
		q = q.Where(approvalrequest.RequestedBy(*f.RequestedBy))
	}
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := q.Order(ent.Desc(approvalrequest.FieldCreatedAt)).Limit(limit).All(ctx)
	if err != nil || f.ActorRoles == nil {
		return rows, err
	}
	ladder := s.Ladder(ctx, tid)
	out := rows[:0]
	for _, r := range rows {
		if r.Status == approvalrequest.StatusPending && s.now().After(r.ExpiresAt) {
			continue
		}
		if CanAct(ladder, r, f.ActorRoles) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *Service) record(ctx context.Context, req *ent.ApprovalRequest, actor uuid.UUID, action, reason string, before, after map[string]any) {
	if s.audit == nil {
		return
	}
	amt := req.Amount
	s.audit.Record(ctx, audit.Entry{
		TenantID: req.TenantID, OutletID: req.OutletID, ActorUserID: actor,
		Action: action, EntityType: "approval_request", EntityID: req.ID.String(),
		Reason: reason, Before: before, After: after, Amount: &amt,
	})
}
