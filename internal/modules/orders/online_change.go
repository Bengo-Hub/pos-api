package orders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	entorderlink "github.com/bengobox/pos-service/internal/ent/orderlink"
	"github.com/bengobox/pos-service/internal/ent/posorder"
	"github.com/bengobox/pos-service/internal/ent/predicate"
	"github.com/bengobox/pos-service/internal/modules/orderchannel"
)

// ErrOnlineOrderBill refuses a direct edit of an online order's bill. ordering owns the order: only
// a change made there keeps the price, the stock hold and the customer's money right.
var ErrOnlineOrderBill = errors.New("this is an online order: use Change items under Online orders, so the customer's payment stays right")

var (
	// errOnlineChangeRace says another change landed first; the event is offered again.
	errOnlineChangeRace = errors.New("another change to this online order was saved first")
	// errOnlineChangeApplied says the till's answer or the event already brought this change.
	errOnlineChangeApplied = errors.New("this change is already on the order")
)

const (
	// metaOnlineLineID is the line metadata key holding ordering's id of an online order's line.
	metaOnlineLineID = "online_line_id"
	// metaOnlineItemsRevision counts the item changes already on the outlet's copy.
	metaOnlineItemsRevision = "online_items_revision"
	metaOnlineMoneyAsOf     = "online_money_as_of"
)

// OnlineItemsChange is an online order after its items or its balance changed in ordering. It is
// the payload of ordering.order.items_changed and part of the answer to a change sent from the
// till. It holds the whole order, so any one of them brings the outlet's copy up to date.
type OnlineItemsChange struct {
	OrderID       string              `json:"order_id"`
	ItemsRevision int                 `json:"items_revision"`
	Items         []confirmedItemData `json:"items"`
	Reason        string              `json:"reason"`
	PaymentStatus string              `json:"payment_status"`
	GrandTotal    float64             `json:"grand_total"`
	DiscountTotal float64             `json:"discount_total"`
	AmountPaid    float64             `json:"amount_paid"`
	AmountDue     float64             `json:"amount_due"`
	AsOf          time.Time           `json:"as_of"`
}

// ParseOnlineItemsChange reads a change from an event payload or from ordering's answer.
func ParseOnlineItemsChange(raw []byte) (OnlineItemsChange, error) {
	var ch OnlineItemsChange
	if err := json.Unmarshal(raw, &ch); err != nil {
		return ch, fmt.Errorf("online items change: %w", err)
	}
	if ch.OrderID == "" || len(ch.Items) == 0 {
		return ch, errors.New("online items change: no order or items")
	}
	return ch, nil
}

// ApplyOnlineItemsChange brings the outlet's copy of an online order in line with ordering: lines
// taken off are voided (never deleted), new ones join the bill and go to their kitchen station, and
// the money follows. Applying the same change twice, or an older one late, changes nothing.
func (s *Service) ApplyOnlineItemsChange(ctx context.Context, tenantID uuid.UUID, ch OnlineItemsChange) (*ent.POSOrder, error) {
	link, err := s.client.OrderLink.Query().
		Where(entorderlink.ExternalOrderID(ch.OrderID), entorderlink.ChannelSourceIn(channelClickAndCollect, channelDelivery)).
		First(ctx)
	if err != nil {
		return nil, fmt.Errorf("online order %s is not on the POS: %w", ch.OrderID, err)
	}
	seen, err := s.client.POSOrder.Query().
		Where(posorder.ID(link.OrderID), posorder.TenantID(tenantID)).
		WithLines().
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("load POS order of online order %s: %w", ch.OrderID, err)
	}
	newItems := ch.ItemsRevision > onlineItemsRevision(seen.Metadata)
	switch seen.Status {
	case StatusCompleted, StatusCancelled, StatusVoided, StatusRefunded:
		if newItems {
			s.log.Error("online order changed after its sale was closed at the outlet; correct it with a return",
				zap.String("order_number", seen.OrderNumber), zap.String("status", seen.Status), zap.Int("revision", ch.ItemsRevision))
		}
		return seen, nil
	}

	var diff onlineLineDiff
	var batch lineBatch
	if newItems {
		diff = diffOnlineLines(seen.Edges.Lines, ch.Items)
		if len(diff.add) > 0 {
			inputs := make([]OrderLineInput, 0, len(diff.add))
			for _, item := range diff.add {
				inputs = append(inputs, onlineLineInput(item))
			}
			batch = s.prepareLines(ctx, tenantID, "", seen.OutletID, inputs)
		}
	}

	order, added, err := s.saveOnlineChange(ctx, seen, ch, diff, batch, newItems)
	if errors.Is(err, errOnlineChangeApplied) {
		return s.client.POSOrder.Get(ctx, seen.ID)
	}
	if err != nil {
		return nil, err
	}
	if len(diff.off) == 0 && len(added) == 0 {
		return order, nil
	}
	if off := math.Abs(order.TotalAmount - ch.GrandTotal); off > 1 {
		s.log.Warn("the outlet's total of a changed online order differs from ordering's",
			zap.String("order_number", order.OrderNumber), zap.Float64("pos_total", order.TotalAmount), zap.Float64("online_total", ch.GrandTotal))
	}
	s.kitchenAfterOnlineChange(ctx, order, seen.Edges.Lines, diff.off, added, ch.ItemsRevision)
	return order, nil
}

