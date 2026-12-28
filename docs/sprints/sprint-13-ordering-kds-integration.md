# Sprint 13: Online Ordering → KDS Integration — pos-api

**Status:** 🟡 Live since September 2026: online orders reach the POS and the KDS by themselves. Open: release of the item change (see "Changing the items of an online order") and the leftovers under "Still open"  
**Period:** January–February 2027  
**Last updated:** 2026-12-27  
**Goal:** Subscribe to ordering-backend events and create KDS tickets when online hospitality orders reach kitchen-ready status, closing the gap between the online ordering channel and the kitchen display system

---

## Context

When a customer places a dine-in or pickup order through the Codevertex ordering app (or a third-party channel like Uber Eats), the order flows through ordering-backend. The kitchen has no visibility of this order in the KDS until a waiter manually enters it in the POS terminal — an unacceptable gap for hospitality businesses.

This sprint wires the NATS event bridge so that when ordering-backend transitions an order to `confirmed` or `preparing`, pos-api automatically creates KDS tickets, routing line items to the correct kitchen station (kitchen, bar, grill) exactly as a manually-entered POS order would.

---

## Deliverables

> This is the original plan, kept for its context. The build took another shape: `ConfirmedOrderConsumer` reads `ordering.order.awaiting_acceptance` and `ordering.order.confirmed`, not `status.changed`. What runs today is in `docs/integrations.md` section 3.2.

### NATS Subscriber

- [ ] Subscribe to `ordering.order.status.changed` on NATS JetStream (consumer group: `pos-api-kds`)
- [ ] Filter: `new_status IN (confirmed, preparing)` AND `fulfillment_type IN (dine_in, pickup)`
- [ ] Ignore `fulfillment_type = delivery` (logistics-only flow)
- [ ] Idempotent: skip if a KDS ticket already exists for `external_order_id`

### KDS Ticket Creation

On qualifying event:
- [ ] Lookup or create a `PosOrder` with:
  - `order_source = online`
  - `external_order_id = ordering_order_id`
  - `order_subtype = dine_in` or `takeaway` (mapped from `fulfillment_type`)
  - `table_id` populated if `table_reference` present in event payload
- [ ] For each `OrderItem` in the event:
  - Create `PosOrderLine` with `kds_status = sent`, `kds_sent_at = now()`
  - Route to station based on `catalog_item.kds_station` (kitchen|bar|grill); default = kitchen
  - Preserve item notes and modifiers
- [ ] Create `KDSTicket` aggregate per station (or per order line — match existing KDS ticket model)
- [ ] Publish `pos.kds.ticket.created` outbox event

### Completion Callback (optional — Phase 2)

- [x] `pos.kds.order.ready` event published when a KDS ticket transitions to `ready` status — payload: `{ tenant_id, order_id, station_id, ticket_id }`
- [ ] ordering-backend subscription to auto-transition ordering order to `ready` — pending ordering-backend implementation
- [ ] Feature flag `ENABLE_KDS_ORDERING_CALLBACK` — not yet added (event always fires on ready transition)

### Table Matching

- [x] `table_reference` on `KDSTicket`: the table label of a till order, for example "Table 7"; nullable
- Online orders have no table: only pickup and delivery are offered online (see "Still open")

### Error Handling

- [x] Dead-letter queue schema: `KDSSyncFailure` Ent entity (`internal/ent/schema/kdssyncfailure.go`) — `id`, `tenant_id`, `external_order_id`, `error_message`, `raw_payload` (JSON), `retry_count`, `resolved_at`, `created_at`
- [x] Failed events are retried by JetStream with growing pauses instead of a DLQ table (2026-12-28, see "Still open")

### RBAC

No new permissions needed — KDS ticket creation is an internal system action, not user-initiated.

### Migration

- [ ] Add `external_order_id` (string, nullable) to `pos_orders` if not already present
- [ ] Add index on `(tenant_id, external_order_id)` for idempotency check
- [ ] Generate Atlas migration: `online_order_kds_integration`

---

## Event Payload Contract

Expected shape of `ordering.order.status.changed` from ordering-backend:

```json
{
  "order_id": "uuid",
  "tenant_id": "uuid",
  "outlet_id": "uuid",
  "previous_status": "pending",
  "new_status": "confirmed",
  "fulfillment_type": "dine_in",
  "table_reference": "Table 7",
  "items": [
    {
      "id": "uuid",
      "sku": "ITEM-001",
      "name": "Grilled Chicken",
      "quantity": 2,
      "unit_price": 850,
      "notes": "no onions",
      "modifiers": ["extra sauce"]
    }
  ],
  "occurred_at": "2026-01-15T18:30:00Z"
}
```

> If ordering-backend does not yet include `items` in the status change event, a follow-up REST call to `GET /api/v1/orders/{order_id}` is made by pos-api to fetch line details. See ordering-backend integrations.md for the S2S endpoint.

---

## Implementation Notes

- Subscriber lives in `internal/platform/events/subscribers/ordering_kds.go`
- KDS ticket creation logic reuses `internal/modules/kds/service.go` — the same code path used by the waiter-facing `POST /{tenant}/pos/kds/tickets` endpoint
- Station routing: `internal/modules/kds/station_router.go` maps item category to KDS station
- The `external_order_id` field ensures a re-delivered NATS event does not create duplicate tickets (idempotency key)

---

## Day view and shift tally (2026-11-22)

Urban Loft asked for served orders to stay on the board, crossed out, so baristas and chefs can count what they sold against the system when they close a shift. Before this, the board listed only pending, in progress and ready tickets from the last 24 hours, so a served ticket vanished the moment it was bumped and the only record left was the sales report.

How tickets are handled now:

