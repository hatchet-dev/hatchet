package repository

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (r *sandboxRepository) LeaseRepo() ServerlessRepository {
	return &sandboxLeaseRepo{r: r}
}

type sandboxLeaseRepo struct {
	r *sandboxRepository
}

func (l *sandboxLeaseRepo) Endpoints() ServerlessEndpointRepository {
	return &sandboxLeaseEndpoints{r: l.r}
}
func (l *sandboxLeaseRepo) Tenants() ServerlessTenantRepository       { return nil }
func (l *sandboxLeaseRepo) Processes() ServerlessProcessRepository    { return &sandboxProcesses{r: l.r} }
func (l *sandboxLeaseRepo) Leases() ServerlessLeaseRepository         { return &sandboxLeases{r: l.r} }
func (l *sandboxLeaseRepo) Events() ServerlessEndpointEventRepository { return nil }

type sandboxLeaseEndpoints struct {
	ServerlessEndpointRepository
	r *sandboxRepository
}

func (e *sandboxLeaseEndpoints) PurgeDeleted(ctx context.Context, cutoff time.Time) (int64, error) {
	return e.r.PurgeDeletedProviders(ctx, cutoff)
}

type sandboxProcesses struct {
	r *sandboxRepository
}

func (p *sandboxProcesses) Upsert(ctx context.Context, opts UpsertServerlessProcessOpts) error {
	return p.r.queries.UpsertSandboxProcess(ctx, p.r.pool.ForShared(), sqlcv1.UpsertSandboxProcessParams{
		Processid:     opts.ProcessId,
		Ttl:           sqlchelpers.DurationToPgInterval(opts.TTL),
		Unitcount:     opts.UnitCount,
		Providercount: opts.EndpointCount,
		Hostname:      sqlchelpers.TextFromMaybeStr(opts.Hostname),
		Version:       sqlchelpers.TextFromMaybeStr(opts.Version),
	})
}

func (p *sandboxProcesses) ListLive(ctx context.Context) ([]*sqlcv1.V1ServerlessProcess, []*sqlcv1.V1ServerlessProcess, error) {
	rows, err := p.r.queries.ListSandboxProcesses(ctx, p.r.pool.ForShared())
	if err != nil {
		return nil, nil, err
	}
	live := make([]*sqlcv1.V1ServerlessProcess, 0, len(rows))
	dead := make([]*sqlcv1.V1ServerlessProcess, 0)
	for _, row := range rows {
		sp := row.V1SandboxProcess
		process := &sqlcv1.V1ServerlessProcess{
			ProcessID:     sp.ProcessID,
			ExpiresAt:     sp.ExpiresAt,
			UnitCount:     sp.UnitCount,
			EndpointCount: sp.ProviderCount,
			Hostname:      sp.Hostname,
			Version:       sp.Version,
			StartedAt:     sp.StartedAt,
		}
		if row.Expired {
			dead = append(dead, process)
		} else {
			live = append(live, process)
		}
	}
	return live, dead, nil
}

func (p *sandboxProcesses) DeleteExpired(ctx context.Context, cutoff time.Time) (int64, int64, error) {
	row, err := p.r.queries.DeleteExpiredSandboxProcesses(ctx, p.r.pool.ForShared(), sqlchelpers.TimestamptzFromTime(cutoff))
	if err != nil {
		return 0, 0, err
	}
	return row.DeletedProcesses, row.ReleasedUnits, nil
}

func (p *sandboxProcesses) Delete(ctx context.Context, processId uuid.UUID) error {
	return p.r.queries.DeleteSandboxProcess(ctx, p.r.pool.ForShared(), processId)
}

type sandboxLeases struct {
	r *sandboxRepository
}

func (l *sandboxLeases) Claim(ctx context.Context, processId uuid.UUID, after ServerlessUnit, limit int32) ([]*sqlcv1.ClaimServerlessLeasesRow, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := l.r.queries.ClaimSandboxLeases(ctx, l.r.pool.ForShared(), sqlcv1.ClaimSandboxLeasesParams{Processid: processId, Aftertenantid: after.TenantId, Afterpartition: after.Partition, Claimlimit: limit})
	if err != nil {
		return nil, err
	}
	out := make([]*sqlcv1.ClaimServerlessLeasesRow, len(rows))
	for i, row := range rows {
		out[i] = &sqlcv1.ClaimServerlessLeasesRow{TenantID: row.TenantID, EndpointPartition: row.ProviderPartition, EndpointCount: row.ProviderCount}
	}
	return out, nil
}

