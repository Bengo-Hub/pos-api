# POS Printing Architecture

Updated: 2026-07-06 (background print queue — AccuPOS model)

## Overview

Printing has two cooperating layers:

1. **Server print queue (preferred)** — pos-api renders ESC/POS server-side and enqueues
   `print_jobs`; the on-site **Local Print Agent** (paired per outlet) polls, claims and prints
   them to network printers (raw TCP 9100) and locally-installed USB/OS printers (Windows spooler
   RAW / CUPS `lp -o raw`). The till UI enqueues and moves on — printing never blocks the waiter
   logout and never opens a browser dialog.
2. **Client transports (fallback)** — when no agent is polling, pos-ui prints via the loopback
   agent relay (127.0.0.1:9330 `/print`, network by ip:port or local by name), else QZ Tray, else —
   only for *explicit* manual actions — a browser print window.

## Server components (pos-api)

- `internal/modules/printing/escpos.go` — `BuildReceipt` (customer/kitchen_ticket/waiter_copy/void),
  `BuildTestTicket`.
- `internal/modules/printing/orderdata.go` — `OrderReceiptData` / `StationTicketData`: the single
  order→ReceiptData mappers (shared by `/print` handler and the queue — never duplicate).
- `internal/modules/printing/profiles.go` — `ProfilesFromRaw` (single decoder for
  `OutletSetting.printer_profiles`), `ResolveBillProfile` (customer → waiter → any real),
  `AutoBillProfile` and `AutoStationProfile` (outlet and per-printer automatic-print gates),
  `ProfileForStation`, `HasRealPrinter` (mirrors pos-ui `printer-stations.ts`).
- `internal/modules/printing/queue.go` — `Queue`: `Enqueue` (dedupe key per (tenant, key)),
  `ClaimNext` (long-poll; lease `claim_expires_at` 60s; job TTL 15 min; ≤3 attempts), `Ack`,
  `AgentOnline` (agent polled within 90s).

  **Performance contract (idle polling must be near-free):** the 1s in-poll loop's common case is
  a single index-backed `EXISTS` — no transaction, no locks, no writes. The locking claim
  transaction (Postgres `FOR UPDATE SKIP LOCKED`) opens only when the probe found a claimable job.
  The `claimable` predicate is the correctness source of truth: `queued OR (claimed AND lease
  expired)` (dead-agent jobs reclaim instantly, no sweep dependency) within the TTL window and
  attempt cap. Status sweeps (expired-lease → queued, over-TTL → expired) are pure hygiene for
  reporting and run at most once per 15s per process (atomic CAS gate). Enqueue points check
  `AgentOnline` FIRST, so unpaired outlets pay exactly one `EXISTS` per order/payment.
- Ent entities: `PrintJob` (`print_jobs`), `PrintAgent` (`print_agents`, SHA-256 `key_hash`).
  Migration `20260706183709_add_print_jobs_and_agents.sql`. Both are in the tenant purge plan.

### Enqueue points

- **Order create** (`orders/service.go` → `print_enqueue.go`): for hospitality orders, when a
  paired agent is ONLINE — `auto_print_kitchen` → per-station kitchen/bar tickets (same
  `routeLinesToStations` routing as KDS tickets), with each station printer's `auto_print` enabled;
  `auto_print_order` plus the selected bill printer's `auto_print` → customer bill. A missing
  per-printer `auto_print` field is treated as enabled for profiles saved before that toggle existed.
  Dedupe `orderID:jobType:stationID` / `orderID:bill:profileID`.
- **Payment finalization** (`payments/print_enqueue.go`): full payment + `auto_print_order` +
  selected bill printer's `auto_print` + agent online → final receipt (tender names joined as the
  payment method). Dedupe `orderID:receipt:profileID`.
- **Explicit** — `POST /{tenant}/pos/printing/jobs` `{job_type: bill|receipt|test|drawer, order_id?,
  outlet_id?, profile_id?}`: Print Bill / Print Receipt buttons and Test print. Enqueues nothing and
  returns `agent_online:false` when no agent is polling (caller falls back to client transports).

### KDS station routing (kitchen vs bar)

One rule decides which station owns an order line: `internal/modules/kdsroute` (`Router.Owner` and
`OwnerOrFallback`). It stamps `pos_order_lines.kds_station_id` at order create and add-to-bill
(till and online orders alike, both go through `orders.CreateOrder`), routes KDS tickets and the
agent-printed chits (`routeLinesToStations`), and resolves legacy unstamped lines in the
sales-by-station, product-mix and daily-close reports. Priority:

1. A per-item pin (`pos_catalog_overrides.kds_station_id`), honoured only while it names an active
   station of the selling outlet. Pins are tenant-wide, so another outlet's or a deactivated
   station's pin is ignored rather than filing the line under a screen nobody watches.
