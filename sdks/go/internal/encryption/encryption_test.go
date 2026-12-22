//go:build !e2e && !load && !rampup && !integration

package encryption

import (
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errNoWrappingKey = errors.New("no wrapping key")

type xorKeyProvider struct {
	wrappingKeysByID map[string]byte
	currentKeyID     string
}

func (p xorKeyProvider) GenerateDataKey(_ string) (DataKey, error) {
	plaintext := make([]byte, 32)
	for i := range plaintext {
		plaintext[i] = byte(i)
	}

	wrapped, err := p.xor(plaintext, p.currentKeyID)

	return DataKey{KeyID: p.currentKeyID, Plaintext: plaintext, Wrapped: wrapped}, err
}

func (p xorKeyProvider) UnwrapDataKey(keyID string, wrapped []byte) ([]byte, error) {
	return p.xor(wrapped, keyID)
}

func (p xorKeyProvider) xor(data []byte, keyID string) ([]byte, error) {
	wrappingKey, ok := p.wrappingKeysByID[keyID]
	if !ok {
		return nil, errNoWrappingKey
	}

	result := make([]byte, len(data))
	for i, b := range data {
		result[i] = b ^ wrappingKey
	}

	return result, nil
}

type perCustomerXorKeyProvider struct {
	xorKeyProvider
}

func (p perCustomerXorKeyProvider) GetKeyName(input map[string]any) (string, error) {
	customerID, ok := input["customer_id"].(string)
	if !ok {
		return "", errors.New("the input has no customer_id")
	}

	return customerID, nil
}

func (p perCustomerXorKeyProvider) GenerateDataKey(keyName string) (DataKey, error) {
	return xorKeyProvider{p.wrappingKeysByID, keyName}.GenerateDataKey(keyName)
}

// decodeJSON turns an encrypted payload object into the form a task or client receives it in.
func decodeJSON(t *testing.T, value any) any {
	t.Helper()

	serialized, err := json.Marshal(value)
	require.NoError(t, err)

	var decoded any
	require.NoError(t, json.Unmarshal(serialized, &decoded))

	return decoded
}

func TestPayloadEncryptedBeforeWrappingKeyRotationDecryptsAfterIt(t *testing.T) {
	wrappingKeysByID := map[string]byte{"old": 0x11, "new": 0x22}

	storedBeforeRotation, err := NewPayloadEncryptor(xorKeyProvider{wrappingKeysByID, "old"}).EncryptInput([]byte(`{"summary": "before"}`))
	require.NoError(t, err)

	encryptorAfterRotation := NewPayloadEncryptor(xorKeyProvider{wrappingKeysByID, "new"})
	storedAfterRotation, err := encryptorAfterRotation.EncryptInput([]byte(`{"summary": "after"}`))
	require.NoError(t, err)

	assert.Equal(t, "new", storedAfterRotation[EncryptedPayloadKey].Kid)

	decryptedBeforeRotation, err := DecryptPayloadIfEncrypted(decodeJSON(t, storedBeforeRotation), encryptorAfterRotation)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"summary": "before"}, decryptedBeforeRotation)

	decryptedAfterRotation, err := DecryptPayloadIfEncrypted(decodeJSON(t, storedAfterRotation), encryptorAfterRotation)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"summary": "after"}, decryptedAfterRotation)
}

func TestRevokingOneCustomersKeyStopsOnlyThatCustomerAtTheMaxAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wrappingKeysByID := map[string]byte{"revoked": 0x11, "active": 0x22}
		encryptor := NewPayloadEncryptor(perCustomerXorKeyProvider{xorKeyProvider{wrappingKeysByID: wrappingKeysByID}},
			WithDataKeyRefreshInterval(time.Hour),
			WithDataKeyMaxAge(2*time.Hour),
		)
		revokedInput := []byte(`{"customer_id": "revoked"}`)

		encrypted, err := encryptor.EncryptInput(revokedInput)
		require.NoError(t, err)

		stored := decodeJSON(t, encrypted)
		_, err = DecryptPayloadIfEncrypted(stored, encryptor)
		require.NoError(t, err)

		delete(wrappingKeysByID, "revoked")

		time.Sleep(90 * time.Minute)

		_, err = encryptor.EncryptInput(revokedInput)
		require.NoError(t, err)

		decrypted, err := DecryptPayloadIfEncrypted(stored, encryptor)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"customer_id": "revoked"}, decrypted)

		time.Sleep(30 * time.Minute)

		_, err = encryptor.EncryptInput(revokedInput)
		require.ErrorIs(t, err, errNoWrappingKey)

		_, err = DecryptPayloadIfEncrypted(stored, encryptor)
		require.ErrorIs(t, err, errNoWrappingKey)

		encryptedForActiveCustomer, err := encryptor.EncryptInput([]byte(`{"customer_id": "active"}`))
		require.NoError(t, err)
		assert.Equal(t, "active", encryptedForActiveCustomer[EncryptedPayloadKey].Kid)
	})
}

func TestPayloadEncryptedByPythonSDKDecrypts(t *testing.T) {
	encryptedByPythonSDK := `{"__hatchet_encrypted_payload": {"v": 1, "alg": "AES-256-GCM", "kid": "old", "wrapped_dek": "ERATEhUUFxYZGBsaHRwfHgEAAwIFBAcGCQgLCg0MDw4=", "nonce": "0dLOV2Z3AwIdraAG", "ct": "tzLXtkfucJbhOYVroERhuwzgwXvRoCo/oQ+i1Cm9wTs9Gsd2pg=="}}`

	var payload any
	require.NoError(t, json.Unmarshal([]byte(encryptedByPythonSDK), &payload))

	decrypted, err := DecryptPayloadIfEncrypted(payload, NewPayloadEncryptor(xorKeyProvider{map[string]byte{"old": 0x11}, "old"}))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"summary": "before"}, decrypted)
}

func TestDecodeErrorOfEncryptedPayloadReportsNoPayloadData(t *testing.T) {
	type summary struct {
		Summary      string         `json:"summary"`
		Count        int            `json:"count"`
		CountsByName map[string]int `json:"counts_by_name"`
	}

	payloadEncryptor := NewPayloadEncryptor(xorKeyProvider{map[string]byte{"old": 0x11}, "old"})
	encrypted, err := payloadEncryptor.EncryptInput([]byte(`{"summary": "ANNA KARENINA", "count": 31415.9, "counts_by_name": {"ANNA KARENINA": "many"}}`))
	require.NoError(t, err)

	var decoded summary
	err = DecodePayloadInto(decodeJSON(t, encrypted), &decoded, payloadEncryptor, true)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "*json.UnmarshalTypeError")
	assert.NotContains(t, err.Error(), "31415.9")
	assert.NotContains(t, err.Error(), "ANNA KARENINA")
}
