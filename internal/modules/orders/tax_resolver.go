package orders

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	vat "github.com/Bengo-Hub/httpware/tax"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/modules/treasury"
)

const taxCodeCacheTTL = 10 * time.Minute

// TaxCodeInfo holds the resolved tax rate and KRA code for a single tax code.
type TaxCodeInfo struct {
	Code    string  `json:"code"`
	Rate    float64 `json:"rate"`     // e.g. 16.0
	KRACode string  `json:"kra_code"` // KRA eTIMS OSCU band: A exempt, B standard, C zero-rated, D non-VAT, E reduced
	TaxType string  `json:"tax_type"` // "vat", "excise", etc.
}

// TaxResolver fetches TaxCode definitions from treasury-api with Redis caching.
// Cache key pattern: pos:tax:{tenantSlug}:{taxCodeID}
// TTL: 10 minutes — tax rates rarely change; short enough to propagate updates.
type TaxResolver struct {
	treasury *treasury.Client
	redis    *redis.Client
	log      *zap.Logger
}

// NewTaxResolver creates a TaxResolver. redis may be nil (disables caching, always fetches).
func NewTaxResolver(treasuryClient *treasury.Client, redisClient *redis.Client, log *zap.Logger) *TaxResolver {
	return &TaxResolver{
		treasury: treasuryClient,
		redis:    redisClient,
		log:      log.Named("tax.resolver"),
	}
}

// Resolve returns the TaxCodeInfo for a given code string (e.g. "VAT-16").
// Returns nil, nil when the code is not found in treasury — callers should treat as tax-exempt.
// VAT is suppressed (rate 0, band D non-VAT) when the business is not VAT-active: a business that
// is not VAT-registered must not charge VAT, and its supplies are outside VAT, not zero-rated.
func (r *TaxResolver) Resolve(ctx context.Context, tenantSlug, taxCodeID string) (*TaxCodeInfo, error) {
	if r.treasury == nil || taxCodeID == "" {
		return nil, nil
	}
	if tenantSlug == "" {
		// Treasury refuses a tenantless path with a 400, so never send one. Callers resolve the
		// tenant first (Service.treasuryTenant); reaching here is a caller bug worth seeing.
		r.log.Error("tax code lookup without a tenant, skipped", zap.String("code", taxCodeID))
		return nil, nil
	}

	info, err := r.resolveCode(ctx, tenantSlug, taxCodeID)
	if err != nil || info == nil {
		return info, err
	}
	// Gate VAT on the tenant's registration status. Non-VAT taxes (excise etc.) pass through.
	if info.TaxType == "vat" && info.Rate > 0 && !r.vatActive(ctx, tenantSlug) {
		gated := *info
		gated.Rate = 0
		gated.KRACode = string(vat.BandNonVAT)
		return &gated, nil
	}
	return info, nil
}

// resolveCode fetches/caches a single TaxCode definition (rate/KRA code) from treasury.
func (r *TaxResolver) resolveCode(ctx context.Context, tenantSlug, taxCodeID string) (*TaxCodeInfo, error) {
	cacheKey := fmt.Sprintf("pos:tax:%s:%s", tenantSlug, taxCodeID)

	// Check Redis cache first
	if r.redis != nil {
		if cached, err := r.redis.Get(ctx, cacheKey).Bytes(); err == nil {
			var info TaxCodeInfo
			if json.Unmarshal(cached, &info) == nil {
				return &info, nil
			}
		}
	}

	// Fetch from treasury S2S
	tc, err := r.treasury.GetTaxCode(ctx, tenantSlug, taxCodeID)
	if err != nil {
		r.log.Warn("tax resolver: failed to fetch tax code from treasury",
			zap.String("tenant", tenantSlug),
			zap.String("code", taxCodeID),
			zap.Error(err),
		)
		return nil, nil // Non-fatal: fall back to no tax
	}
	if tc == nil {
		return nil, nil // Not configured — treat as no tax
	}

	info := &TaxCodeInfo{
		Code:    tc.Code,
		Rate:    float64(tc.Rate),
		KRACode: tc.KRACode,
		TaxType: tc.TaxType,
	}

	// Cache the result
	if r.redis != nil {
		if b, merr := json.Marshal(info); merr == nil {
			_ = r.redis.Set(ctx, cacheKey, b, taxCodeCacheTTL).Err()
		}
	}

	return info, nil
}

