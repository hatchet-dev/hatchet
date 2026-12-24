package encryption

import (
	"crypto/fips140"
	"crypto/hmac"
	"crypto/md5"  // #nosec G501 -- only used as an HMAC primitive to support third-party webhook providers that mandate HMAC-MD5; HMAC remains sound even with MD5
	"crypto/sha1" // #nosec G505 -- only used as an HMAC primitive to support third-party webhook providers that mandate HMAC-SHA1; HMAC remains sound even with SHA1
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"

	"github.com/hatchet-dev/hatchet/pkg/enums"
)

// ErrHMACKeyTooShort is returned in FIPS mode for HMAC keys under 112 bits.
var ErrHMACKeyTooShort = errors.New("HMAC keys shorter than 112 bits are not permitted in FIPS mode")

// CheckHMACKey reports whether key may be used with HMAC under the current FIPS mode.
func CheckHMACKey(key []byte) error {
	// SP 800-131A: HMAC keys must be at least 112 bits in approved mode (Go panics below this in fips140=only).
	if fips140.Enabled() && len(key) < 112/8 {
		return ErrHMACKeyTooShort
	}

	return nil
}

// NewHMAC is hmac.New with the FIPS key-length check applied first, so a short key is an error instead of a panic.
func NewHMAC(h func() hash.Hash, key []byte) (hash.Hash, error) {
	if err := CheckHMACKey(key); err != nil {
		return nil, err
	}

	return hmac.New(h, key), nil
}

func CheckHMACAlgorithm(algorithm enums.V1IncomingWebhookHmacAlgorithm) error {
	switch algorithm {
	case enums.V1IncomingWebhookHmacAlgorithmMD5, enums.V1IncomingWebhookHmacAlgorithmSHA1:
		if fips140.Enabled() {
			return fmt.Errorf("HMAC algorithm %s is not permitted in FIPS mode; use SHA256 or SHA512", algorithm)
		}
	case enums.V1IncomingWebhookHmacAlgorithmSHA256, enums.V1IncomingWebhookHmacAlgorithmSHA512:
	}

	return nil
}

func ComputeHMACSignature(payload []byte, secret []byte, algorithm enums.V1IncomingWebhookHmacAlgorithm, encoding enums.V1IncomingWebhookHmacEncoding) (string, error) {
	if err := CheckHMACAlgorithm(algorithm); err != nil {
		return "", err
	}

	var hashFunc func() hash.Hash
	switch algorithm {
	case enums.V1IncomingWebhookHmacAlgorithmSHA1:
		hashFunc = sha1.New
	case enums.V1IncomingWebhookHmacAlgorithmSHA256:
		hashFunc = sha256.New
	case enums.V1IncomingWebhookHmacAlgorithmSHA512:
		hashFunc = sha512.New
	case enums.V1IncomingWebhookHmacAlgorithmMD5:
		hashFunc = md5.New
	default:
		return "", fmt.Errorf("unsupported HMAC algorithm: %s", algorithm)
	}

	h, err := NewHMAC(hashFunc, secret)

	if err != nil {
		return "", err
	}

	h.Write(payload)
	signature := h.Sum(nil)

	switch encoding {
	case enums.V1IncomingWebhookHmacEncodingHEX:
		return hex.EncodeToString(signature), nil
	case enums.V1IncomingWebhookHmacEncodingBASE64:
		return base64.StdEncoding.EncodeToString(signature), nil
	case enums.V1IncomingWebhookHmacEncodingBASE64URL:
		return base64.URLEncoding.EncodeToString(signature), nil
	default:
		return "", fmt.Errorf("unsupported HMAC encoding: %s", encoding)
	}
}