2. The line's category claimed by a station's `category_filter`, walking up the inventory category
   tree so a sub-category inherits its section's station ("Red Wines" follows a Bar that claims
   "Wines"). The closest claim wins. Names compare by `kdsroute.Key` (case, spacing, punctuation,
   "&" as "and", one simple plural), so "Coffee" matches a filter saved as "Coffees".
3. A line with no category: a filter name contained in the item name.
4. Unclaimed: a hot-drink name guess goes to the kitchen station.
5. `OwnerOrFallback` only: the first expo/all station, else the first station by `sort_order`.

The category tree comes from inventory-api (`GET /inventory/categories`, `parent_id`) through
`kdsroute.Source`: a per-pod cache, fresh for 5 minutes, with the last good tree served for 24 hours
and a 30 second back-off when inventory is slow, so order creation never waits on it (3 second
budget). Without a tree, routing matches flat on the line's own category.

`GET /pos/kds/stations` returns each station's `category_routes` (every category it owns, inherited
ones included), `stale_filters` (filter names no inventory category has any more) and a per-outlet
`routing` summary (unclaimed categories and the fallback station). `?all=true` (the settings
screen) reloads the tree. pos-ui's own chit router (`src/lib/kds/routing.ts`, used when no print
agent is online) applies the same priorities on `category_routes`, so the till's paper chit and the
KDS screen agree. Station create/update cleans the filter and rejects a name another station
claims under the same key.

Plan gating (2026-10-16): station list and configuration (`/pos/kds/stations`, writes need
`pos.config.change` or `pos.config.manage`) sit behind the use case and the outlet's `enable_kds`
toggle only, so they work on every plan including tier 1. Only the live display (`/kds/stream`,
`/kds/tickets*`) needs the `kds` plan feature (tier 2, services outlets exempt). Stations are the
routing table for every chit, so gating them made a Starter tenant (sofain-limited) get 403s, no
station list on the till, and every printed line grouped under the kitchen. Never pass
`hasFeature('kds')` to `useKDSStations`.

Chits print the order time in the outlet's timezone (`printing.OutletLocation`, default
Africa/Nairobi): `ReceiptData.Location` is applied to every printed timestamp, since the pods run on
UTC. It is excluded from the JSON `receipt_data` the browser renders in its own zone.

### Choices on a line (2026-12-30)

Every printed line shows the chosen options below the dish, one line for each kind, in this order: cooking style, accompaniment, other choices, extras, what is left out. The note comes last.

```
1x  Whole Fish
    Wet fry
    With: Chips, Kachumbari
    Extra: Cheese
    No: Onions
    * not too salty
```

- The rule is one function, `linechoices.Lines` (`internal/modules/linechoices`), used by dockets, KDS tickets, bills and receipts. pos-ui has the same rule in `choiceLines` (`src/lib/pos/modifiers.ts`) for the chits it prints itself; both have a test with the same cases.
- The words come from inventory-api and are kept on the sale line (`metadata.modifiers[].kind` and `line_label`), so a reprint reads as it was sold. A line without a kind prints "Group: Option" as before.
- On kitchen dockets a long dish name or a long list of choices goes on to the next line. Dish names were cut before.

### Agent pairing + polling API

- `POST /{tenant}/pos/printing/agents` (JWT, `pos.config.change`) → `{id, key}` — plaintext key
  returned ONCE. `GET` lists (+`agent_online`), `DELETE /{agentID}` revokes.
- Agent side (X-Agent-Key auth, public routes): `GET /api/v1/pos/printing/agent/jobs?wait=25`
  (long-poll claim, bumps `last_seen_at`), `POST /api/v1/pos/printing/agent/jobs/{id}/ack`
  `{printed, error?}` (failure requeues until the attempt cap).
- `GET /{tenant}/pos/settings` now returns `print_agent_online` so the till knows the server queue
  owns printing (and skips its own client auto-prints — double-print guard).

## Local Print Agent (cmd/print-agent, v1.2.0)

Loopback API (127.0.0.1:9330): `/health`, `/discover`, `/ping`, `/print` (now accepts `{name}` for
locally-installed USB printers, not just `{ip,port}`), `/printers` (enumerate OS printers),
`/pair` `{server, key}` (persist pairing → start spooler), `/status`.

Spooler (`spooler.go`): on pairing, long-polls the server, dispatches (`printer_ip` → `sendRaw`
9100; `printer_name` → OS spooler via `local_print_windows.go` [alexbrainman/printer RAW] or
`local_print_other.go` [`lp -d <name> -o raw`]), acks. Config persists in the OS config dir
(`codevertex-print-agent/agent.json`). Unpaired agents remain a dumb client relay (backward
compatible).

## pos-ui

