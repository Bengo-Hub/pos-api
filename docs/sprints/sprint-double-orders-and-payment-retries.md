# Double orders and payment retries (2026-12-29)

## Why

A shop reported that its monthly sales total kept going down. The books were right. The total fell because duplicate sales were being found and voided one after another. I traced where the duplicates came from and closed each source, so one sale makes one order however many times its payment is tried.

## What I found

The till creates the order first and takes the payment second. Every cause below sits between those two steps.

1. A payment that was declined, cancelled or closed made the till forget the order while the cart stayed on screen. The next attempt created another order. The first stayed in Drafts, unpaid.
2. The payment bar sent the order without the manual discount. The server's total was then higher than the screen's, so a full payment on screen was a part payment on the server.
3. A payment that did not cover the order was shown as settled. The sale stayed in Drafts with money on it, and staff who found it there rang it up again.
4. The split window kept its state between bills. After an equal split, the next bill opened with its first payer marked paid, and the second payer's half closed it on screen.
5. Paying with loyalty points took the points and recorded the payment, but never closed the order. No shop had used it yet. The same endpoint did not check that the order belonged to the signed-in business.
6. Closing the payment window on Add Sale cleared the form without a word about the unpaid sale it had just saved.
7. Tables and Online Orders asked for the whole bill again on an order that was already part paid.
8. A sale rung up offline lost its modifiers, notes and course, because the queue copied a fixed list of fields.
9. By Item split on a discounted bill charged each guest the plain line prices, so together they paid more than the bill.
10. The event that says an online payment went through was acknowledged whatever happened. One that arrived while the database was away would have left a paid sale unpaid on the till. I checked every confirmed payment of the last 120 days and none was lost this way.

## Rules now

- One cart makes one order. The till remembers the unpaid order of the cart, also after a reload, and a retry charges that order.
- When the cart changes, the new order names the old one in `replaces_client_reference` and the server voids the old one as a duplicate. The server does this only when the old order has no completed or pending payment and the caller could remove it anyway. Otherwise it leaves it alone and logs it.
- After an online payment attempt the first order stays in Drafts when the cart changes, because its payment may still arrive.
- The server says what an order still owes (`order_status` and `outstanding` on the payment response). No payment screen shows a bill as settled while something is owed. It asks for the balance on the same order.
- A part of a bill, such as one line of a split or a job deposit, is marked `partPayment` in the payment window, so a balance after it is expected.
- An order that turns out to be paid is never charged again.
- Offline, or with an older server, the balance is not known and the till behaves as before.
- A payment confirmation that cannot be recorded is tried again for about 36 minutes. A repeat closes a sale whose money was recorded but which was not closed.

## What changed

pos-api:
- `49fc0d8`: `replaces_client_reference` on order create (`orders_replace.go`), `order_status` and `outstanding` on `POST .../payments/intent` (`payments.OrderBalance`).
- `RedeemToOrder` closes an order its points cover, returns `order_status` and `outstanding`, answers 404 for an order of another business and 409 for a sale that is closed or already paid.
- `treasury_subscriber.go` retries `treasury.payment.succeeded` and `treasury.payment.failed` (`orders.RetryEvent`). A payment of another service is ignored.

pos-ui:
- `0469cfe`: the payment bar sends the discount.
- `acf32e9`: the till remembers the unpaid order (`src/lib/pos/open-order.ts`), for the terminal's payment bar and Save to Drafts.
- The payment window, split window, Add Sale, Tables, Online Orders and points follow the same balance rule. The split window starts afresh for each order. The offline queue keeps the whole line. Guests of a By Item split share a bill discount (`src/lib/pos/split-bill.ts`).

## Checks

- pos-ui `node-tests/open-order.test.ts` and `node-tests/split-bill.test.ts`: the rules, without a browser.
- pos-ui `e2e/retry-same-order.spec.ts`: 11 scenarios against a production build with every order and payment answered by the test, so nothing is written. The four newest failed on the build before this change. The run command is at the top of the file.
- pos-api `orders_replace_test.go`, `order_balance_test.go`, `loyalty_redeem_order_test.go`, `treasury_payment_event_test.go`.

## Open

- [x] Loyalty points in the books. Decided 2026-12-30: points are a discount. treasury-api books them to 4420 Loyalty Points Discount, which lowers revenue, and VAT stays on the full price. A sale reversal sends the points part as refund channel `loyalty` and gives the customer the points back (`salecorrection.ReturnRedeemedPoints`). Tests: `reversals/points_reversal_test.go`, `reversals/full_void_test.go`. treasury-api ships first, because an older one does not know the channel.
- [x] A customer return of a sale paid with points. Decided 2026-12-30: the part paid with points comes back as points, and only the part paid with money is refunded as money (`returns/points.go`, tests in `points_test.go`). The return page and the exchange message show how much money to hand over. A sale cancelled after a part return counts the points already given back.
- [ ] A replacement taken in an exchange is paid by exchange credit. When it is returned later, the part that began as points is refunded as money. It needs two visits to happen and no shop takes points yet, so I left it.
- [x] Unpaid duplicates made before the fix. The ones the shop confirmed are voided, each marked with the sale it repeats.
- [ ] Part-paid drafts made before the fix. Left open on purpose (2026-12-30) until the shops say what became of each.
- [ ] An online payment that succeeds on a voided order has no screen. It has never happened, so I built none.
