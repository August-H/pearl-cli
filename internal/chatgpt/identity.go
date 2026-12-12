package chatgpt

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"strings"
	"time"
)

type identityClaims struct {
	Issuer          string          `json:"iss"`
	Subject         string          `json:"sub"`
	Email           string          `json:"email"`
	Audience        json.RawMessage `json:"aud"`
	AuthorizedParty string          `json:"azp"`
	ExpiresAt       int64           `json:"exp"`
	NotBefore       int64           `json:"nbf"`
	Nonce           string          `json:"nonce"`
}

// verifyIdentity accepts only RS256 signatures from OpenAI's published keys.
// Never use an unverified JWT's email or subject as an account identity.
func (c *Client) verifyIdentity(ctx context.Context, raw, clientID, nonce string) (identityClaims, error) {
	var claims identityClaims
	fail := errors.New("ChatGPT identity could not be verified; sign in again")
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return claims, fail
	}
	decode := func(part string, value any) error {
		data, err := base64.RawURLEncoding.DecodeString(part)
		if err != nil {
			return err
		}
		return json.Unmarshal(data, value)
	}
	var header struct {
		Alg  string          `json:"alg"`
		Kid  string          `json:"kid"`
		Crit json.RawMessage `json:"crit"`
	}
	if decode(parts[0], &header) != nil || header.Alg != "RS256" || header.Kid == "" {
		return claims, fail
	}
	// Pearl understands no JWS extensions, so any critical header is rejected.
	if len(header.Crit) > 0 && string(header.Crit) != "null" {
		return claims, fail
	}
	var keys struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			Use string `json:"use"`
			Alg string `json:"alg"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := c.getJSON(ctx, c.authURL()+"/.well-known/jwks.json", &keys); err != nil {
		return claims, err
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return claims, fail
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	verified := false
	for _, key := range keys.Keys {
		if key.Kid != header.Kid || key.Kty != "RSA" || key.Use != "" && key.Use != "sig" || key.Alg != "" && key.Alg != "RS256" {
			continue
		}
		n, err := base64.RawURLEncoding.DecodeString(key.N)
		if err != nil {
			continue
		}
		exponent, ok := rsaExponent(key.E)
		if !ok {
			continue
		}
		public := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exponent}
		if public.N.BitLen() < 2048 {
			continue
		}
		if rsa.VerifyPKCS1v15(public, crypto.SHA256, digest[:], signature) == nil {
			verified = true
			break
		}
	}
	if !verified || decode(parts[1], &claims) != nil {
		return identityClaims{}, fail
	}
	var audiences []string
	var single string
	if json.Unmarshal(claims.Audience, &single) == nil {
		audiences = []string{single}
	} else {
		_ = json.Unmarshal(claims.Audience, &audiences)
	}
	matched := false
	for _, a := range audiences {
		matched = matched || a == clientID
	}
	now := time.Now().Unix()
	nonceMatches := nonce != "" && subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(nonce)) == 1
	if !matched || claims.Issuer != c.authURL() || claims.Subject == "" || !nonceMatches || claims.ExpiresAt <= now || claims.NotBefore > now+30 || len(audiences) > 1 && claims.AuthorizedParty != clientID || claims.AuthorizedParty != "" && claims.AuthorizedParty != clientID {
		return identityClaims{}, fail
	}
	return claims, nil
}

// rsaExponent decodes a JWK exponent, requiring an odd value of at least 3
// that fits in a positive 32-bit integer.
func rsaExponent(encoded string) (int, bool) {
	e, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(e) == 0 || len(e) > 4 {
		return 0, false
	}
	var exponent uint64
	for _, b := range e {
		exponent = exponent<<8 | uint64(b)
	}
	if exponent > math.MaxInt32 || exponent < 3 || exponent%2 != 1 {
		return 0, false
	}
	return int(exponent), true
}