- `lib/pos/print-jobs.ts` — server queue + pairing + loopback helpers.
- `lib/pos/printer-discovery.ts` `printProfileHtml` transport order: **agent (ESC/POS raw, network
  or local-name)** → QZ Tray (HTML) → browser window (disabled entirely under `silent`).
- Settings → Receipt & Printing: `PrintAgentCard` (pair this terminal, liveness pills, one-time key
  fallback); Test print now uses server-built ESC/POS + silent transports for ALL real printer
  types — a browser dialog only for profiles explicitly set to "Browser dialog".
- `OrderPlacedDialog`: logout is immediate. Agent online → the server queue owns the bill; else the
  client print is fire-and-forget (never awaited before `router.replace`).
- `terminal-context` / `terminal-modals`: client `printKitchenBarTickets` and ReceiptPreview
  auto-print are skipped when `print_agent_online` (server enqueued them already).
- `ReceiptPreview` Print button: queue → agent/QZ silently; "Save PDF" is always the browser window.

## Retail receipt template (2026-07-14)

Outlets with `use_case = "retail"` render a boxed invoice-style receipt (BOI/GoDigital design)
on every surface, selected automatically from `ReceiptView.UseCase`:

- **Server HTML/PDF** — `generateRetailReceiptHTML` / `generateRetailReceiptPDF`
  (`internal/http/handlers/receipt_retail.go`): boxed business header (logo honours the
  show-logo setting), `Customer | INVOICE.NO | DATE` table, `SERVED BY`, bordered items table
  (Item/Qty/Price/Subtotal), totals block (Total Quantity, TOTAL ITEMS, Subtotal, itemised
  Discount/VAT/named charges/Round Off, TOTAL, payment method with settle date e.g.
  `Cash (14-07-2026)`, AMOUNT PAID, `Total Due with Current`), a **Code 128 barcode** of the
  order number (`printing.Code128PNG`, boombuler/barcode), the configurable footer text
  (`receipt_footer` — the "IN GOD WE TRUST" position, flows below the barcode) and the provider
  advertisement in smaller print.
- **ESC/POS** — retail customer receipts additionally print a native `GS k` CODE128 barcode of
  the order number, the payment date beside the method, Amount Paid and a Balance Due line.
- **pos-ui** — `RetailReceiptPrint` (`components/pos/receipt-retail-print.tsx`) renders the same
  design client-side (preview print root, print window, Save-PDF via an A4 document shell).

New `ReceiptView`/JSON fields: `use_case`, `show_logo`, `payment_date`, `balance_due`
(total − collected; on-account credit sales carry the full amount due), `charges` (named
breakdown) and `barcode_png` (data URI).

## VAT included by rate (2026-10-31)

Every customer receipt prints the VAT in the sale at each rate under the total, for example
`VAT 16% on 377.16   60.34`. The figures are on what the customer paid: each line at its active
quantity (voids taken out), its VAT scaled to that quantity, and any order discount shared across
the lines before VAT. They come from the same lines the `pos.sale.finalized` event sends treasury,
so the receipt, the books and the KRA eTIMS receipt declare the same VAT.

- Built once in `BuildReceiptView` (`ReceiptView.VatSummary`, JSON `vat_summary`) with
  `saletax.RateSummary`. The `saletax` package holds the sale VAT helpers (`LineGross`,
  `OrderDiscountVAT`, `RateSummary`) shared by orders, payments and printing.
- Rendered by the A4 HTML/PDF, thermal HTML/PDF and ESC/POS layouts (`layouts.vatSummaryRows`)
  and by pos-ui's preview, thermal print and retail print (`vatSummaryRows` in
  `lib/pos/receipt-rows.ts`).
- Printed only when the outlet charges VAT (`vat_enabled`). A split-by-item guest bill carries
  no summary, since its order-level tax figures are zeroed. Lines with no VAT are left out.
- The existing `VAT (16%)` row above the total is unchanged.

## Receipt settings additions

- `show_logo_on_receipt` (GET/PUT `/pos/settings`) — include the tenant/outlet logo on
  generated receipts. Stored in `OutletSetting.metadata.receipt_show_logo` (no migration);
  defaults to true. Honoured by the classic + retail HTML/PDF renderers and the pos-ui
  preview/print components. Toggle lives in Settings → Receipt & Printing → Receipt Content.

## Credit-sale payment status (2026-07-14)

`paid_total` now counts only money actually collected: the on-account tender row is excluded
(`RecomputePaidTotal` returns `(collected, settled)`; completion/reopen key on *settled*). A
credit sale therefore reads **due/partial → overdue** (never "paid") on All-Sales/orders lists,
matches the paid/partial/due/overdue filters, and its receipt shows `Credit (on account)` with
Amount Paid 0 and the full Balance Due.
