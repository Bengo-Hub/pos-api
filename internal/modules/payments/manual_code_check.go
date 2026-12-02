package payments

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/posorder"
	"github.com/bengobox/pos-service/internal/ent/pospayment"
	"github.com/bengobox/pos-service/internal/ent/roomfoliopayment"
	"github.com/bengobox/pos-service/internal/ent/roomguest"
)

// NormalizeManualCode applies the till's rules for a cashier-entered code to a payment taken
// outside the till (the hotel desk). It returns the canonical method and the tidied reference
// and label. An M-Pesa code must be present; MTN MoMo and Airtel Money need a transaction ID in
// the expected shape; Other needs a 2 to 40 character label. Codes are uppercased, and the label
// is kept only for Other. Every other method is returned as it came, without a label.
// The error message is ready to show to the cashier.
func NormalizeManualCode(method, ref, label string) (string, string, string, error) {
	req := RecordPaymentRequest{TenderMethod: canonicalTenderMethod(method), ExternalRef: ref, PaymentLabel: label}
	if req.TenderMethod == "mpesa_manual" {
		req.ExternalRef = strings.ToUpper(strings.TrimSpace(req.ExternalRef))
		if req.ExternalRef == "" {
			return "", "", "", errors.New("enter the M-Pesa transaction code")
		}
	}
	if err := normalizeManualTender(&req); err != nil {
		return "", "", "", errors.New(strings.TrimPrefix(err.Error(), "payments: "))
	}
	return req.TenderMethod, req.ExternalRef, req.PaymentLabel, nil
}

// ManualTenderName is the network's short name used in code messages: "M-Pesa", "MTN MoMo",
// "Airtel Money" or "Other".
func ManualTenderName(method string) string {
	return manualTenderName(canonicalTenderMethod(method))
}

// folioMethodSpellings are the RoomFolioPayment.method values that mean the given manual
// tender. The hotel desk has long stored a sighted M-Pesa code as "mpesa" or "manual".
func folioMethodSpellings(method string) []string {
	if method == "mpesa_manual" {
		return []string{"mpesa_manual", "mpesa", "manual"}
	}
	return []string{method}
}

// ErrManualCodeUsed matches (errors.Is) the refusal of a manual mobile money code that already
// settled another payment, here or in treasury. Handlers answer it with 409.
var ErrManualCodeUsed = errors.New("manual payment code already used")

// codeUsedError keeps the cashier-facing wording while matching ErrManualCodeUsed.
type codeUsedError struct{ msg string }

func (e *codeUsedError) Error() string        { return e.msg }
func (e *codeUsedError) Is(target error) bool { return target == ErrManualCodeUsed }

// manualCodeUsedErr is the refusal shown to the cashier for a code already used.
func manualCodeUsedErr(method, code string) error {
	return &codeUsedError{msg: fmt.Sprintf("payments: %s code %q has already been used to settle another sale", manualTenderName(method), code)}
}

// manualCodeLock is a query predicate that takes a transaction-scoped advisory lock on
// (tenant, code) when Postgres evaluates it. Ent's Tx has no raw Exec here, so the lock rides on a
// query of a row the caller knows exists, which makes Postgres evaluate it. Two people keying the
// same code at the same moment would otherwise both pass the reuse check before either commits.
// The lock is released when the transaction ends.
func manualCodeLock(tenantID uuid.UUID, code string) func(*entsql.Selector) {
	key := tenantID.String() + ":" + strings.ToUpper(strings.TrimSpace(code))
	return func(s *entsql.Selector) {
		s.Where(entsql.P(func(b *entsql.Builder) {
			// Advisory locks are Postgres only; the SQLite unit-test database skips the lock.
			if b.Dialect() != dialect.Postgres {
				b.WriteString("1 = 1")
				return
			}
			b.WriteString("(SELECT 1 FROM (SELECT pg_advisory_xact_lock(hashtext(").Arg(key).WriteString("))) AS manual_code_lock) = 1")
		}))
	}
}

// lockManualCode takes the code lock in the till's transaction, anchored on the order row it
// already locked.
func lockManualCode(ctx context.Context, tx *ent.Tx, tenantID, orderID uuid.UUID, code string) error {
	_, err := tx.POSOrder.Query().Where(posorder.ID(orderID), manualCodeLock(tenantID, code)).Exist(ctx)
	return err
}

// LockManualCodeForGuest takes the same code lock for a hotel desk payment, anchored on the stay's
// guest row. db must be the transaction the folio payment is written in; on the plain client the
// lock ends with its own statement and only the reuse check remains.
func LockManualCodeForGuest(ctx context.Context, db *ent.Client, tenantID, guestID uuid.UUID, code string) error {
	_, err := db.RoomGuest.Query().Where(roomguest.ID(guestID), manualCodeLock(tenantID, code)).Exist(ctx)
	return err
}

// ManualCodeUsed reports whether an M-Pesa, MTN MoMo or Airtel Money code has already settled a
// completed till payment or a completed hotel folio payment of the same network in this tenant.
// Other (other_manual) carries a free reference and is never checked, as at the till.
// The comparison ignores case.
func ManualCodeUsed(ctx context.Context, client *ent.Client, tenantID uuid.UUID, method, code string) (bool, error) {
	method = canonicalTenderMethod(method)
	code = strings.TrimSpace(code)
	if code == "" || !isCodeCheckedManualTender(method) {
		return false, nil
	}
	rows, err := client.POSPayment.Query().
		Where(
			pospayment.ExternalReferenceEqualFold(code),
			pospayment.Status(StatusCompleted),
			pospayment.HasOrderWith(posorder.TenantID(tenantID)),
		).
		Select(pospayment.FieldPaymentData).
		All(ctx)
	if err != nil {
		return false, err
	}
	for _, p := range rows {
		stored, _ := p.PaymentData["method"].(string)
		if sameManualMethod(stored, method) {
			return true, nil
		}
	}
	n, err := client.RoomFolioPayment.Query().
		Where(
			roomfoliopayment.TenantID(tenantID),
			roomfoliopayment.ReferenceEqualFold(code),
			roomfoliopayment.Status("completed"),
			roomfoliopayment.MethodIn(folioMethodSpellings(method)...),
		).
		Count(ctx)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}
