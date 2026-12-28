package orders

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/bengobox/pos-service/internal/ent"
	entoverride "github.com/bengobox/pos-service/internal/ent/poscatalogoverride"
	"github.com/bengobox/pos-service/internal/modules/kdsroute"
)

// lineBatch is lines about to join an existing order, with everything they need looked up (variant,
// tax, kitchen station) before the transaction that saves them starts.
type lineBatch struct {
	lines    []OrderLineInput
	taxes    []resolvedLineTax
	stations map[string]uuid.UUID // station a SKU is pinned to
	router   *kdsroute.Router
}

// prepareLines resolves new lines the same way CreateOrder does, so a line added later carries its
// VAT (the outlet's fallback rate included) and its kitchen station like the first ones.
func (s *Service) prepareLines(ctx context.Context, tenantID uuid.UUID, tenantSlug string, outletID uuid.UUID, lines []OrderLineInput) lineBatch {
	s.StampLineVariants(ctx, tenantID, lines)

	skus := make([]string, 0, len(lines))
	for _, l := range lines {
		if l.SKU != "" {
			skus = append(skus, l.SKU)
		}
	}
	stations := make(map[string]uuid.UUID)
	if len(skus) > 0 {
		overrides, _ := s.client.POSCatalogOverride.Query().
			Where(
				entoverride.TenantID(tenantID),
				entoverride.InventorySkuIn(skus...),
				entoverride.KdsStationIDNotNil(),
			).All(ctx)
		for _, o := range overrides {
			if o.KdsStationID != nil {
				stations[o.InventorySku] = *o.KdsStationID
			}
		}
	}
	return lineBatch{
		lines:    lines,
		taxes:    s.ResolveLineTaxes(ctx, tenantID, tenantSlug, lines, s.OutletFallbackTax(ctx, outletID)),
		stations: stations,
		router:   s.kdsRouter(ctx, tenantID, outletID),
	}
}

// saveLines writes a prepared batch onto an order inside tx. Every line is stamped with its station,
// so reports never have to work the routing out again. addedAt drives time-based offers.
func (s *Service) saveLines(ctx context.Context, tx *ent.Tx, tenantID, orderID uuid.UUID, batch lineBatch, addedAt time.Time) ([]*ent.POSOrderLine, error) {
	saved := make([]*ent.POSOrderLine, 0, len(batch.lines))
	for i, l := range batch.lines {
		lineTotal := decimal.NewFromFloat(l.TotalPrice)
		if lineTotal.IsZero() {
			lineTotal = decimal.NewFromFloat(l.UnitPrice).Mul(decimal.NewFromFloat(l.Quantity))
		}
		meta := l.Metadata
		if meta == nil {
			meta = map[string]any{}
		}
		tax := batch.taxes[i]
		create := tx.POSOrderLine.Create().
			SetOrderID(orderID).
			SetCreatedAt(addedAt).
			SetCatalogItemID(l.CatalogItemID).
			SetSku(l.SKU).
			SetName(l.Name).
			SetCategory(l.Category).
			SetQuantity(l.Quantity).
			SetUnitPrice(l.UnitPrice).
			SetTotalPrice(lineTotal.InexactFloat64()).
			SetPriceIncludesTax(tax.Inclusive).
			SetCourseNumber(l.CourseNumber).
			SetMetadata(meta)
		if tax.CodeID != "" {
			create = create.SetTaxCodeID(tax.CodeID)
		}
		if tax.KRACode != "" {
			create = create.SetTaxKraCode(tax.KRACode)
		}
		if tax.Rate > 0 {
			create = create.SetTaxRate(tax.Rate)
		}
		if tax.Amount > 0 {
			create = create.SetTaxAmount(tax.Amount)
		}
		var pinned *uuid.UUID
		if id, ok := batch.stations[l.SKU]; ok {
			pinned = &id
		}
		if station := batch.router.OwnerOrFallback(l.Name, l.Category, pinned); station != nil {
			create = create.SetKdsStationID(*station)
		}
		line, err := create.Save(ctx)
		if err != nil {
			return nil, fmt.Errorf("orders: create line: %w", err)
		}
		if err := s.createLineModifiers(ctx, tx, tenantID, line.ID, l.Modifiers); err != nil {
			return nil, err
		}
		saved = append(saved, line)
	}
	return saved, nil
}
