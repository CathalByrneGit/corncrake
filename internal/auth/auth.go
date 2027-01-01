// Package auth checks bearer tokens and what each one may do.
package auth

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/CathalByrneGit/corncrake/internal/store"
	"github.com/CathalByrneGit/corncrake/internal/web"
)

// DevSecret signs tokens in development only. It is public.
const DevSecret = "corncrake-development-secret-not-for-production"

// Published secrets that must never protect a real server.
var published = []string{DevSecret, "ehecs-dev-secret-replace-in-production"}

// Keys verifies tokens: RS256 if Public is set, otherwise HS256.
type Keys struct {
	Public *rsa.PublicKey
	Secret []byte
}

// LoadKeys reads the key settings. Without a usable key a production server must
// not start, so there is no silent fallback.
func LoadKeys(publicPEM, secret string, development bool) (Keys, error) {
	if publicPEM != "" {
		// .env files and some hosts store the line breaks as \n.
		block, _ := pem.Decode([]byte(strings.ReplaceAll(publicPEM, `\n`, "\n")))
		if block == nil {
			return Keys{}, errors.New("JWT_PUBLIC_KEY is not a PEM key")
		}
		k, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return Keys{}, err
		}
		pub, ok := k.(*rsa.PublicKey)
		if !ok || pub.N.BitLen() < 2048 {
			return Keys{}, errors.New("JWT_PUBLIC_KEY must be an RSA key of at least 2048 bits")
		}
		return Keys{Public: pub}, nil
	}
	if development {
		if secret == "" {
			secret = DevSecret
		}
		return Keys{Secret: []byte(secret)}, nil
	}
	for _, p := range published {
		if secret == p {
			return Keys{}, errors.New("JWT_SECRET is a published example: anyone could forge tokens with it")
		}
	}
	if len(secret) < 32 {
		return Keys{}, errors.New("set JWT_PUBLIC_KEY, or JWT_SECRET with at least 32 characters")
	}
	return Keys{Secret: []byte(secret)}, nil
}

// Identity is who a valid token belongs to.
type Identity struct {
	Holding string
	Tenants []string
	Admin   bool
	TokenID string
	Expires time.Time
}

// May reports whether the token covers the tenant.
func (i *Identity) May(tenantID string) bool {
	for _, t := range i.Tenants {
		if t == tenantID {
			return true
		}
	}
	return false
}

type claims struct {
	jwt.RegisteredClaims
	Holding string   `json:"holdingNumber"`
	Tenants []string `json:"tenants"`
	Role    string   `json:"role"`
}

type ctxKey struct{}

// From returns the caller's identity.
func From(ctx context.Context) *Identity {
	i, _ := ctx.Value(ctxKey{}).(*Identity)
	return i
}

// Require lets through only requests with a valid, unrevoked token.
func Require(k Keys, s store.Store, p web.Proxies) func(http.Handler) http.Handler {
	method := "HS256"
	if k.Public != nil {
		method = "RS256"
	}
	parser := jwt.NewParser(jwt.WithValidMethods([]string{method}), jwt.WithExpirationRequired(), jwt.WithLeeway(30*time.Second))
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip, _ := p.Client(r)
			fail := func(code, msg string) {
				slog.Warn("AUTH_FAIL", "reason", code, "ip", ip, "path", r.URL.Path)
				w.Header().Set("WWW-Authenticate", "Bearer")
				web.Error(w, http.StatusUnauthorized, code, msg)
			}
			raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok {
				fail("UNAUTHORISED", "Send the header Authorization: Bearer <token>.")
				return
			}
			var c claims
			_, err := parser.ParseWithClaims(raw, &c, func(*jwt.Token) (any, error) {
				if k.Public != nil {
					return k.Public, nil
				}
				return k.Secret, nil
			})
			switch {
			case errors.Is(err, jwt.ErrTokenExpired):
				fail("TOKEN_EXPIRED", "The token has expired.")
				return
			case err != nil:
				fail("INVALID_TOKEN", "The token is not valid. It must be signed by this service and have an expiry.")
				return
			case c.Holding == "" && c.Role != "admin":
				fail("INVALID_TOKEN", "The token does not name a holding number.")
				return
			}
			id := c.ID
			if id == "" { // no jti claim: a fingerprint of the token works as well
				sum := sha256.Sum256([]byte(raw))
				id = "sha256:" + hex.EncodeToString(sum[:])
			}
			revoked, err := s.IsRevoked(r.Context(), id)
			if err != nil {
				web.Unavailable(w, r, err) // never let a token through unchecked
				return
			}
			if revoked {
				fail("TOKEN_REVOKED", "The token has been revoked.")
				return
			}
			who := &Identity{Holding: c.Holding, Tenants: c.Tenants, Admin: c.Role == "admin", TokenID: id, Expires: c.ExpiresAt.Time}
			slog.Info("AUTH_SUCCESS", "holdingNumber", who.Holding, "admin", who.Admin, "ip", ip, "path", r.URL.Path)
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, who)))
		})
	}
}