func (l *sandboxLeases) Shed(ctx context.Context, processId uuid.UUID, units []ServerlessUnit) ([]*sqlcv1.ShedServerlessLeasesRow, error) {
	if len(units) == 0 {
		return nil, nil
	}
	tenantIds, partitions := unitArrays(units)
	rows, err := l.r.queries.ShedSandboxLeases(ctx, l.r.pool.ForShared(), sqlcv1.ShedSandboxLeasesParams{Processid: processId, Tenantids: tenantIds, Partitions: partitions})
	if err != nil {
		return nil, err
	}
	out := make([]*sqlcv1.ShedServerlessLeasesRow, len(rows))
	for i, row := range rows {
		out[i] = &sqlcv1.ShedServerlessLeasesRow{TenantID: row.TenantID, EndpointPartition: row.ProviderPartition, EndpointCount: row.ProviderCount}
	}
	return out, nil
}

func (l *sandboxLeases) ReleaseUnentitled(ctx context.Context, processId uuid.UUID) ([]*sqlcv1.ReleaseUnentitledServerlessLeasesRow, error) {
	rows, err := l.r.queries.ReleaseUnentitledSandboxLeases(ctx, l.r.pool.ForShared(), processId)
	if err != nil {
		return nil, err
	}
	out := make([]*sqlcv1.ReleaseUnentitledServerlessLeasesRow, len(rows))
	for i, row := range rows {
		out[i] = &sqlcv1.ReleaseUnentitledServerlessLeasesRow{TenantID: row.TenantID, EndpointPartition: row.ProviderPartition, EndpointCount: row.ProviderCount}
	}
	return out, nil
}

func (l *sandboxLeases) ReleaseAll(ctx context.Context, processId uuid.UUID) (int64, error) {
	return l.r.queries.ReleaseAllSandboxLeases(ctx, l.r.pool.ForShared(), processId)
}

func (l *sandboxLeases) ListOwned(ctx context.Context, processId uuid.UUID) ([]*sqlcv1.V1ServerlessLease, error) {
	rows, err := l.r.queries.ListOwnedSandboxLeases(ctx, l.r.pool.ForShared(), processId)
	if err != nil {
		return nil, err
	}
	out := make([]*sqlcv1.V1ServerlessLease, len(rows))
	for i, row := range rows {
		out[i] = &sqlcv1.V1ServerlessLease{TenantID: row.TenantID, EndpointPartition: row.ProviderPartition, ProcessID: row.ProcessID, ClaimedAt: row.ClaimedAt, EndpointCount: row.ProviderCount}
	}
	return out, nil
}

func (l *sandboxLeases) CountClaimable(ctx context.Context, limit int64) (*sqlcv1.CountClaimableServerlessLeasesRow, error) {
	row, err := l.r.queries.CountClaimableSandboxLeases(ctx, l.r.pool.ForShared(), limit)
	if err != nil {
		return nil, err
	}
	return &sqlcv1.CountClaimableServerlessLeasesRow{UnitCount: row.UnitCount, EndpointCount: row.ProviderCount}, nil
}

func (l *sandboxLeases) InsertIfAbsent(ctx context.Context, unit ServerlessUnit) error {
	return l.r.queries.InsertSandboxLeaseIfAbsent(ctx, l.r.pool.ForShared(), sqlcv1.InsertSandboxLeaseIfAbsentParams{Tenantid: unit.TenantId, Partition: unit.Partition})
}

func (l *sandboxLeases) IncrementEndpointCount(ctx context.Context, unit ServerlessUnit, delta int32) error {
	return l.r.queries.IncrementSandboxLeaseProviderCount(ctx, l.r.pool.ForShared(), sqlcv1.IncrementSandboxLeaseProviderCountParams{Delta: delta, Tenantid: unit.TenantId, Partition: unit.Partition})
}
