package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	ratelimit "github.com/Bengo-Hub/shared-ratelimit"
)

// unknownKeyChecks is how many SSO tokens signed with a key this pod has not seen yet are checked
// per client address and minute. Each such check can make the validator fetch auth-api's keys, so
// without a cap forged tokens would turn into requests to auth-api before any limit applies.
const unknownKeyChecks = 10

// ssoTokenValidator is the part of authclient.Validator that TokenOwner needs.
type ssoTokenValidator interface {
	ValidateToken(token string) (*authclient.Claims, error)
}

// TokenOwner tells the rate limiter whose token a request carries. It runs before the limiter, so it
// only trusts tokens it has verified, and it never answers the request itself: RequireAnyAuth still
// decides who may enter.
type TokenOwner struct {
	terminalSecret []byte
	sso            ssoTokenValidator
	knownKeys      sync.Map // ids of the SSO keys that have verified a token on this pod
	unknownKeys    *ratelimit.Limiter
}

// NewTokenOwner takes the secret of the terminal (PIN) tokens and the validator of the SSO tokens.
func NewTokenOwner(terminalSecret []byte, sso ssoTokenValidator, log *zap.Logger) *TokenOwner {
	// No Redis: the validator and its keys belong to this pod, and so does the cap.
	return &TokenOwner{terminalSecret: terminalSecret, sso: sso, unknownKeys: ratelimit.NewLimiter(nil, log, "pos-unknown-key")}
}

// UserID returns the user of the request's bearer token, or "" when it has none that is valid.
func (o *TokenOwner) UserID(r *http.Request) string {
	scheme, token, found := strings.Cut(r.Header.Get("Authorization"), " ")
	token = strings.TrimSpace(token)
	if !found || token == "" || !strings.EqualFold(scheme, "bearer") {
		return ""
	}
	if claims, err := validateTerminalJWT(token, o.terminalSecret); err == nil {
		return claims.Subject
	}
	if o.sso == nil {
		return ""
	}
	parsed, _, err := jwt.NewParser().ParseUnverified(token, &jwt.RegisteredClaims{})
	if err != nil {
		return ""
	}
	key, _ := parsed.Header["kid"].(string)
	if key == "" {
		return ""
	}
	if _, known := o.knownKeys.Load(key); !known && !o.mayCheckUnknownKey(r.Context(), r) {
		return ""
	}
	claims, err := o.sso.ValidateToken(token)
	if err != nil {
		// The key was withdrawn: back to the capped path, since every check would fetch the keys.
		if errors.Is(err, jwt.ErrTokenUnverifiable) {
			o.knownKeys.Delete(key)
		}
		return ""
	}
	o.knownKeys.Store(key, struct{}{})
	return claims.Subject
}

func (o *TokenOwner) mayCheckUnknownKey(ctx context.Context, r *http.Request) bool {
	ok, _ := o.unknownKeys.Allow(ctx, ratelimit.IPKey(r), ratelimit.Options{
		Limit: unknownKeyChecks, Window: time.Minute, ExpectedReplicas: 1,
	}, 1)
	return ok
}