// saveOnlineChange writes the lines and the money in one transaction, with the order row locked:
// the answer to the till and the event for the same change arrive at almost the same moment.
func (s *Service) saveOnlineChange(ctx context.Context, seen *ent.POSOrder, ch OnlineItemsChange, diff onlineLineDiff, batch lineBatch, newItems bool) (_ *ent.POSOrder, added []*ent.POSOrderLine, err error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("online change: begin: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	locked, err := tx.POSOrder.Query().Where(posorder.ID(seen.ID), lockOrderRow()).Only(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("online change: lock order: %w", err)
	}
	if newItems {
		if now := onlineItemsRevision(locked.Metadata); now >= ch.ItemsRevision {
			return nil, nil, errOnlineChangeApplied
		} else if now != onlineItemsRevision(seen.Metadata) {
			return nil, nil, errOnlineChangeRace
		}
	}

	upd := tx.POSOrder.UpdateOneID(locked.ID).SetMetadata(ch.applyTo(locked.Metadata, newItems))
	if newItems {
		if err = saveLinesOff(ctx, tx, seen.Edges.Lines, diff, ch.Reason); err != nil {
			return nil, nil, err
		}
		if added, err = s.saveLines(ctx, tx, seen.TenantID, seen.ID, batch, time.Now()); err != nil {
			return nil, nil, err
		}
		upd = upd.SetDiscountTotal(ch.DiscountTotal)
		if len(added) > 0 && locked.Status == StatusReadyForPickup {
			upd = upd.SetStatus(StatusOpen) // there is something to prepare again
		}
	}
	order, err := upd.Save(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("online change: save order: %w", err)
	}
	if newItems {
		if order, err = RecomputeTotalsWithClient(ctx, tx.Client(), seen.TenantID, seen.ID); err != nil {
			return nil, nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("online change: commit: %w", err)
	}
	return order, added, nil
}

// applyTo returns the order metadata after this change. Money older than what is there is dropped.
func (ch OnlineItemsChange) applyTo(current map[string]any, newItems bool) map[string]any {
	meta := make(map[string]any, len(current)+6)
	maps.Copy(meta, current)
	if newItems {
		meta[metaOnlineItemsRevision] = float64(ch.ItemsRevision)
	}
	have, _ := time.Parse(time.RFC3339Nano, stringField(meta, metaOnlineMoneyAsOf))
	if !newItems && !ch.AsOf.After(have) {
		return meta
	}
	meta[metaOnlineMoneyAsOf] = ch.AsOf.UTC().Format(time.RFC3339Nano)
	meta[orderchannel.MetaPaymentStatus] = ch.PaymentStatus
	meta[orderchannel.MetaPrepaid] = ch.PaymentStatus == "paid"
	meta[orderchannel.MetaGrandTotal] = ch.GrandTotal
	meta[orderchannel.MetaAmountPaid] = ch.AmountPaid
	meta[orderchannel.MetaAmountDue] = ch.AmountDue
	return meta
}

func onlineItemsRevision(meta map[string]any) int {
	return int(numberField(meta, metaOnlineItemsRevision))
}

// lockOrderRow locks the order FOR UPDATE on Postgres. SQLite has no row locks (a write transaction
// holds the whole database), so the clause is left out there.
func lockOrderRow() predicate.POSOrder {
	return predicate.POSOrder(func(sel *sql.Selector) {
		if sel.Dialect() == dialect.Postgres {
			sel.ForUpdate()
		}
	})
}

// activeQuantity is how much of a line is still on the order.
func activeQuantity(l *ent.POSOrderLine) float64 {
	if l.VoidedQty == nil {
		return l.Quantity
	}
	return math.Max(0, l.Quantity-*l.VoidedQty)
}

// onlineLineDiff is what separates the outlet's lines from the order's lines in ordering.
type onlineLineDiff struct {
	off   map[uuid.UUID]float64 // units to take off, by outlet line
	add   []confirmedItemData   // lines the outlet does not have yet
	named map[uuid.UUID]string  // outlet lines still without ordering's line id
}

func diffOnlineLines(lines []*ent.POSOrderLine, items []confirmedItemData) onlineLineDiff {
	diff := onlineLineDiff{off: map[uuid.UUID]float64{}, named: map[uuid.UUID]string{}}
	byID := make(map[string]*ent.POSOrderLine, len(lines))
	for _, l := range lines {
		if id := OnlineLineID(l); id != "" {
			byID[id] = l
		}
	}
	claimed := make(map[uuid.UUID]bool, len(lines))
	// Orders received before lines carried ordering's id are matched by SKU, same price first.
	bySKU := func(item confirmedItemData) *ent.POSOrderLine {
		var other *ent.POSOrderLine
		for _, l := range lines {
			if claimed[l.ID] || OnlineLineID(l) != "" || clientLineID(l.Metadata) != "" || l.Sku != item.SKU || activeQuantity(l) < item.Quantity {
				continue
			}
			if l.UnitPrice == item.UnitPrice {
				return l
			}
			if other == nil {
				other = l
			}
		}
		return other
	}
	for _, item := range items {
		if item.isService() {
			continue // booked in the calendar, not on this bill
		}
		line := byID[item.LineID]
		if line == nil {
			if line = bySKU(item); line == nil {
				diff.add = append(diff.add, item)
				continue
			}
			if item.LineID != "" {
				diff.named[line.ID] = item.LineID
			}
		}
		claimed[line.ID] = true
		if extra := activeQuantity(line) - item.Quantity; extra > 0 {
			diff.off[line.ID] = extra
		}
	}
	for _, l := range lines {
		// A line the till added itself is not ordering's to take off.
		if qty := activeQuantity(l); qty > 0 && !claimed[l.ID] && clientLineID(l.Metadata) == "" {
			diff.off[l.ID] = qty
		}
	}
	return diff
}

// OnlineLineID is ordering's id of an online order's line, "" when the line has none.
func OnlineLineID(l *ent.POSOrderLine) string { return stringField(l.Metadata, metaOnlineLineID) }

// saveLinesOff voids what left the order and stamps ordering's line id where it was missing.
func saveLinesOff(ctx context.Context, tx *ent.Tx, lines []*ent.POSOrderLine, diff onlineLineDiff, reason string) error {
	reason = strings.TrimSpace("changed online order: " + reason)
	for _, l := range lines {
		qty, off := diff.off[l.ID]
		id, named := diff.named[l.ID]
		if !off && !named {
			continue
		}
		upd := tx.POSOrderLine.UpdateOneID(l.ID)
		if off {
			upd = upd.SetVoidedQty(l.Quantity - activeQuantity(l) + qty).
				SetVoidedReason(reason).SetVoidedBy(onlineOrderSystemID).SetVoidedAt(time.Now())
		}
		if named {
			meta := map[string]any{}
			maps.Copy(meta, l.Metadata)
			meta[metaOnlineLineID] = id
			upd = upd.SetMetadata(meta)
		}
		if err := upd.Exec(ctx); err != nil {
			return fmt.Errorf("online change: update line %s: %w", l.ID, err)
		}
	}
	return nil
}

// kitchenAfterOnlineChange tells the kitchen what to stop and what to start.
func (s *Service) kitchenAfterOnlineChange(ctx context.Context, order *ent.POSOrder, before []*ent.POSOrderLine, off map[uuid.UUID]float64, added []*ent.POSOrderLine, revision int) {
	if order.Status == StatusAwaitingAcceptance || order.Status == StatusDraft {
		return // the kitchen has nothing yet; its first tickets are made from the lines as they are now
	}
	if len(off) > 0 {
		s.TakeLinesOffKDS(ctx, order, off)
		stopped := make([]*ent.POSOrderLine, 0, len(off))
		for _, l := range before {
			if qty := off[l.ID]; qty > 0 {
				line := *l
				line.Quantity, line.VoidedQty = qty, nil
				stopped = append(stopped, &line)
			}
		}
		s.enqueueStationTicketsForLines(ctx, order.TenantID, order, stopped, fmt.Sprintf("change-%d-off", revision), "*** CANCELLED, DO NOT MAKE ***")
	}
	if len(added) > 0 {
		if err := s.createKDSTicketsForNewLines(ctx, order.TenantID, order, added); err != nil {
			s.log.Warn("kitchen tickets of a changed online order failed", zap.String("order_number", order.OrderNumber), zap.Error(err))
		}
		s.enqueueStationTicketsForLines(ctx, order.TenantID, order, added, fmt.Sprintf("change-%d-add", revision), "*** ADDITIONAL ITEMS ***")
		return
	}
	s.readyIfKitchenDone(ctx, order)
}
