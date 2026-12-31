package encryption

import (
	"bytes"
	"fmt"

	"github.com/tink-crypto/tink-go/insecurecleartextkeyset"
	"github.com/tink-crypto/tink-go/jwt"
	"github.com/tink-crypto/tink-go/keyset"
	tinkpb "github.com/tink-crypto/tink-go/proto/tink_go_proto"
	"google.golang.org/protobuf/proto"
)

// JWTAlgorithm is a signing algorithm for a generated JWT keyset.
type JWTAlgorithm string

const (
	JWTAlgorithmES256 JWTAlgorithm = "ES256"
	JWTAlgorithmES384 JWTAlgorithm = "ES384"
)

func (a JWTAlgorithm) template() (*tinkpb.KeyTemplate, error) {
	switch a {
	case JWTAlgorithmES256:
		return jwt.ES256Template(), nil
	case JWTAlgorithmES384:
		return jwt.ES384Template(), nil
	default:
		return nil, fmt.Errorf("unsupported JWT algorithm %q: must be ES256 or ES384", string(a))
	}
}

// MergePublicJWTKeysets combines unencrypted public JWT keysets into one, so a verifier can accept
// tokens from several signing keys while the signer moves between them. Input and output are in the
// format read by InsecureHandleFromBytes. Keysets holding anything but public keys are rejected,
// because the result is distributed unencrypted.
func MergePublicJWTKeysets(keysets ...[]byte) ([]byte, error) {
	if len(keysets) < 2 {
		return nil, fmt.Errorf("at least two public keysets are required")
	}

	merged := &tinkpb.Keyset{}
	seen := make(map[uint32]struct{})

	for i, raw := range keysets {
		handle, err := InsecureHandleFromBytes(bytes.TrimSpace(raw))

		if err != nil {
			return nil, fmt.Errorf("could not read keyset %d: %w", i+1, err)
		}

		material := insecurecleartextkeyset.KeysetMaterial(handle)

		if i == 0 {
			merged.PrimaryKeyId = material.GetPrimaryKeyId()
		}

		for _, key := range material.GetKey() {
			if key.GetKeyData().GetKeyMaterialType() != tinkpb.KeyData_ASYMMETRIC_PUBLIC {
				return nil, fmt.Errorf("keyset %d contains a key that is not public", i+1)
			}

			if _, ok := seen[key.GetKeyId()]; ok {
				return nil, fmt.Errorf("keyset %d repeats key ID %d", i+1, key.GetKeyId())
			}

			seen[key.GetKeyId()] = struct{}{}
			merged.Key = append(merged.Key, key)
		}
	}

	serialized, err := proto.Marshal(merged)

	if err != nil {
		return nil, fmt.Errorf("could not serialize merged keyset: %w", err)
	}

	handle, err := insecurecleartextkeyset.Read(keyset.NewBinaryReader(bytes.NewReader(serialized)))

	if err != nil {
		return nil, fmt.Errorf("could not build merged keyset: %w", err)
	}

	if _, err := jwt.NewVerifier(handle); err != nil {
		return nil, fmt.Errorf("merged keyset cannot verify JWTs: %w", err)
	}

	return insecureBytesFromHandle(handle)
}
