// Package shardpair defines the signed transcript shared by OSS and the control plane.
package shardpair

import (
	"crypto/sha256"
	"encoding/base64"
	"strings"

	"github.com/google/uuid"
)

// Audience separates verified Cloud dashboard sessions for one installation
// from fleet tokens and tokens issued to other private installations.
func Audience(issuer string, shard uuid.UUID) string {
	return issuer + "/shards/" + shard.String()
}

// Message binds a short-lived challenge to one import and stream verifier.
// The snapshot is the JSON encoding of the ordered identity snapshot, not
// the raw HTTP envelope. All variable-width components use unpadded base64url.
func Message(org, shard, attempt uuid.UUID, challenge, digest string, snapshot []byte) []byte {
	sum := sha256.Sum256(snapshot)
	return []byte(strings.Join([]string{
		"hatchet:shard-enrollment:v1", org.String(), shard.String(), attempt.String(),
		challenge, digest, base64.RawURLEncoding.EncodeToString(sum[:]),
	}, "\n"))
}