// vatActive reports whether the tenant should charge VAT (defaults TRUE on any error so we
// never silently stop a registered business from charging). Cached briefly in Redis.
func (r *TaxResolver) vatActive(ctx context.Context, tenantSlug string) bool {
	cacheKey := fmt.Sprintf("pos:vatactive:%s", tenantSlug)
	if r.redis != nil {
		if v, err := r.redis.Get(ctx, cacheKey).Result(); err == nil {
			return v == "1"
		}
	}
	profile, err := r.treasury.GetTaxProfile(ctx, tenantSlug)
	if err != nil || profile == nil {
		return true // permissive fallback — charge VAT per existing config
	}
	if r.redis != nil {
		val := "0"
		if profile.VATActive {
			val = "1"
		}
		_ = r.redis.Set(ctx, cacheKey, val, taxCodeCacheTTL).Err()
	}
	return profile.VATActive
}

// FiscalPin returns the tenant's KRA PIN for the receipt header — but ONLY when the
// tenant has activated eTIMS on treasury (the activation gate the whole doc→eTIMS link
// keys on). Unactivated tenants get "" and their receipts print no fiscal identity.
// Cached briefly in Redis alongside the VAT switch.
func (r *TaxResolver) FiscalPin(ctx context.Context, tenantSlug string) string {
	if r.treasury == nil || tenantSlug == "" {
		return ""
	}
	cacheKey := fmt.Sprintf("pos:fiscalpin:%s", tenantSlug)
	if r.redis != nil {
		if v, err := r.redis.Get(ctx, cacheKey).Result(); err == nil {
			return v // may be "" (cached negative)
		}
	}
	pin := ""
	if profile, err := r.treasury.GetTaxProfile(ctx, tenantSlug); err == nil && profile != nil && profile.EtimsActivated {
		pin = profile.KraPin
	}
	if r.redis != nil {
		_ = r.redis.Set(ctx, cacheKey, pin, taxCodeCacheTTL).Err()
	}
	return pin
}

// RoundOff returns the tenant's till round-off from the central tax settings (treasury
// tax_settings.round_off and round_off_step), cached like the VAT switch and dropped on
// treasury.tax.settings_changed. On any failure it returns the platform default (up to 1),
// which is what every till did before the setting existed.
func (r *TaxResolver) RoundOff(ctx context.Context, tenantSlug string) RoundOffPolicy {
	if r == nil || r.treasury == nil || tenantSlug == "" {
		return DefaultRoundOff
	}
	cacheKey := fmt.Sprintf("pos:roundoff:%s", tenantSlug)
	if r.redis != nil {
		if b, err := r.redis.Get(ctx, cacheKey).Bytes(); err == nil {
			var p RoundOffPolicy
			if json.Unmarshal(b, &p) == nil {
				return p.normalized()
			}
		}
	}
	profile, err := r.treasury.GetTaxProfile(ctx, tenantSlug)
	if err != nil || profile == nil {
		return DefaultRoundOff
	}
	p := RoundOffPolicy{Mode: profile.TaxSettings.RoundOff, Step: profile.TaxSettings.RoundOffStep}.normalized()
	if r.redis != nil {
		if b, merr := json.Marshal(p); merr == nil {
			_ = r.redis.Set(ctx, cacheKey, b, taxCodeCacheTTL).Err()
		}
	}
	return p
}

