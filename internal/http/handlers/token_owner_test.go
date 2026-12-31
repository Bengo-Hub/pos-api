package handlers

import (
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"

	authclient "github.com/Bengo-Hub/shared-auth-client"
)

// fakeSSO verifies like authclient.Validator: a token signed with a key it does not hold makes it
// fetch the keys, which is counted here.
type fakeSSO struct {
	keys    map[string]*rsa.PublicKey
	fetches int
}

func (f *fakeSSO) ValidateToken(token string) (*authclient.Claims, error) {
	parsed, err := jwt.ParseWithClaims(token, &authclient.Claims{}, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		if key := f.keys[kid]; key != nil {
			return key, nil
		}
		f.fetches++
		return nil, fmt.Errorf("key %s not found in JWKS", kid)
	})
	if err != nil {
		return nil, fmt.Errorf("parse token: %w", err)
	}
	return parsed.Claims.(*authclient.Claims), nil
}

func TestTokenOwner(t *testing.T) {
	secret := []byte("a terminal secret for this test only")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pin := func(secret []byte, expires time.Duration) string {
		token, serr := jwt.NewWithClaims(jwt.SigningMethodHS256, terminalClaims{RegisteredClaims: jwt.RegisteredClaims{
			Subject: "cashier", Issuer: terminalIssuer, ExpiresAt: jwt.NewNumericDate(time.Now().Add(expires)),
		}}).SignedString(secret)
		if serr != nil {
			t.Fatal(serr)
		}
		return token
	}
	sso := func(k *rsa.PrivateKey, kid string, expires time.Duration) string {
		token := jwt.NewWithClaims(jwt.SigningMethodRS256, authclient.Claims{RegisteredClaims: jwt.RegisteredClaims{
			Subject: "manager", ExpiresAt: jwt.NewNumericDate(time.Now().Add(expires)),
		}})
		token.Header["kid"] = kid
		signed, serr := token.SignedString(k)
		if serr != nil {
			t.Fatal(serr)
		}
		return signed
	}
	request := func(ip, auth string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("X-Real-IP", ip)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		return r
	}

	t.Run("only a verified token has a user", func(t *testing.T) {
		o := NewTokenOwner(secret, &fakeSSO{keys: map[string]*rsa.PublicKey{"k1": &key.PublicKey}}, zap.NewNop())
		for name, tc := range map[string]struct{ auth, want string }{
			"PIN sign-in":              {"Bearer " + pin(secret, time.Hour), "cashier"},
			"SSO sign-in":              {"Bearer " + sso(key, "k1", time.Hour), "manager"},
			"lower-case scheme":        {"bearer " + sso(key, "k1", time.Hour), "manager"},
			"expired PIN sign-in":      {"Bearer " + pin(secret, -time.Hour), ""},
			"PIN with another secret":  {"Bearer " + pin([]byte("some other secret"), time.Hour), ""},
			"expired SSO sign-in":      {"Bearer " + sso(key, "k1", -time.Hour), ""},
			"SSO signed by someone":    {"Bearer " + sso(other, "k1", time.Hour), ""},
			"no token":                 {"", ""},
			"not a token":              {"Bearer nonsense", ""},
			"another kind of sign-in":  {"Basic abc", ""},
			"scheme without its token": {"Bearer ", ""},
		} {
			if got := o.UserID(request("203.0.113.1", tc.auth)); got != tc.want {
				t.Errorf("%s: user %q, want %q", name, got, tc.want)
			}
		}
	})

	t.Run("forged keys cannot flood the sign-in service", func(t *testing.T) {
		v := &fakeSSO{keys: map[string]*rsa.PublicKey{"k1": &key.PublicKey}}
		o := NewTokenOwner(secret, v, zap.NewNop())
		if o.UserID(request("203.0.113.1", "Bearer "+sso(key, "k1", time.Hour))) != "manager" {
			t.Fatal("a real sign-in was not recognised")
		}
		for i := range 50 {
			o.UserID(request("203.0.113.1", "Bearer "+sso(other, fmt.Sprintf("forged-%d", i), time.Hour)))
		}
		if v.fetches > unknownKeyChecks {
			t.Errorf("%d key fetches, want at most %d", v.fetches, unknownKeyChecks)
		}
		// The real key was seen before, so signed-in people on that address are still recognised.
		if got := o.UserID(request("203.0.113.1", "Bearer "+sso(key, "k1", time.Hour))); got != "manager" {
			t.Errorf("user %q after the forged tokens", got)
		}
	})

	t.Run("a withdrawn key goes back under the cap", func(t *testing.T) {
		v := &fakeSSO{keys: map[string]*rsa.PublicKey{"k1": &key.PublicKey}}
		o := NewTokenOwner(secret, v, zap.NewNop())
		token := "Bearer " + sso(key, "k1", time.Hour)
		o.UserID(request("203.0.113.1", token))
		delete(v.keys, "k1")
		for range 50 {
			if got := o.UserID(request("203.0.113.1", token)); got != "" {
				t.Fatalf("user %q from a withdrawn key", got)
			}
		}
		if v.fetches > unknownKeyChecks+1 {
			t.Errorf("%d key fetches, want at most %d", v.fetches, unknownKeyChecks+1)
		}
	})
}
