package oidc

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAuthorizationCodeExchangeValidatesKeycloakIdentity(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const issuer = "https://identity.example.test/realms/EchoPBX"
	const keyID = "test-key"
	const nonce = "nonce-from-auth-request"
	const verifier = "pkce-verifier-with-adequate-randomness-12345678901234567890"
	const clientID = "echopbx-gateway"
	const clientSecret = "client-secret-for-tests"
	provider := Provider{Issuer: issuer, AuthorizationEndpoint: issuer + "/protocol/openid-connect/auth", TokenEndpoint: issuer + "/protocol/openid-connect/token", JWKSURI: issuer + "/protocol/openid-connect/certs", EndSessionEndpoint: issuer + "/protocol/openid-connect/logout"}
	jwksBody, err := json.Marshal(map[string]any{"keys": []map[string]string{{"kty": "RSA", "use": "sig", "alg": "RS256", "kid": keyID, "n": base64.RawURLEncoding.EncodeToString(privateKey.PublicKey.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(bigEndianExponent(privateKey.PublicKey.E))}}})
	if err != nil {
		t.Fatal(err)
	}
	client := Client{Issuer: issuer, ClientID: clientID, ClientSecret: clientSecret, RedirectURL: "http://127.0.0.1:8080/v1/auth/callback"}
	client.HTTP = &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, ""
		switch r.URL.String() {
		case issuer + "/.well-known/openid-configuration":
			encoded, _ := json.Marshal(provider)
			body = string(encoded)
		case issuer + "/protocol/openid-connect/token":
			user, pass, ok := r.BasicAuth()
			formBytes, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(formBytes))
			if !ok || user != clientID || pass != clientSecret || form.Get("code_verifier") != verifier || form.Get("code") != "auth-code" {
				status, body = http.StatusUnauthorized, `{"error":"invalid token request"}`
				break
			}
			claims := jwt.MapClaims{"iss": issuer, "aud": clientID, "sub": "keycloak-user-42", "email": "agent@example.test", "name": "Echo Agent", "email_verified": true, "nonce": nonce, "iat": time.Now().Unix(), "exp": time.Now().Add(5 * time.Minute).Unix()}
			token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
			token.Header["kid"] = keyID
			signed, signErr := token.SignedString(privateKey)
			if signErr != nil {
				t.Errorf("sign test token: %v", signErr)
				status, body = http.StatusInternalServerError, `{}`
				break
			}
			encoded, _ := json.Marshal(TokenResponse{IDToken: signed})
			body = string(encoded)
		case issuer + "/protocol/openid-connect/certs":
			body = string(jwksBody)
		default:
			status, body = http.StatusNotFound, `{}`
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}

	discovered, err := client.Discover(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	authURL, err := url.Parse(client.AuthorizationURL(discovered, "state-value", nonce, verifier))
	if err != nil {
		t.Fatal(err)
	}
	challenge := sha256Text(verifier)
	if authURL.Query().Get("code_challenge") != challenge || authURL.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("authorization URL does not use PKCE S256: %s", authURL)
	}

	identity, err := client.Exchange(t.Context(), discovered, "auth-code", verifier, nonce)
	if err != nil {
		t.Fatal(err)
	}
	if identity.Subject != "keycloak-user-42" || identity.Email != "agent@example.test" || identity.Name != "Echo Agent" || !identity.EmailVerified || identity.IDToken == "" {
		t.Fatalf("unexpected validated identity: %#v", identity)
	}
	if _, err := client.Exchange(t.Context(), discovered, "auth-code", verifier, "wrong-nonce"); err == nil {
		t.Fatal("wrong nonce must be rejected")
	}
}

func sha256Text(value string) string {
	sum := sha256.Sum256([]byte(value))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
func bigEndianExponent(value int) []byte {
	var out []byte
	for value > 0 {
		out = append([]byte{byte(value)}, out...)
		value >>= 8
	}
	return out
}
