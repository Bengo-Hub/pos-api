package payments

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/posorder"
	"github.com/bengobox/pos-service/internal/modules/tenantconfig"
	"github.com/bengobox/pos-service/internal/modules/treasury"
)

// C12: a credit sale gets a paybill account reference built from the tenant's configured format.
// pos-api registers it with treasury as a C2B account route; when the customer pays the paybill
// with that reference, treasury announces the payment (treasury.c2b.payment_routed) and pos-api
// settles the sale through the same claim and settle-credit path a cashier uses.

// PaybillRefMetaKey holds the reference on the order's metadata (printed on the receipt).
const PaybillRefMetaKey = "paybill_account_ref"

// C2BRouteReferenceType is the route type treasury hands back to pos-api instead of booking it.
const C2BRouteReferenceType = "pos_credit_sale"

// C2BRouteSource is the source_service of pos-api's routes.
const C2BRouteSource = "pos-api"

// paybillAccountRef renders the tenant's reference for a credit sale; ok is false when the tenant
// has not enabled it.
func (s *Service) paybillAccountRef(ctx context.Context, order *ent.POSOrder) (string, tenantconfig.C2BAccountRef, bool) {
	cfg, err := tenantconfig.C2BAccountRefSetting.For(ctx, s.client, order.TenantID)
	if err != nil {
		s.log.Warn("paybill reference setting not read", zap.String("order", order.OrderNumber), zap.Error(err))
	}
	if err != nil || !cfg.Enabled {
		return "", cfg, false
	}
	outletCode := ""
	if o, err := s.client.Outlet.Get(ctx, order.OutletID); err == nil {
		outletCode = o.Code
	}
	ref, err := cfg.Reference(order.OrderNumber, outletCode)
	if err != nil {
		s.log.Warn("paybill reference not built", zap.String("order", order.OrderNumber), zap.Error(err))
		return "", cfg, false
	}
	return ref, cfg, true
}

// registerPaybillRoute tells treasury about the reference, off the request path (best-effort: the
// sale is already booked; without the route the payment simply waits in the C2B inbox as before).
func (s *Service) registerPaybillRoute(tenantSlug string, orderID uuid.UUID, ref, shortcode, status string) {
	if s.treasuryClient == nil || tenantSlug == "" || ref == "" {
		return
	}
	go func() {
		defer func() { _ = recover() }()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := s.treasuryClient.UpsertC2BAccountRoute(ctx, tenantSlug, treasury.C2BAccountRoute{
			AccountRef: ref, Shortcode: shortcode, SourceService: C2BRouteSource,
			ReferenceType: C2BRouteReferenceType, ReferenceID: orderID.String(), Status: status,
		}); err != nil {
			s.log.Warn("paybill route not registered", zap.String("ref", ref), zap.Error(err))
		}
	}()
}

// RoutedC2BPayment is a paybill payment treasury matched to one of pos-api's routes.
type RoutedC2BPayment struct {
	TenantID   uuid.UUID
	TenantSlug string
	OrderID    uuid.UUID
	TransID    string
	Amount     float64
	TransTime  string // Daraja yyyyMMddHHmmss, when known
}

// ClaimFunc binds an inbox payment to a sale in treasury (treasury.Client.ClaimC2BPayment).
type ClaimFunc func(ctx context.Context, tenantSlug, transID, posOrderID string) (json.RawMessage, error)

// SettleRoutedC2BPayment settles a credit sale from a paybill payment that carried its reference:
// it claims the inbox row in treasury (so it cannot be claimed twice), then records the payment
// through SettleCreditPayment. A sale already fully paid is left alone and the payment stays in
// the inbox for a person to place.
func (s *Service) SettleRoutedC2BPayment(ctx context.Context, p RoutedC2BPayment, claim ClaimFunc) error {
	order, err := s.client.POSOrder.Query().Where(posorder.ID(p.OrderID), posorder.TenantID(p.TenantID)).Only(ctx)
	if err != nil {
		return fmt.Errorf("routed c2b: order: %w", err)
	}
	if on, _ := order.Metadata["on_account"].(bool); !on {
		return fmt.Errorf("routed c2b: order %s is not a credit sale", order.OrderNumber)
	}
	collected, _, err := s.RecomputePaidTotal(ctx, order.ID)
	if err != nil {
		return err
	}
	if order.TotalAmount-collected <= 0.01 {
		s.log.Info("routed c2b: sale already settled; payment left in the inbox",
			zap.String("order", order.OrderNumber), zap.String("trans_id", p.TransID))
		return nil
	}
	resp, err := claim(ctx, p.TenantSlug, p.TransID, order.ID.String())
	if err != nil {
		return fmt.Errorf("routed c2b: claim %s: %w", p.TransID, err)
	}
	amount := p.Amount
	var claimed struct {
		Amount string `json:"amount"`
	}
	if json.Unmarshal(resp, &claimed) == nil && claimed.Amount != "" {
		if v, perr := strconv.ParseFloat(claimed.Amount, 64); perr == nil && v > 0 {
			amount = v
		}
	}
	var occurred *time.Time
	if t, terr := time.ParseInLocation("20060102150405", strings.TrimSpace(p.TransTime), time.FixedZone("EAT", 3*3600)); terr == nil && t.Before(time.Now()) {
		occurred = &t
	}
	settle := s.SettleCreditPayment
	if s.settleRoutedOverride != nil {
		settle = s.settleRoutedOverride
	}
	_, err = settle(ctx, SettleCreditRequest{
		TenantID: p.TenantID, TenantSlug: p.TenantSlug, OrderID: order.ID,
		TenderMethod: "mpesa", Amount: amount, ExternalRef: p.TransID,
		Currency: order.Currency, OccurredAt: occurred,
	})
	return err
}