- Tickets are created per station when a sale or online order reaches the kitchen (`orders` routing through `kdsroute`) and move pending, in progress, ready, served, or voided. `POST .../kds/tickets/clear` serves every active ticket of the outlet in one tap. Served and voided rows were always kept in `kds_tickets`; only the board hid them.
- `GET .../pos/kds/tickets` keeps its live behaviour by default. With `view=day`, `date=YYYY-MM-DD` or `hour=0..23` it returns every ticket received in that tenant-local day or hour, all statuses, oldest first, capped by `limit` (default 500, max 2000) with `truncated` set when more exist. The day is the tenant's calendar day from the local tenants projection (Africa/Nairobi by default), never the pod's UTC day.
- `GET .../pos/kds/tickets/day-summary?date=&hour=&station_id=` (`kds.BuildDaySummary`) returns all 24 hourly buckets (tickets, open, served, voided, item quantities) and the item tally of the day or the chosen hour. It runs two grouped SQL reads on the read replica, so its cost follows the number of hours and distinct items, not the number of tickets. Every value is a bound parameter.
- Index `kdsticket_day_window (tenant_id, received_at)` (migration `20261122120000`) serves both reads; the partial `kdsticket_live_board` index still serves the live board.
- Outlet settings, in `OutletSetting.metadata` with no new column: `kds_default_view` (`day` by default, or `live`), `kds_keep_served` (default true) and `kds_refresh_seconds` (60 to 300, default 60, clamped by `kds.NormalizeRefreshSeconds`). All go through `PUT .../pos/settings` and show on the KDS Stations settings tab.
- Screens reload in place. The board listens on `GET .../pos/kds/stream` (the `ticket_created` and `ticket_updated` pushes refetch the list once, debounced) and polls only every `kds_refresh_seconds` as the fallback. Earlier the board polled every 5 seconds, and every minute the whole page went blank because each mounted `useSubscription` reset the entitlements to loading and fired its own `/api/subscription` request; pos-ui now runs one shared lookup at a time and re-checks in the background.

The pos-ui board opens on the day view: an hour strip with all 24 hours (quiet hours muted, All hours selected by default, tap an hour to drill down), an item tally table (served, open, voided, total) for the station being viewed, and the ticket cards. Finished cards sit after the live rail with an X across them, struck-through items and their frozen prep time. Every elapsed timer in pos-ui (KDS cards, table occupancy, open sales on the sales list) now reads `YYYY:MM:DD:HH:mm:ss` from one helper, `src/lib/time/elapsed.ts`.

---

## Partial Implementation (updated 2026-05-25)

### Live Endpoints (`online_orders.go` handler)
- [x] `GET /{tenant}/pos/online-orders/pickup` — list pickup orders
- [x] `POST /{tenant}/pos/online-orders/{orderID}/ready` — mark order ready for collection
- [x] `POST /{tenant}/pos/online-orders/{orderID}/collected` — mark order collected

### Schema / Event Additions (2026-05-25)
- [x] `KDSSyncFailure` Ent schema (`internal/ent/schema/kdssyncfailure.go`) — DLQ entity for failed KDS sync events
- [x] `table_reference` field on `KDSTicket` Ent schema — stores raw table label from ordering event payload
- [x] `pos.kds.order.ready` NATS event published when ticket transitions to `ready` status

### Still open (checked 2026-12-27)
- [x] Subscriber for online orders and automatic KDS tickets: `internal/modules/orders/confirmed_consumer.go`
- [x] Failed events used up all five deliveries at once and were lost. They now come back over about 36 minutes (`orders/event_retry.go`), and a late order is checked with ordering before the kitchen gets it.
- [ ] Drop the `KDSSyncFailure` table with the next schema migration. It was never written, and the spaced redeliveries do its job.
- [x] Table lookup from `table_reference` to `PosOrder.table_id`: not needed. ordering-backend refuses online dine-in (`outlet_handoff.go`), so an online order never carries a table. `table_reference` shows the table of till orders on the kitchen screen.

## Changing the items of an online order (2026-12-27)

Customers call after ordering to swap, drop or add an item. ordering-backend owns the order and makes the change; pos-api starts it and follows it. Code written, release pending.

- `POST /{tenant}/pos/online-orders/{orderID}/items/change` (`handlers/online_order_items.go`). With `preview` it returns the new total and saves nothing. Otherwise it needs a reason and an `Idempotency-Key`. Taking an item off needs the same manager approval as voiding a line; adding one does not.
- Refused when the order is completed, cancelled, voided or refunded (use a return), and when part of the bill was already paid at the till.
- The bill and the kitchen follow at once from the answer. The same change also arrives as `ordering.order.items_changed` (consumer `pos-online-items-changed`), so a lost answer is repaired. An older revision is ignored.
- Kitchen: a removed item leaves its open ticket, a ticket with nothing left is voided, and a new item gets a ticket on its own station. Voiding a line of a till order now does the same.
- Money: `orderchannel/online_money.go` is the one place that says what was paid online and what is still due. Hand-over is refused while a balance is open, and staff can take the balance at the counter.
- Voiding a line or the whole bill of an online order at the till is refused. Use the item change, or reject the order.

## Testing

- [x] Unit tests: item change on bill and tickets, stale revisions, balance at hand-over (`online_change_test.go`, `online_order_items_test.go`, `prepaid_online_test.go`)
- [ ] Live walk through on Urban Loft after the release: cheaper, equal and dearer swap, pickup and delivery

---

## Use Cases Covered

| Use Case | Business Types |
|----------|---------------|
| Online dine-in order → kitchen display | Restaurant, hotel dining room |
| Online pickup order → kitchen queue | Restaurant, fast food, café |
| Third-party channel (Uber Eats) → KDS | Restaurant, fast food |
| Table context preserved from online order | Restaurant with floor plan integration |
