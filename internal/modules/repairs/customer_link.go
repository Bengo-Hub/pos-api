package repairs

import (
	"context"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/modules/customers"
)

// CustomerLinker links a customer typed in at intake to the MarketFlow CRM contact, which owns the
// customer (cross-service data ownership; owner, 8 December 2026). customers.Resolver implements
// it; the CRM links one person across tenants, so a customer who exists elsewhere is linked, not
// copied. Nil leaves the job unlinked.
type CustomerLinker interface {
	Link(ctx context.Context, tenantID uuid.UUID, phone, email, name string) (customers.Identity, error)
}

// WithCustomers wires the CRM link done at intake.
func (s *Service) WithCustomers(l CustomerLinker) *Service {
	s.customers = l
	return s
}

// linkCustomer returns the CRM identity for the intake details. Best effort and bounded inside
// the resolver: when the CRM cannot be reached the job keeps its snapshot and is linked later.
func (s *Service) linkCustomer(ctx context.Context, tenantID uuid.UUID, phone, name string) customers.Identity {
	if s.customers == nil || phone == "" {
		return customers.Identity{Phone: phone, Name: name}
	}
	ident, err := s.customers.Link(ctx, tenantID, phone, "", name)
	if err != nil {
		s.log.Warn("repair intake: customer not linked to the CRM", zap.Error(err))
	}
	if ident.Phone == "" {
		ident.Phone = phone
	}
	if ident.Name == "" {
		ident.Name = name
	}
	return ident
}
