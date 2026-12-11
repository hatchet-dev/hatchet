//go:build !e2e && !load && !rampup && !integration

package encryption

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type xorKeyProvider struct {
	wrappingKeysByID map[string]byte
	currentKeyID     string
}

func (p xorKeyProvider) GenerateDataKey() (DataKey, error) {
	plaintext := make([]byte, 32)
	for i := range plaintext {
		plaintext[i] = byte(i)
	}

	return DataKey{KeyID: p.currentKeyID, Plaintext: plaintext, Wrapped: p.xor(plaintext, p.currentKeyID)}, nil
}

func (p xorKeyProvider) UnwrapDataKey(keyID string, wrapped []byte) ([]byte, error) {
	return p.xor(wrapped, keyID), nil
}

func (p xorKeyProvider) xor(data []byte, keyID string) []byte {
	result := make([]byte, len(data))
	for i, b := range data {
		result[i] = b ^ p.wrappingKeysByID[keyID]
	}

	return result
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

	storedBeforeRotation, err := NewPayloadEncryptor(xorKeyProvider{wrappingKeysByID, "old"}).Encrypt([]byte(`{"summary": "before"}`))
	require.NoError(t, err)

	encryptorAfterRotation := NewPayloadEncryptor(xorKeyProvider{wrappingKeysByID, "new"})
	storedAfterRotation, err := encryptorAfterRotation.Encrypt([]byte(`{"summary": "after"}`))
	require.NoError(t, err)

	assert.Equal(t, "new", storedAfterRotation[EncryptedPayloadKey].Kid)

	decryptedBeforeRotation, err := DecryptPayloadIfEncrypted(decodeJSON(t, storedBeforeRotation), encryptorAfterRotation)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"summary": "before"}, decryptedBeforeRotation)

	decryptedAfterRotation, err := DecryptPayloadIfEncrypted(decodeJSON(t, storedAfterRotation), encryptorAfterRotation)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"summary": "after"}, decryptedAfterRotation)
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
	encrypted, err := payloadEncryptor.Encrypt([]byte(`{"summary": "ANNA KARENINA", "count": 31415.9, "counts_by_name": {"ANNA KARENINA": "many"}}`))
	require.NoError(t, err)

	var decoded summary
	err = DecodePayloadInto(decodeJSON(t, encrypted), &decoded, payloadEncryptor, true)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "*json.UnmarshalTypeError")
	assert.NotContains(t, err.Error(), "31415.9")
	assert.NotContains(t, err.Error(), "ANNA KARENINA")
}