// InvalidateTenant deletes all cached tax data for a single tenant slug: every
// per-code rate (pos:tax:{slug}:*) plus the VAT-active switch (pos:vatactive:{slug}) and the
// till round-off (pos:roundoff:{slug}). Safe to call when Redis is not configured (no-op).
func (r *TaxResolver) InvalidateTenant(ctx context.Context, tenantSlug string) {
	if r.redis == nil || tenantSlug == "" {
		return
	}
	r.deleteByPattern(ctx, fmt.Sprintf("pos:tax:%s:*", tenantSlug))
	_ = r.redis.Del(ctx, fmt.Sprintf("pos:fiscalpin:%s", tenantSlug)).Err()
	_ = r.redis.Del(ctx, fmt.Sprintf("pos:roundoff:%s", tenantSlug)).Err()
	if err := r.redis.Del(ctx, fmt.Sprintf("pos:vatactive:%s", tenantSlug)).Err(); err != nil {
		r.log.Debug("tax resolver: failed to delete vatactive key", zap.String("tenant", tenantSlug), zap.Error(err))
	}
	r.log.Info("tax resolver: invalidated cached tax for tenant", zap.String("tenant", tenantSlug))
}

// InvalidateCode invalidates the cached rate for a single tax code under one tenant
// (pos:tax:{slug}:{code}) and the tenant VAT-active switch (a VAT-code change may flip
// the effective rate). Safe to call when Redis is not configured (no-op).
func (r *TaxResolver) InvalidateCode(ctx context.Context, tenantSlug, code string) {
	if r.redis == nil || tenantSlug == "" {
		return
	}
	if code != "" {
		key := fmt.Sprintf("pos:tax:%s:%s", tenantSlug, code)
		if err := r.redis.Del(ctx, key).Err(); err != nil {
			r.log.Debug("tax resolver: failed to delete tax key", zap.String("key", key), zap.Error(err))
		}
	}
	if err := r.redis.Del(ctx, fmt.Sprintf("pos:vatactive:%s", tenantSlug)).Err(); err != nil {
		r.log.Debug("tax resolver: failed to delete vatactive key", zap.String("tenant", tenantSlug), zap.Error(err))
	}
	r.log.Info("tax resolver: invalidated cached tax code",
		zap.String("tenant", tenantSlug), zap.String("code", code))
}

// InvalidateCodeAllTenants is the fallback path when the event's tenant UUID cannot be
// mapped to a slug. It SCANs for pos:tax:*:{code} across every tenant and deletes the
// matches, then flushes all per-tenant VAT-active switches (pos:vatactive:*) since a
// code change may affect the effective VAT rate. Safe when Redis is nil (no-op).
func (r *TaxResolver) InvalidateCodeAllTenants(ctx context.Context, code string) {
	if r.redis == nil || code == "" {
		return
	}
	r.deleteByPattern(ctx, fmt.Sprintf("pos:tax:*:%s", code))
	r.deleteByPattern(ctx, "pos:vatactive:*")
	r.deleteByPattern(ctx, "pos:fiscalpin:*")
	r.deleteByPattern(ctx, "pos:roundoff:*")
	r.log.Info("tax resolver: invalidated cached tax code across all tenants (no slug resolved)",
		zap.String("code", code))
}

// deleteByPattern SCANs Redis for keys matching pattern and deletes them in batches.
func (r *TaxResolver) deleteByPattern(ctx context.Context, pattern string) {
	if r.redis == nil {
		return
	}
	var cursor uint64
	for {
		keys, next, err := r.redis.Scan(ctx, cursor, pattern, 256).Result()
		if err != nil {
			r.log.Debug("tax resolver: SCAN failed", zap.String("pattern", pattern), zap.Error(err))
			return
		}
		if len(keys) > 0 {
			if derr := r.redis.Del(ctx, keys...).Err(); derr != nil {
				r.log.Debug("tax resolver: DEL failed", zap.String("pattern", pattern), zap.Error(derr))
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
}

// ComputeLineTax works out the VAT on one order line with the platform's shared calculator
// (github.com/Bengo-Hub/httpware/tax), so the till, treasury and KRA agree to the cent. An inclusive
// line total holds the VAT; an exclusive one has it added on top. Returns the VAT and the taxable
// value, each rounded to 2 decimal places.
func ComputeLineTax(lineTotal float64, taxRate float64, priceIncludesTax bool) (taxAmount, baseAmount float64) {
	if taxRate <= 0 || lineTotal <= 0 {
		return 0, lineTotal
	}
	net, tax, _ := vat.Split(lineTotal, taxRate, priceIncludesTax)
	return tax, net
}
