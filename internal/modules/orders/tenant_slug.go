package orders

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// treasuryTenant is the tenant reference for a treasury S2S call: the caller's slug when it
// has one, else the slug on the local tenant row, else the tenant id (treasury resolves either).
//
// Several callers have no slug to hand (the till's create-sale request, a return's exchange
// sale, a PIN or terminal token without the slug claim). Sent empty, the treasury path became
// /s2s//taxes/{code} and treasury answered 400 "tenant context required", so every coded line
// silently lost its rate and fell back to the outlet's flat VAT.
func (s *Service) treasuryTenant(ctx context.Context, tenantID uuid.UUID, slug string) string {
	if slug = strings.TrimSpace(slug); slug != "" {
		return slug
	}
	if tenantID == uuid.Nil {
		return ""
	}
	if t, err := s.client.Tenant.Get(ctx, tenantID); err == nil && strings.TrimSpace(t.Slug) != "" {
		return t.Slug
	} else if err != nil {
		s.log.Warn("tenant slug not found for a treasury call, using the tenant id",
			zap.String("tenant_id", tenantID.String()), zap.Error(err))
	}
	return tenantID.String()
}
