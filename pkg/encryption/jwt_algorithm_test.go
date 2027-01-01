//go:build !e2e && !load && !rampup && !integration

package encryption

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tink-crypto/tink-go/aead"
	"github.com/tink-crypto/tink-go/jwt"
	"github.com/tink-crypto/tink-go/keyset"
)

func signAndVerify(t *testing.T, svc EncryptionService) (header string) {
	t.Helper()

	signer, err := jwt.NewSigner(svc.GetPrivateJWTHandle())
	require.NoError(t, err)

	expiresAt := time.Now().Add(time.Minute)
	raw, err := jwt.NewRawJWT(&jwt.RawJWTOptions{ExpiresAt: &expiresAt})
	require.NoError(t, err)

	token, err := signer.SignAndEncode(raw)
	require.NoError(t, err)

	verifier, err := jwt.NewVerifier(svc.GetPublicJWTHandle())
	require.NoError(t, err)

	validator, err := jwt.NewValidator(&jwt.ValidatorOpts{})
	require.NoError(t, err)

	_, err = verifier.VerifyAndDecode(token, validator)
	require.NoError(t, err)

	decoded, err := base64.RawURLEncoding.DecodeString(strings.Split(token, ".")[0])
	require.NoError(t, err)

	return string(decoded)
}

func TestGeneratedJWTKeysetsUseES384(t *testing.T) {
	master, private, public, _, err := GenerateLocalKeys()
	require.NoError(t, err)

	svc, err := NewLocalEncryption(master, private, public)
	require.NoError(t, err)

	require.Contains(t, signAndVerify(t, svc), `"alg":"ES384"`)
}

func TestES256JWTKeysetsStillSignAndVerify(t *testing.T) {
	master, masterHandle, err := generateLocalMasterKey()
	require.NoError(t, err)

	masterKey, err := aead.New(masterHandle)
	require.NoError(t, err)

	privateHandle, err := keyset.NewHandle(jwt.ES256Template())
	require.NoError(t, err)

	publicHandle, err := privateHandle.Public()
	require.NoError(t, err)

	private, err := bytesFromHandle(privateHandle, masterKey)
	require.NoError(t, err)

	public, err := bytesFromHandle(publicHandle, masterKey)
	require.NoError(t, err)

	svc, err := NewLocalEncryption(master, private, public)
	require.NoError(t, err)

	require.Contains(t, signAndVerify(t, svc), `"alg":"ES256"`)
}
