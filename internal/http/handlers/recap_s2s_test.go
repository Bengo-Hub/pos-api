package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Bengo-Hub/httpware/recap"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/modules/yearrecap"
)

// recapS2SSettings hands back a fixed platform row (recap.OverrideStore).
type recapS2SSettings struct{ platform string }

func (s recapS2SSettings) Overrides(context.Context, uuid.UUID) (string, string, error) {
	return s.platform, "", nil
}

// recapS2SAccounts resolves no accounts, or blocks until the request budget ends when hang is set.
type recapS2SAccounts struct{ hang bool }

func (a recapS2SAccounts) Accounts(ctx context.Context, _, _ uuid.UUID) ([]string, []string, error) {
	if a.hang {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	return nil, nil, nil
}

func recapS2SServe(t *testing.T, settings recap.OverrideStore, accounts yearrecap.AccountResolver, query string) *httptest.ResponseRecorder {
	return recapS2SServeAt(t, "customer", settings, accounts, query)
}

func recapS2SServeAt(t *testing.T, route string, settings recap.OverrideStore, accounts yearrecap.AccountResolver, query string) *httptest.ResponseRecorder {
	t.Helper()
	t.Setenv("RECAP_DEFAULTS", "")
	svc := yearrecap.NewService(yearrecap.NewStore(nil), accounts, settings, nil, nil,
		yearrecap.Options{WaitBudget: 30 * time.Millisecond, ComputeBudget: time.Second})
	h := NewRecapHandler(zap.NewNop(), svc, nil)
	r := chi.NewRouter()
	r.Get("/{tenantID}/s2s/recap/customer", h.S2SCustomer)
	r.Get("/{tenantID}/s2s/recap/business", h.S2SBusiness)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+uuid.NewString()+"/s2s/recap/"+route+"?"+query, nil))
	return rec
}

// The business year for MarketFlow's combined page: only the answers that need no database
// here (the figures themselves are covered by the PG recap tests).
func TestRecapS2SBusiness(t *testing.T) {
	lastYear := time.Now().Year() - 1
	cases := []struct {
		name     string
		settings recap.OverrideStore
		query    string
		status   int
		body     string
	}{
		{"recaps switched off is no content", recapS2SSettings{`{"enabled": false}`}, "year=" + itoa(lastYear), http.StatusNoContent, ""},
		{"a future year is no content", recapS2SSettings{}, "year=" + itoa(time.Now().Year()+1), http.StatusNoContent, ""},
		{"a missing year is refused", recapS2SSettings{}, "", http.StatusBadRequest, "invalid_year"},
		{"a bad year is refused", recapS2SSettings{}, "year=1999", http.StatusBadRequest, "invalid_year"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := recapS2SServeAt(t, "business", c.settings, recapS2SAccounts{}, c.query)
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d (body %s)", rec.Code, c.status, rec.Body.String())
			}
			if c.body != "" && !strings.Contains(rec.Body.String(), c.body) {
				t.Fatalf("body %s lacks %q", rec.Body.String(), c.body)
			}
			if c.status == http.StatusNoContent && rec.Body.Len() != 0 {
				t.Fatalf("a 204 carries no body, got %s", rec.Body.String())
			}
		})
	}
}

func TestRecapS2SCustomer(t *testing.T) {
	contact := "crm_contact_id=" + uuid.NewString()
	lastYear := time.Now().Year() - 1 // always final, so open while recaps are enabled

	cases := []struct {
		name     string
		settings recap.OverrideStore
		accounts yearrecap.AccountResolver
		query    string
		status   int
		body     string
	}{
		{"recaps switched off is no content", recapS2SSettings{`{"enabled": false}`}, recapS2SAccounts{},
			contact + "&year=" + itoa(lastYear), http.StatusNoContent, ""},
		{"a contact with no account here is no content", recapS2SSettings{}, recapS2SAccounts{},
			contact + "&year=" + itoa(lastYear), http.StatusNoContent, ""},
		{"a future year is no content", recapS2SSettings{}, recapS2SAccounts{},
			contact + "&year=" + itoa(time.Now().Year()+1), http.StatusNoContent, ""},
		{"a missing contact id is refused", recapS2SSettings{}, recapS2SAccounts{},
			"year=" + itoa(lastYear), http.StatusBadRequest, "invalid_contact_id"},
		{"a bad year is refused", recapS2SSettings{}, recapS2SAccounts{},
			contact + "&year=abc", http.StatusBadRequest, "invalid_year"},
		{"a hanging lookup answers busy within the budget", recapS2SSettings{}, recapS2SAccounts{hang: true},
			contact + "&year=" + itoa(lastYear), http.StatusServiceUnavailable, "recap_busy"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			start := time.Now()
			rec := recapS2SServe(t, c.settings, c.accounts, c.query)
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d (body %s)", rec.Code, c.status, rec.Body.String())
			}
			if c.body != "" && !strings.Contains(rec.Body.String(), c.body) {
				t.Fatalf("body %s lacks %q", rec.Body.String(), c.body)
			}
			if c.status == http.StatusNoContent && rec.Body.Len() != 0 {
				t.Fatalf("a 204 carries no body, got %s", rec.Body.String())
			}
			if c.status == http.StatusServiceUnavailable && rec.Header().Get("Retry-After") == "" {
				t.Fatalf("a busy answer says when to come back")
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Fatalf("the request took %s", took)
			}
		})
	}
}
