//go:build !e2e && !load && !rampup && !integration

package token

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tink-crypto/tink-go/jwt"
	"github.com/tink-crypto/tink-go/keyset"
	tinkpb "github.com/tink-crypto/tink-go/proto/tink_go_proto"
)

type countingVerifier struct {
	jwt.Verifier
	calls atomic.Int64
}

func (c *countingVerifier) VerifyAndDecode(token string, validator *jwt.Validator) (*jwt.VerifiedJWT, error) {
	c.calls.Add(1)
	return c.Verifier.VerifyAndDecode(token, validator)
}

func newTestVerifier(tb testing.TB, template *tinkpb.KeyTemplate) (*cachingVerifier, *countingVerifier, jwt.Signer) {
	tb.Helper()

	private, err := keyset.NewHandle(template)
	require.NoError(tb, err)

	public, err := private.Public()
	require.NoError(tb, err)

	signer, err := jwt.NewSigner(private)
	require.NoError(tb, err)

	verifier, err := jwt.NewVerifier(public)
	require.NoError(tb, err)

	counting := &countingVerifier{Verifier: verifier}

	caching, err := newCachingVerifier(counting)
	require.NoError(tb, err)

	return caching, counting, signer
}

func signTestToken(tb testing.TB, signer jwt.Signer, issuedAt, expiresAt time.Time) string {
	tb.Helper()

	issuer, audience, subject := "issuer", "audience", "subject"

	raw, err := jwt.NewRawJWT(&jwt.RawJWTOptions{
		Issuer:       &issuer,
		Audience:     &audience,
		Subject:      &subject,
		IssuedAt:     &issuedAt,
		ExpiresAt:    &expiresAt,
		CustomClaims: map[string]interface{}{"token_id": "id"},
	})
	require.NoError(tb, err)

	token, err := signer.SignAndEncode(raw)
	require.NoError(tb, err)

	return token
}

func testValidator(tb testing.TB, issuer, audience string, now time.Time) *jwt.Validator {
	tb.Helper()

	validator, err := jwt.NewValidator(&jwt.ValidatorOpts{
		ExpectedIssuer:        &issuer,
		ExpectedAudience:      &audience,
		FixedNow:              now,
		ExpectIssuedInThePast: true,
	})
	require.NoError(tb, err)

	return validator
}

func TestCachingVerifierChecksSignatureOnce(t *testing.T) {
	verifier, counting, signer := newTestVerifier(t, jwt.ES256Template())
	now := time.Now()
	token := signTestToken(t, signer, now, now.Add(time.Hour))

	first, err := verifier.VerifyAndDecode(token, testValidator(t, "issuer", "audience", now))
	require.NoError(t, err)

	second, err := verifier.VerifyAndDecode(token, testValidator(t, "issuer", "audience", now))
	require.NoError(t, err)

	require.EqualValues(t, 1, counting.calls.Load())

	for _, claims := range []*jwt.RawJWT{first, second} {
		subject, err := claims.Subject()
		require.NoError(t, err)
		require.Equal(t, "subject", subject)

		tokenID, err := claims.StringClaim("token_id")
		require.NoError(t, err)
		require.Equal(t, "id", tokenID)
	}
}

func TestCachingVerifierValidatesClaimsOnEveryCall(t *testing.T) {
	verifier, counting, signer := newTestVerifier(t, jwt.ES256Template())
	issuedAt := time.Now().Truncate(time.Second)
	expiresAt := issuedAt.Add(time.Hour)
	token := signTestToken(t, signer, issuedAt, expiresAt)

	_, err := verifier.VerifyAndDecode(token, testValidator(t, "issuer", "audience", issuedAt))
	require.NoError(t, err)

	_, err = verifier.VerifyAndDecode(token, testValidator(t, "issuer", "audience", expiresAt.Add(-time.Second)))
	require.NoError(t, err)

	for name, validator := range map[string]*jwt.Validator{
		"expired":        testValidator(t, "issuer", "audience", expiresAt),
		"not yet issued": testValidator(t, "issuer", "audience", issuedAt.Add(-time.Second)),
		"wrong issuer":   testValidator(t, "other", "audience", issuedAt),
		"wrong audience": testValidator(t, "issuer", "other", issuedAt),
	} {
		_, err := verifier.VerifyAndDecode(token, validator)
		require.Error(t, err, name)
	}

	require.EqualValues(t, 1, counting.calls.Load())
}

func TestCachingVerifierRejectsAlteredTokens(t *testing.T) {
	verifier, counting, signer := newTestVerifier(t, jwt.ES256Template())
	_, _, otherSigner := newTestVerifier(t, jwt.ES256Template())
	now := time.Now()
	validator := testValidator(t, "issuer", "audience", now)

	token := signTestToken(t, signer, now, now.Add(time.Hour))
	_, err := verifier.VerifyAndDecode(token, validator)
	require.NoError(t, err)

	parts := strings.Split(token, ".")
	otherParts := strings.Split(signTestToken(t, signer, now, now.Add(2*time.Hour)), ".")

	altered := map[string]string{
		"payload swapped":   strings.Join([]string{parts[0], otherParts[1], parts[2]}, "."),
		"signature swapped": strings.Join([]string{parts[0], parts[1], otherParts[2]}, "."),
		"other key":         signTestToken(t, otherSigner, now, now.Add(time.Hour)),
	}

	for name, token := range altered {
		for range 2 {
			_, err := verifier.VerifyAndDecode(token, validator)
			require.Error(t, err, name)
		}
	}

	require.EqualValues(t, 1+2*len(altered), counting.calls.Load())
	require.Equal(t, 1, verifier.verified.Len())
}

func TestCachingVerifierConcurrentUse(t *testing.T) {
	verifier, _, signer := newTestVerifier(t, jwt.ES256Template())
	now := time.Now()
	token := signTestToken(t, signer, now, now.Add(time.Hour))

	var wg sync.WaitGroup
	errs := make(chan error, 32)

	for range cap(errs) {
		validator := testValidator(t, "issuer", "audience", now)

		wg.Go(func() {
			claims, err := verifier.VerifyAndDecode(token, validator)

			if err == nil {
				_, err = claims.StringClaim("token_id")
			}

			errs <- err
		})
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
}

func BenchmarkVerifyToken(b *testing.B) {
	for _, tc := range []struct {
		template *tinkpb.KeyTemplate
		name     string
	}{
		{name: "ES256", template: jwt.ES256Template()},
		{name: "ES384", template: jwt.ES384Template()},
	} {
		verifier, counting, signer := newTestVerifier(b, tc.template)
		now := time.Now()
		token := signTestToken(b, signer, now, now.Add(time.Hour))
		validator := testValidator(b, "issuer", "audience", now)

		b.Run(tc.name+"/uncached", func(b *testing.B) {
			for b.Loop() {
				_, err := counting.VerifyAndDecode(token, validator)
				require.NoError(b, err)
			}
		})

		b.Run(tc.name+"/cached", func(b *testing.B) {
			for b.Loop() {
				_, err := verifier.VerifyAndDecode(token, validator)
				require.NoError(b, err)
			}
		})
	}
}
