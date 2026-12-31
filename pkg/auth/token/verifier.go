package token

import (
	"crypto/sha256"
	"fmt"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/tink-crypto/tink-go/jwt"
)

const verifiedTokenCacheSize = 10_000

// cachingVerifier checks the signature of each token once and remembers the tokens that passed.
// Claims such as the expiry are validated on every call. Entries need no TTL, because the keyset
// is fixed for the lifetime of the verifier.
type cachingVerifier struct {
	verifier jwt.Verifier

	// verified is keyed by the hash of the whole token, including its signature.
	verified *lru.Cache[[sha256.Size]byte, *jwt.RawJWT]
}

func newCachingVerifier(verifier jwt.Verifier) (*cachingVerifier, error) {
	verified, err := lru.New[[sha256.Size]byte, *jwt.RawJWT](verifiedTokenCacheSize)

	if err != nil {
		return nil, fmt.Errorf("failed to create verified token cache: %w", err)
	}

	return &cachingVerifier{
		verifier: verifier,
		verified: verified,
	}, nil
}

func (c *cachingVerifier) VerifyAndDecode(token string, validator *jwt.Validator) (*jwt.RawJWT, error) {
	key := sha256.Sum256([]byte(token))

	if claims, ok := c.verified.Get(key); ok {
		if err := validator.Validate(claims); err != nil {
			return nil, err
		}

		return claims, nil
	}

	verifiedJwt, err := c.verifier.VerifyAndDecode(token, validator)

	if err != nil {
		return nil, err
	}

	claims, err := convertVerifiedToRaw(verifiedJwt)

	if err != nil {
		return nil, err
	}

	c.verified.Add(key, claims)

	return claims, nil
}

// convertVerifiedToRaw converts to the type that jwt.Validator accepts.
func convertVerifiedToRaw(verifiedJwt *jwt.VerifiedJWT) (*jwt.RawJWT, error) {
	var typeHeader *string

	if verifiedJwt.HasTypeHeader() {
		header, err := verifiedJwt.TypeHeader()

		if err != nil {
			return nil, fmt.Errorf("failed to read type header: %w", err)
		}

		typeHeader = &header
	}

	payload, err := verifiedJwt.JSONPayload()

	if err != nil {
		return nil, fmt.Errorf("failed to read payload: %w", err)
	}

	return jwt.NewRawJWTFromJSON(typeHeader, payload)
}
