package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tink-crypto/tink-go/jwt"
	"github.com/tink-crypto/tink-go/keyset"

	"github.com/hatchet-dev/hatchet/pkg/shardenrollment"
)

func TestManagedExchangeSwitchesOnlyAfterBinding(t *testing.T) {
	private, err := keyset.NewHandle(jwt.ES256Template())
	require.NoError(t, err)
	public, err := private.Public()
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, public.WriteWithNoSecrets(keyset.NewJSONWriter(&buf)))
	bound := &shardenrollment.ExchangeConfig{
		FrontendURL:  "https://dashboard.example",
		PublicKeyset: base64.RawStdEncoding.EncodeToString(buf.Bytes()),
		Issuer:       "https://cloud.hatchet.run",
		Audience:     uuid.NewString(),
	}

	var dbConfig *shardenrollment.ExchangeConfig
	var dbErr error
	load := func(context.Context) (*shardenrollment.ExchangeConfig, error) { return dbConfig, dbErr }
	resolve := managedExchange(load)
	ctx := t.Context()

	client, err := resolve(ctx)
	require.NoError(t, err)
	require.Nil(t, client)

	dbErr = errors.New("unavailable")
	_, err = resolve(ctx)
	require.ErrorIs(t, err, dbErr)
	dbErr = nil
	dbConfig = &shardenrollment.ExchangeConfig{PublicKeyset: "invalid"}
	_, err = resolve(ctx)
	require.Error(t, err)

	dbConfig = bound
	client, err = resolve(ctx)
	require.NoError(t, err)
	require.NotNil(t, client)
	restarted, err := managedExchange(load)(ctx)
	require.NoError(t, err)
	require.NotNil(t, restarted)
	require.Equal(t, bound.FrontendURL, restarted.FrontendURL)

	dbErr = errors.New("no further lookup expected")
	cached, err := resolve(ctx)
	require.NoError(t, err)
	require.Same(t, client, cached)

	tenant, user := uuid.New(), uuid.New()
	signer, err := jwt.NewSigner(private)
	require.NoError(t, err)
	sign := func(audience string, verified bool) string {
		token, err := jwt.NewRawJWT(&jwt.RawJWTOptions{
			Issuer:       &bound.Issuer,
			Audience:     &audience,
			Subject:      new(user.String()),
			IssuedAt:     new(time.Now().Add(-time.Minute)),
			ExpiresAt:    new(time.Now().Add(time.Minute)),
			CustomClaims: map[string]any{"tenant_id": tenant.String(), "email_verified": verified},
		})
		require.NoError(t, err)
		signed, err := signer.SignAndEncode(token)
		require.NoError(t, err)
		return signed
	}
	gotTenant, gotUser, err := cached.ValidateExchangeToken(ctx, sign(bound.Audience, true))
	require.NoError(t, err)
	require.Equal(t, tenant, *gotTenant)
	require.Equal(t, user, *gotUser)
	_, _, err = restarted.ValidateExchangeToken(ctx, sign(uuid.NewString(), true))
	require.Error(t, err)
	_, _, err = restarted.ValidateExchangeToken(ctx, sign(bound.Audience, false))
	require.Error(t, err)

	t.Run("overlapping standalone lookup cannot undo binding", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		staleCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		resolve := managedExchange(func(ctx context.Context) (*shardenrollment.ExchangeConfig, error) {
			if ctx == staleCtx {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil, nil
			}
			return bound, nil
		})
		managed := make(chan bool, 1)
		go func() {
			client, err := resolve(staleCtx)
			managed <- err == nil && client != nil
		}()
		<-started
		_, err := resolve(t.Context())
		require.NoError(t, err)
		close(release)
		require.True(t, <-managed)
	})
}
