package oidc

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type Provider struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
	EndSessionEndpoint    string `json:"end_session_endpoint"`
}

type Client struct {
	Issuer, ClientID, ClientSecret, RedirectURL string
	HTTP                                        *http.Client
}

type TokenResponse struct {
	IDToken string `json:"id_token"`
}
type Identity struct {
	Subject, Email, Name, Nonce string
	EmailVerified               bool
	IDToken                     string
}

type jwks struct {
	Keys []struct{ Kty, Use, Alg, Kid, N, E string } `json:"keys"`
}

func (c Client) Discover(ctx context.Context) (Provider, error) {
	var p Provider
	u, err := url.Parse(strings.TrimRight(c.Issuer, "/") + "/.well-known/openid-configuration")
	if err != nil {
		return p, err
	}
	if u.Scheme != "https" || u.Host == "" {
		return p, errors.New("OIDC issuer must use HTTPS")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return p, err
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return p, fmt.Errorf("OIDC discovery failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return p, fmt.Errorf("OIDC discovery returned status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&p); err != nil {
		return p, errors.New("invalid OIDC discovery document")
	}
	if p.Issuer != strings.TrimRight(c.Issuer, "/") || !sameHTTPSHost(c.Issuer, p.AuthorizationEndpoint) || !sameHTTPSHost(c.Issuer, p.TokenEndpoint) || !sameHTTPSHost(c.Issuer, p.JWKSURI) || !sameHTTPSHost(c.Issuer, p.EndSessionEndpoint) {
		return Provider{}, errors.New("OIDC discovery endpoints do not match the configured HTTPS issuer")
	}
	return p, nil
}

func (c Client) AuthorizationURL(p Provider, state, nonce, verifier string) string {
	challenge := sha256.Sum256([]byte(verifier))
	q := url.Values{"client_id": {c.ClientID}, "redirect_uri": {c.RedirectURL}, "response_type": {"code"}, "scope": {"openid profile email"}, "state": {state}, "nonce": {nonce}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"}}
	return p.AuthorizationEndpoint + "?" + q.Encode()
}

func (c Client) Exchange(ctx context.Context, p Provider, code, verifier, nonce string) (Identity, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {c.RedirectURL}, "code_verifier": {verifier}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return Identity{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(c.ClientID, c.ClientSecret)
	resp, err := c.client().Do(req)
	if err != nil {
		return Identity{}, fmt.Errorf("OIDC code exchange failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Identity{}, fmt.Errorf("OIDC code exchange returned status %d", resp.StatusCode)
	}
	var tokens TokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tokens); err != nil || tokens.IDToken == "" {
		return Identity{}, errors.New("OIDC response did not contain an ID token")
	}
	identity, err := c.verifyIDToken(ctx, p, tokens.IDToken)
	if err != nil {
		return Identity{}, err
	}
	if identity.Subject == "" || identity.Email == "" || identity.Name == "" || !identity.EmailVerified || !constantTimeEqual(identity.Nonce, nonce) {
		return Identity{}, errors.New("OIDC identity is missing required verified claims")
	}
	identity.IDToken = tokens.IDToken
	return identity, nil
}

func (c Client) verifyIDToken(ctx context.Context, p Provider, raw string) (Identity, error) {
	var identity Identity
	var claims jwt.MapClaims
	parsed, err := jwt.ParseWithClaims(raw, &claims, func(token *jwt.Token) (any, error) {
		kid, _ := token.Header["kid"].(string)
		if kid == "" || token.Method.Alg() != jwt.SigningMethodRS256.Alg() {
			return nil, errors.New("unsupported OIDC signing key")
		}
		return c.signingKey(ctx, p.JWKSURI, kid)
	}, jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}), jwt.WithIssuer(strings.TrimRight(c.Issuer, "/")), jwt.WithAudience(c.ClientID), jwt.WithLeeway(60*time.Second))
	if err != nil || parsed == nil || !parsed.Valid {
		return identity, errors.New("OIDC ID token validation failed")
	}
	identity.Subject, _ = claims["sub"].(string)
	identity.Email, _ = claims["email"].(string)
	identity.Name, _ = claims["name"].(string)
	identity.Nonce, _ = claims["nonce"].(string)
	identity.EmailVerified, _ = claims["email_verified"].(bool)
	if azp, _ := claims["azp"].(string); azp != "" && azp != c.ClientID {
		return Identity{}, errors.New("OIDC authorized party does not match the client")
	}
	if identity.Name == "" {
		identity.Name, _ = claims["preferred_username"].(string)
	}
	return identity, nil
}

func (c Client) signingKey(ctx context.Context, endpoint, kid string) (any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OIDC JWKS returned status %d", resp.StatusCode)
	}
	var keys jwks
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&keys); err != nil {
		return nil, errors.New("invalid OIDC JWKS")
	}
	for _, key := range keys.Keys {
		if key.Kid != kid || key.Kty != "RSA" || key.Use != "sig" || (key.Alg != "" && key.Alg != "RS256") {
			continue
		}
		modulus, errN := base64.RawURLEncoding.DecodeString(key.N)
		exponent, errE := base64.RawURLEncoding.DecodeString(key.E)
		if errN != nil || errE != nil || len(exponent) == 0 || len(exponent) > 4 {
			return nil, errors.New("invalid OIDC RSA key")
		}
		e := 0
		for _, b := range exponent {
			e = e<<8 | int(b)
		}
		if e < 3 || e%2 == 0 {
			return nil, errors.New("invalid OIDC RSA exponent")
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(modulus), E: e}, nil
	}
	return nil, errors.New("no OIDC signing key matches token kid")
}

func (c Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}
}
func sameHTTPSHost(issuer, endpoint string) bool {
	u, err := url.Parse(endpoint)
	i, issuerErr := url.Parse(issuer)
	return err == nil && issuerErr == nil && u.Scheme == "https" && strings.EqualFold(u.Host, i.Host) && u.User == nil
}
func RandomString(bytes int) (string, error) {
	b := make([]byte, bytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) || a == "" {
		return false
	}
	var diff byte
	for i := range a {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}
