//go:build !e2e && !load && !rampup && !integration

package encryption

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tink-crypto/tink-go/jwt"
	"github.com/tink-crypto/tink-go/keyset"
	"github.com/tink-crypto/tink-go/testing/fakekms"
)

func newTestKeyset(t *testing.T, algorithm JWTAlgorithm) (private *keyset.Handle, public []byte) {
	t.Helper()

	client, err := fakekms.NewClient(fakeKeyURI)
	require.NoError(t, err)

	template, err := algorithm.template()
	require.NoError(t, err)

	encryptedPrivate, encryptedPublic, public, err := generateJWTKeysetsWithClient(fakeKeyURI, client, template)
	require.NoError(t, err)

	svc, err := newWithClient(client, fakeKeyURI, encryptedPrivate, encryptedPublic)
	require.NoError(t, err)

	return svc.GetPrivateJWTHandle(), public
}

func verifyWithKeyset(t *testing.T, private *keyset.Handle, public []byte) error {
	t.Helper()

	signer, err := jwt.NewSigner(private)
	require.NoError(t, err)

	expiresAt := time.Now().Add(time.Minute)
	raw, err := jwt.NewRawJWT(&jwt.RawJWTOptions{ExpiresAt: &expiresAt})
	require.NoError(t, err)

	token, err := signer.SignAndEncode(raw)
	require.NoError(t, err)

	handle, err := InsecureHandleFromBytes(public)
	require.NoError(t, err)

	verifier, err := jwt.NewVerifier(handle)
	require.NoError(t, err)

	validator, err := jwt.NewValidator(&jwt.ValidatorOpts{FixedNow: time.Now()})
	require.NoError(t, err)

	_, err = verifier.VerifyAndDecode(token, validator)

	return err
}

func TestMergePublicJWTKeysetsAcceptsEverySigner(t *testing.T) {
	es256Private, es256Public := newTestKeyset(t, JWTAlgorithmES256)
	es384Private, es384Public := newTestKeyset(t, JWTAlgorithmES384)

	merged, err := MergePublicJWTKeysets(es256Public, append(es384Public, '\n'))
	require.NoError(t, err)

	require.NoError(t, verifyWithKeyset(t, es256Private, merged))
	require.NoError(t, verifyWithKeyset(t, es384Private, merged))

	require.NoError(t, verifyWithKeyset(t, es384Private, es384Public))
	require.Error(t, verifyWithKeyset(t, es256Private, es384Public))
}

func TestMergePublicJWTKeysetsRejectsUnsafeInput(t *testing.T) {
	private, public := newTestKeyset(t, JWTAlgorithmES384)
	_, otherPublic := newTestKeyset(t, JWTAlgorithmES256)

	privateBytes, err := insecureBytesFromHandle(private)
	require.NoError(t, err)

	for name, keysets := range map[string][][]byte{
		"single keyset": {public},
		"private key":   {otherPublic, privateBytes},
		"duplicate key": {public, public},
		"malformed":     {public, []byte("not a keyset")},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := MergePublicJWTKeysets(keysets...)
			require.Error(t, err)
		})
	}
}

func TestJWTAlgorithmRejectsUnknown(t *testing.T) {
	_, _, _, err := GenerateJWTKeysetsFromCloudKMSWithAlgorithm(fakeKeyURI, fakeCredentialsJSON, "HS256")
	require.ErrorContains(t, err, "unsupported JWT algorithm")
}
