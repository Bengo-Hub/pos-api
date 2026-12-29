# Cash control and offline hardening (2026-12-11)

Backlog: `codevertex-private-docs/shared-docs-internal/backlog/2026-12-cash-control-commerce-backlog.md` (rows C11, C12, C13, C32). Commercial context: `codevertex-private-docs/winstar-proposal/Winstar-Proposal-Codevertex.pdf`.

Every new behaviour is a tenant setting with a platform default (pos-api `tenantconfig`, stored in `service_config`). A tenant row exists only once the tenant customises a setting and holds only the fields that differ from the platform; Reset deletes it. The defaults live in code and are not seeded. The layering is the shared `httpware/settings` package. The defaults keep today's behaviour, so existing tenants see no change until they switch something on. Nothing here is plan-gated.

| Key | Default | Meaning |
|-----|---------|---------|
| `pos.cashier_limits` | off | Per-till limits: discount ceiling, price override, void, return and credit sale amounts, no-sale drawer open |
| `pos.approval_ladder` | everything to the branch manager; owner last on critical actions | Levels (roles), rules per action and amount, approvers per level, expiry |
| `pos.c2b_account_reference` | off, `{order_number}` | Paybill account reference printed on a credit sale |
| `pos.off_system_receipts` | off, photo required, tolerance 1 | Off-system receipt sheets |

Endpoints: `GET/PUT/DELETE /{tenant}/pos/tenant-settings/{key}` (PUT and DELETE need a config permission and are audited with before and after). PUT takes the whole setting or only the fields to change; a value the setting cannot use is a 422. The platform owner changes a default through `PUT /admin/config/{key}`, with the same check.

## C13 offline hardening

I confirmed each gap with a failing test or a reproduction before fixing it.

| # | Gap | Fix |
|---|-----|-----|
| 1 | App shell and routes were not precached, so a cold start offline showed the browser error page | `public/sw.js` v4 precaches the shell, an offline page and each route's assets after sign-in (`sw-routes.js`, node tested) |
| 2 | Two equal split payments shared one Idempotency-Key and the second was dropped | Each queued payment carries its own uuid (`pay-{local_id}`); old rows keep their old key |
| 3 | A reused Idempotency-Key with a different body replayed the first response | `idempotency_keys.request_hash`; a mismatch returns 422 `idempotency_key_body_mismatch` |
| 4 | An offline sale that failed a late check (approval, promotion limit, cashier limit) was rejected after the customer had paid | Accepted and flagged under `metadata.offline_review`; `GET /orders/offline-review` and `POST /orders/{id}/offline-review/resolve` (accepted or voided, note required, audited) |
| 5 | A bundled payment could post twice when a separate queued payment existed | The bundle posts only when no queued payment covers the order |
| 6 | Synced rows were never pruned and pending queries scanned every row | Synced rows older than 7 days are pruned hourly; a `pending` index serves the queue reads (Dexie v9) |
| 7 | Two tabs could drain the same queue | `navigator.locks` lock `pos-offline-drain` |
| 8 | No customers offline | Searched and created customers and their credit are cached on the device; offline the picker searches that list, a new customer is kept locally, and a credit sale is checked against the cached limit, refused above it and flagged `offline_credit` for review on sync |
| 9 | No customer receipt for an offline sale | A provisional receipt is built from the queued order and payments, labelled "Offline XXXXXX" |
| 10 | Oversold stock went unnoticed after a drain | After a full drain the catalog is refreshed and items below zero are listed with a Refresh stock action |
| 11 | The offline session used a placeholder token | A real offline session token, reused while the online token is still valid |
| 12 | Tidy ups | Header comments, persistent storage request, notification when no window is open |

Managers resolve flagged offline sales from Approvals, Offline sales.

## C32 cashier limits and the approval ladder

- Limits resolve per till, then per outlet, then the tenant default. An action beyond a limit gets 422 with `limit_approval: true` and the ladder route.
- The till raises `POST /{tenant}/pos/approval-requests`. An approver approves on the spot with a staff card scan, PIN (step-up) or one-time code (the existing `approval_codes`, `step_up` and manager cards, action `approval.request`), or from the Approvals inbox (`GET /approval-requests`, Approve, Decline with a reason). Multi-level and multi-approver rules are honoured; nobody approves their own request; the owner is the final approver on critical actions.
- The cashier repeats the action; the approved request rides in `X-Approval-Request-ID` (or the body field) and is consumed once, checking action, amount and that the person using it raised it.
- Gated today: discount (order create), void, return, credit sale, no-sale drawer open. Managers act on their own authority.
- Approvals stay in pos-api; no second approval store is created in another service.

## C11 off-system receipts

`/{tenant}/pos/off-system-sheets`: create, photo upload (private object storage, new versions kept until approval), lines, Fix (audited before and after, with a reason), remove, Reconcile (sheet vs lines vs bank), submit, request a new version, reject with a reason, approve. Checks: already posted (number, amount and customer), repeated on the sheet, outside the book series, items not adding up, no items (warning), bad amount. Approval posts every line as a sale on the sheet's business date through the sales import path and hard-deletes every photo version; lines and the audit log stay.

## C12 invoice reference on paybill

With `pos.c2b_account_reference` on, a credit sale stamps `paybill_account_ref` and registers a `pos_credit_sale` C2B account route in treasury. Treasury leaves a matching confirmation open for the tenant and publishes `treasury.c2b.payment_routed`; pos-api claims it and settles the sale through settle-credit. A failure leaves the payment in the C2B inbox for a cashier.

## C37 interchangeable items

- inventory-api owns the link in item metadata (`interchangeable`: a substitute `group`, both ways, and one-way `alternatives`), switched on per tenant with `TenantInventoryConfig.settings.interchangeable_items.enabled` (off by default). Endpoints: `GET /inventory/items/{itemId}/alternatives?outlet_id=` (alternatives with stock at the outlet, in stock first) and `PUT /inventory/items/{itemId}/interchangeable` (audited).
- pos-api proxies `GET /pos/catalog/items/{id}/alternatives` (inventory down reads as none) and serves `GET /pos/reports/substitutions` (per branch, requested item and sold item).
- The till offers an in-stock alternative when the cart asks for more than the outlet holds; Sell swaps the units and stamps `substituted_for` on the line, so stock comes off the item that left the shelf.

## Open items

- C10 close-of-day deposit instruction (waits on treasury C1).
- C37 screens: inventory-ui has the setting toggle (Settings) and the link editor (item detail, Interchangeable items); pos-ui has Reports, Substitutions.
