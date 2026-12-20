package v2

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

func newTenantRepository(shared *sharedRepository) TenantRepository {
	return &tenantRepository{
		sharedRepository: shared,
		queriesV1:        sqlcv1.New(),
		ids:              make(map[uuid.UUID]struct{}),
		interval:         tenantRefreshInterval,
	}
}

func (r *tenantRepository) OptIn(ctx context.Context, tenantID uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)

	if err != nil {
		return err
	}

	defer tx.Rollback(context.Background()) // nolint: errcheck

	tenant, err := r.queriesV1.GetTenantByID(ctx, tx, tenantID)

	if err != nil {
		return fmt.Errorf("could not read tenant %s: %w", tenantID, err)
	}

	err = r.queries.UpsertTenant(ctx, tx, sqlcv2.UpsertTenantParams{
		ID:                tenant.ID,
		CreatedAt:         timestamptz(tenant.CreatedAt),
		UpdatedAt:         timestamptz(tenant.UpdatedAt),
		DeletedAt:         timestamptz(tenant.DeletedAt),
		Name:              tenant.Name,
		Slug:              tenant.Slug,
		AnalyticsOptOut:   tenant.AnalyticsOptOut,
		AlertMemberEmails: tenant.AlertMemberEmails,
	})

	if err != nil {
		return fmt.Errorf("could not write v2 tenant: %w", err)
	}

	members, err := r.queriesV1.ListTenantMembers(ctx, tx, tenantID)

	if err != nil {
		return fmt.Errorf("could not read tenant members: %w", err)
	}

	for _, member := range members {
		user, err := r.queriesV1.GetUserByID(ctx, tx, member.UserId)

		if err != nil {
			return fmt.Errorf("could not read user %s: %w", member.UserId, err)
		}

		err = r.queries.UpsertUser(ctx, tx, sqlcv2.UpsertUserParams{
			ID:            user.ID,
			CreatedAt:     timestamptz(user.CreatedAt),
			UpdatedAt:     timestamptz(user.UpdatedAt),
			DeletedAt:     timestamptz(user.DeletedAt),
			Email:         user.Email,
			EmailVerified: user.EmailVerified,
			Name:          user.Name,
		})

		if err != nil {
			return fmt.Errorf("could not write v2 user: %w", err)
		}

		err = r.queries.UpsertTenantMember(ctx, tx, sqlcv2.UpsertTenantMemberParams{
			ID:              member.ID,
			CreatedAt:       timestamptz(member.CreatedAt),
			UpdatedAt:       timestamptz(member.UpdatedAt),
			TenantID:        member.TenantId,
			UserID:          member.UserId,
			Role:            sqlcv2.V2TenantMemberRole(member.Role),
			CanViewPayloads: member.CanViewPayloads,
		})

		if err != nil {
			return fmt.Errorf("could not write v2 tenant member: %w", err)
		}
	}

	tokens, err := r.queriesV1.ListAllAPITokensByTenant(ctx, tx, tenantID)

	if err != nil {
		return fmt.Errorf("could not read api tokens: %w", err)
	}

	for _, token := range tokens {
		err = r.queries.UpsertAPIToken(ctx, tx, sqlcv2.UpsertAPITokenParams{
			ID:          token.ID,
			CreatedAt:   timestamptz(token.CreatedAt),
			UpdatedAt:   timestamptz(token.UpdatedAt),
			ExpiresAt:   timestamptz(token.ExpiresAt),
			Revoked:     token.Revoked,
			Name:        token.Name,
			TenantID:    tenantID,
			NextAlertAt: timestamptz(token.NextAlertAt),
			Internal:    token.Internal,
			ReadOnly:    token.ReadOnly,
		})

		if err != nil {
			return fmt.Errorf("could not write v2 api token: %w", err)
		}
	}

	return tx.Commit(ctx)
}

func (r *tenantRepository) IsV2(ctx context.Context, tenantID uuid.UUID) bool {
	found, stale := r.lookup(tenantID)

	if !stale {
		return found
	}

	// a tenant opted in on another process shows up within one interval; a transient error keeps
	// the cached answer
	if err := r.refresh(ctx); err != nil {
		r.l.Error().Err(err).Msg("v2: could not refresh the set of v2 tenants")
		return found
	}

	found, _ = r.lookup(tenantID)

	return found
}

func (r *tenantRepository) Any(ctx context.Context) bool {
	r.mu.RLock()
	n, stale := len(r.ids), r.due()
	r.mu.RUnlock()

	if stale {
		if err := r.refresh(ctx); err != nil {
			r.l.Error().Err(err).Msg("v2: could not refresh the set of v2 tenants")
			return n > 0
		}

		r.mu.RLock()
		n = len(r.ids)
		r.mu.RUnlock()
	}

	return n > 0
}

// lookup reports whether the tenant is in the cached set and whether the set is due a refresh,
// read together so that a refresh between the two cannot make a cached tenant look absent.
func (r *tenantRepository) lookup(tenantID uuid.UUID) (found bool, stale bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	_, found = r.ids[tenantID]

	return found, r.due()
}

func (r *tenantRepository) refresh(ctx context.Context) error {
	r.mu.RLock()
	loaded := r.loaded
	r.mu.RUnlock()

	if loaded {
		// another caller is refreshing: answer from the cached set rather than wait on its query
		if !r.refreshMu.TryLock() {
			return nil
		}
	} else {
		// a set that never loaded is not an answer (an empty set would route a v2 tenant to v1):
		// wait for the load in flight, and take its result if it landed meanwhile
		r.refreshMu.Lock()

		r.mu.RLock()
		loaded = r.loaded
		r.mu.RUnlock()

		if loaded {
			r.refreshMu.Unlock()
			return nil
		}
	}

	defer r.refreshMu.Unlock()

	tenantIDs, err := r.queries.ListTenantIDs(ctx, r.pool)

	// a database without the v2 schema has no v2 tenants
	var pgErr *pgconn.PgError

	noSchema := errors.As(err, &pgErr) && pgErr.Code == pgerrcode.UndefinedTable

	if noSchema {
		tenantIDs, err = nil, nil
	}

	ids := make(map[uuid.UUID]struct{}, len(tenantIDs))

	for _, id := range tenantIDs {
		ids[id] = struct{}{}
	}

	// a failed read keeps a loaded set and is retried once per interval, like a successful one; a
	// set that never loaded is not an answer, so it is retried on the next call
	r.mu.Lock()
	if err == nil {
		r.ids = ids
		r.loaded = true
	}
	if r.loaded {
		r.lastRefresh = time.Now()
		r.interval = tenantRefreshInterval

		if noSchema {
			r.interval = noSchemaRefreshInterval
		}
	}
	r.mu.Unlock()

	if err != nil {
		return fmt.Errorf("could not list v2 tenants: %w", err)
	}

	return nil
}

// due reports whether the cached set is older than its refresh interval. Called under mu.
func (r *tenantRepository) due() bool {
	return time.Since(r.lastRefresh) > r.interval
}

// timestamptz converts a v0 timestamp (without time zone, stored as UTC) to a v2 timestamptz.
func timestamptz(t pgtype.Timestamp) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t.Time, Valid: t.Valid}
}
