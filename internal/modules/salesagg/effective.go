// Package salesagg holds the SQL pieces every sales aggregate shares, so a recap, a report and
// an export all select the same orders and read the same quantities.
//
// KEEP IN SYNC: EffectiveIn and EffectiveBefore are the raw SQL twins of effectiveDateGTE,
// effectiveDateLT and effectiveDateLTE (internal/http/handlers/order_date_range.go), and
// ActiveQty is the twin of the void fraction in handlers.AttributeOrderLines. A change to one
// side is made to the other in the same commit.
package salesagg

import "fmt"

// CompletedStatus is the only order status that counts as a sale in every report.
const CompletedStatus = "completed"

// EffectiveDate is an order's reporting instant: the business_date override when set, else the
// offline device time, else created_at (orders.EffectiveOrderDate).
func EffectiveDate(alias string) string {
	return fmt.Sprintf("COALESCE(%[1]s.business_date, %[1]s.offline_created_at, %[1]s.created_at)", alias)
}

// RingTime is when the sale was rung up at the till: the offline device time when set, else
// created_at. A business_date move changes the reporting day, not the hour of the sale.
func RingTime(alias string) string {
	return fmt.Sprintf("COALESCE(%[1]s.offline_created_at, %[1]s.created_at)", alias)
}

// EffectiveIn keeps orders whose effective date is in [from, to). from and to are placeholders
// such as "$2". It is written as three branches, not one COALESCE, so Postgres can bitmap-OR
// the (tenant_id, created_at), (tenant_id, business_date) and (tenant_id, offline_created_at)
// indexes instead of scanning the tenant's whole history.
func EffectiveIn(alias, from, to string) string {
	return fmt.Sprintf(`((%[1]s.business_date IS NOT NULL AND %[1]s.business_date >= %[2]s AND %[1]s.business_date < %[3]s)
  OR (%[1]s.business_date IS NULL AND %[1]s.offline_created_at IS NOT NULL AND %[1]s.offline_created_at >= %[2]s AND %[1]s.offline_created_at < %[3]s)
  OR (%[1]s.business_date IS NULL AND %[1]s.offline_created_at IS NULL AND %[1]s.created_at >= %[2]s AND %[1]s.created_at < %[3]s))`, alias, from, to)
}

// EffectiveBefore keeps orders whose effective date is before the placeholder before.
func EffectiveBefore(alias, before string) string {
	return fmt.Sprintf(`((%[1]s.business_date IS NOT NULL AND %[1]s.business_date < %[2]s)
  OR (%[1]s.business_date IS NULL AND %[1]s.offline_created_at IS NOT NULL AND %[1]s.offline_created_at < %[2]s)
  OR (%[1]s.business_date IS NULL AND %[1]s.offline_created_at IS NULL AND %[1]s.created_at < %[2]s))`, alias, before)
}

// ActiveQty is a line's quantity after voids: quantity less voided_qty, never below zero, and
// the plain quantity when nothing was voided or the quantity is not positive.
func ActiveQty(alias string) string {
	return fmt.Sprintf("(CASE WHEN %[1]s.voided_qty IS NOT NULL AND %[1]s.quantity > 0 THEN GREATEST(%[1]s.quantity - %[1]s.voided_qty, 0) ELSE %[1]s.quantity END)", alias)
}
