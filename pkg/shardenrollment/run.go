package shardenrollment

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/shardmanaged"
)

const pendingLabel = "shard_enrollment_pending"

// Bind resumes an interrupted pairing and reports whether the managed stream
// should start. Standalone installations without a token never contact Cloud.
func Bind(ctx context.Context, repo repository.SyncRepository, enc encryption.EncryptionService, logger *zerolog.Logger) bool {
	token := strings.TrimSpace(os.Getenv("HATCHET_CLOUD_ENROLLMENT_TOKEN"))
	backoff := time.Second
	for ctx.Err() == nil {
		bound, err := bootstrap(ctx, repo, enc, token, nil)
		if err == nil {
			return bound
		}
		if errors.Is(err, errRejected) || errors.Is(err, errConflict) || errors.Is(err, shardmanaged.ErrSnapshotTooLarge) {
			logger.Error().Msg(err.Error())
			return false
		}
		if ctx.Err() != nil {
			return false
		}
		if !errors.Is(err, errBusy) {
			// Transport and database errors may include request or query data.
			logger.Warn().Msg(enrollmentFailure(err) + " Retrying the same setup automatically.")
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(backoff):
		}
		backoff = min(30*time.Second, 2*backoff)
	}
	return false
}

func enrollmentFailure(err error) string {
	switch {
	case errors.Is(err, shardmanaged.ErrIncompleteOwnerAccess):
		return "Owner access is incomplete. Check the organization owners and their tenant grants."
	case errors.Is(err, repository.ErrShardIdentityEmailTaken):
		return "An organization owner’s email matches a deleted account or multiple local accounts. Resolve the conflict before continuing."
	case errors.Is(err, repository.ErrShardIdentityMemberRetarget):
		return "An owner membership ID belongs to a different Cloud user or tenant."
	case errors.Is(err, errUncertain):
		return "The control plane did not confirm enrollment. Check outbound HTTPS and keep the existing setup token."
	default:
		return "Could not save enrollment locally. Check the installation database and encryption keys."
	}
}

var errBusy = errors.New("another replica is enrolling")

const enrollmentLockKey = `hashtextextended('hatchet:cloud-enrollment', 0)`

func bootstrap(ctx context.Context, repo repository.SyncRepository, enc encryption.EncryptionService, token string, transport http.RoundTripper) (bool, error) {
	q := sqlcv1.New()
	row, err := q.GetCloudInstallation(ctx, repo.Pool())
	if err != nil {
		return false, err
	}
	if row.State == "bound" || (row.State == "standalone" && token == "") {
		return row.State == "bound", nil
	}

	// The advisory lock spans the durable write fence and the separate final
	// transaction. Closing the dedicated session releases it even on failure.
	conn, err := repo.Pool().Acquire(ctx)
	if err != nil {
		return false, err
	}
	session := conn.Hijack()
	var leader bool
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		// Close doesn't wait for PostgreSQL to release session locks. Wait for
		// the unlock before returning so an immediate retry can acquire it.
		if leader {
			_, _ = session.Exec(closeCtx, `SELECT pg_advisory_unlock(`+enrollmentLockKey+`)`)
		}
		_ = session.Close(closeCtx)
	}()
	if err := session.QueryRow(ctx, `SELECT pg_try_advisory_lock(`+enrollmentLockKey+`)`).Scan(&leader); err != nil {
		return false, err
	}
	if !leader {
		return false, errBusy
	}
	row, err = q.GetCloudInstallation(ctx, session)
	if err != nil {
		return false, err
	}
	if row.State == "bound" {
		return true, nil
	}
	key, err := installationKey(row, enc)
	if err != nil {
		return false, errInvalidSetup
	}
	fence := row.EnrollmentProof.String
	recovering := row.State == "importing"
	requested := token
	if recovering {
		// Always resolve the old attempt first, even if the operator has
		// removed or replaced the environment variable in the meantime.
		token, err = enc.DecryptString(fence, pendingLabel)
		if err != nil {
			return false, err
		}
	}
	if !strings.HasPrefix(token, "hse_") || len(token) != 47 {
		return false, errInvalidSetup
	}
	a := newAttempt(transport, key, token)
	c, err := a.preflight(ctx)
	if err != nil {
		if recovering && errors.Is(err, errRejected) {
			if !errors.Is(err, errInactive) {
				return false, errUncertain
			}
			if err := repo.UnlockShardIdentity(ctx, session, fence); err != nil {
				return false, err
			}
			if requested != "" && requested != token {
				return false, errBusy
			}
		}
		return false, err
	}
	if !recovering {
		fence, err = enc.EncryptString(token, pendingLabel)
		if err != nil {
			return false, err
		}
		if err := repo.LockShardIdentity(ctx, session, fence); err != nil {
			return false, err
		}
	}
	snapshot, err := shardmanaged.Snapshot(ctx, repo)
	if err != nil {
		// A fresh challenge invalidates older submissions. Only release a
		// recovered fence if Cloud also confirmed no earlier import committed.
		if recovering {
			if !errors.Is(err, shardmanaged.ErrSnapshotTooLarge) {
				return false, err
			}
			if !c.unconsumed {
				return false, errUncertain
			}
		}
		if unlockErr := repo.UnlockShardIdentity(ctx, session, fence); unlockErr != nil {
			return false, unlockErr
		}
		return false, err
	}
	result, err := a.submit(ctx, c, snapshot)
	if err != nil {
		// A rejected retry (for example, a stale challenge) says nothing
		// about the first request. Only a definitive abort or an inactive
		// approval on the next preflight can safely reopen local writes.
		if recovering && errors.Is(err, errRejected) {
			return false, errUncertain
		}
		if errors.Is(err, errConflict) || errors.Is(err, errRejected) {
			if unlockErr := repo.UnlockShardIdentity(ctx, session, fence); unlockErr != nil {
				return false, unlockErr
			}
		}
		return false, err
	}
	err = pgx.BeginFunc(ctx, session, func(tx pgx.Tx) error {
		n, err := q.BindCloudInstallation(ctx, tx, sqlcv1.BindCloudInstallationParams{
			Attempt: fence, ShardID: c.ShardID, PublicKeyset: c.PublicKeyset, Issuer: c.Issuer, Audience: c.Audience,
			FrontendUrl: c.FrontendURL,
		})
		if err != nil {
			return err
		}
		if n != 1 {
			return repository.ErrShardIdentityLockMismatch
		}
		if err := result.OwnerAccess.Apply(ctx, repo, tx); err != nil {
			return err
		}
		return repo.SetShardStreamCredential(ctx, tx, result.credential, c.StreamURL)
	})
	return err == nil, err
}
