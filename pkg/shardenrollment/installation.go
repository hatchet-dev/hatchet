// Package shardenrollment pairs a self-hosted installation with Hatchet Cloud.
package shardenrollment

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"

	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

const seedLabel = "shard_installation_seed"

// Installation is the public reference shown to an OSS tenant owner.
type Installation struct {
	PublicKey, Fingerprint, Status string
}

// ExchangeConfig is the dashboard origin and verifier persisted with a successful bind.
type ExchangeConfig struct {
	FrontendURL  string `json:"frontendUrl"`
	PublicKeyset string `json:"publicKeyset"`
	Issuer       string `json:"issuer"`
	Audience     string `json:"audience"`
}

// ManagedConfig returns nil until the local handoff has committed.
func ManagedConfig(ctx context.Context, repo repository.SyncRepository) (*ExchangeConfig, error) {
	row, err := sqlcv1.New().GetCloudInstallation(ctx, repo.Pool())
	if err != nil || row.State != "bound" {
		return nil, err
	}
	frontend := row.CloudFrontendUrl.String
	// An older API can still complete a bind after the migration ran.
	if !row.CloudFrontendUrl.Valid && row.ExchangeIssuer.String == cloudOrigin {
		frontend = cloudOrigin
	}
	return &ExchangeConfig{
		FrontendURL:  frontend,
		PublicKeyset: row.ExchangePublicKeyset.String,
		Issuer:       row.ExchangeIssuer.String,
		Audience:     row.ExchangeAudience.String,
	}, nil
}

// Info initializes the key only on the owner setup path. Concurrent requests
// read back the same winning key; a missing or unreadable key is never rotated.
func Info(ctx context.Context, repo repository.SyncRepository, enc encryption.EncryptionService) (Installation, error) {
	var info Installation
	if enc == nil {
		return info, errors.New("installation encryption is required")
	}
	q, db := sqlcv1.New(), repo.Pool()
	row, err := q.GetCloudInstallation(ctx, db)
	if err != nil {
		return info, err
	}
	if !row.InstallationSeedEnc.Valid && row.State == "standalone" {
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			return info, err
		}
		ciphertext, err := enc.EncryptString(base64.RawURLEncoding.EncodeToString(key.Seed()), seedLabel)
		if err != nil {
			return info, err
		}
		if err := q.InitializeCloudInstallation(ctx, db, ciphertext); err != nil {
			return info, err
		}
		row, err = q.GetCloudInstallation(ctx, db)
		if err != nil {
			return info, err
		}
	}
	key, err := installationKey(row, enc)
	if err != nil {
		return info, err
	}
	pub := key.Public().(ed25519.PublicKey)
	sum := sha256.Sum256(pub)
	return Installation{
		PublicKey:   base64.RawURLEncoding.EncodeToString(pub),
		Fingerprint: hex.EncodeToString(sum[:8]),
		Status:      row.State,
	}, nil
}

func installationKey(row *sqlcv1.GetCloudInstallationRow, enc encryption.EncryptionService) (ed25519.PrivateKey, error) {
	if enc == nil || !row.InstallationSeedEnc.Valid {
		return nil, errors.New("open Cloud setup on this installation before enrolling")
	}
	raw, err := enc.DecryptString(row.InstallationSeedEnc.String, seedLabel)
	if err != nil {
		return nil, err
	}
	seed, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("invalid installation seed")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}
