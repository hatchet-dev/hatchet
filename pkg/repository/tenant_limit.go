package repository

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/hatchet-dev/hatchet/pkg/config/limits"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/cache"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type TenantLimitConfig struct {
	EnforceLimits bool
}

type Limit struct {
	Resource enums.LimitResource
	Limit    int32
	Alarm    *int32
	Window   *time.Duration
}

type TenantLimitRepository interface {
	GetLimits(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.TenantResourceLimit, error)

	// UpdateLimits updates the limits for a tenant
	UpdateLimits(ctx context.Context, tenantId uuid.UUID, limits []Limit) error

	// CanCreate checks if the tenant can create a resource
	CanCreate(ctx context.Context, resource enums.LimitResource, tenantId uuid.UUID, numberOfResources int32) (bool, int, error)

	// Resolve all tenant resource limits
	ResolveAllTenantResourceLimits(ctx context.Context) error

	DefaultLimits() []Limit

	Meter(ctx context.Context, dbtx sqlcv1.DBTX, resource enums.LimitResource, tenantId uuid.UUID, numberOfResources int32) (precommit func() error, postcommit func())

	// StreamRetention comes from the STREAM_RETENTION limit, in hours, or the default.
	StreamRetention(ctx context.Context, tenantId uuid.UUID) (time.Duration, error)

	// DefaultStreamRetentionHours is the default tenant retention period, in hours.
	DefaultStreamRetentionHours() int32

	Stop()
}

type meterKey struct {
	resource enums.LimitResource
	tenantId uuid.UUID
}

// cacheKey is the string form used for the canCreate result cache, which is
// backed by a string-keyed TTL cache.
func (k meterKey) cacheKey() string {
	return fmt.Sprintf("%s:%s", k.resource, k.tenantId)
}

type meterSet map[meterKey]int32

type tenantLimitRepository struct {
	c cache.Cacheable
	*sharedRepository
	config        limits.LimitConfigFile
	enforceLimits bool

	unflushedMu sync.RWMutex
	unflushed   meterSet

	cleanup func()
}

func newTenantLimitRepository(shared *sharedRepository, s limits.LimitConfigFile, enforceLimits bool, cacheDuration time.Duration) TenantLimitRepository {
	ctx, cancel := context.WithCancel(context.Background())

	t := &tenantLimitRepository{
		sharedRepository: shared,
		config:           s,
		enforceLimits:    enforceLimits,
		c:                cache.New(cacheDuration),
		unflushed:        make(meterSet),
		cleanup:          cancel,
	}

	go t.loopFlush(ctx)

	return t
}

func (t *tenantLimitRepository) ResolveAllTenantResourceLimits(ctx context.Context) error {
	_, err := t.queries.ResolveAllLimitsIfWindowPassed(ctx, t.pool.ForShared())
	return err
}

// FIXME(mnafees): WE NEED TO GET RID OF CUSTOM VALUE METERS
func hasCustomValueMeter(resource enums.LimitResource) bool {
	switch resource {
	case enums.LimitResourceWORKER, enums.LimitResourceWORKERSLOT, enums.LimitResourceINCOMINGWEBHOOK, enums.LimitResourceOUTBOUNDWEBHOOK, enums.LimitResourceSTREAMTOPIC, enums.LimitResourceSTREAMRETENTION:
		return true
	case enums.LimitResourceTASKRUN, enums.LimitResourceEVENT, enums.LimitResourceCRON, enums.LimitResourceSCHEDULE, enums.LimitResourceSTREAMMESSAGE:
		return false
	}

	return false
}

func (t *tenantLimitRepository) DefaultLimits() []Limit {
	return []Limit{
		{
			Resource: enums.LimitResourceTASKRUN,
			Limit:    t.config.DefaultTaskRunLimit,                // nolint: gosec
			Alarm:    Int32Ptr(t.config.DefaultTaskRunAlarmLimit), // nolint: gosec
			Window:   &t.config.DefaultTaskRunWindow,
		},
		{
			Resource: enums.LimitResourceEVENT,
			Limit:    t.config.DefaultEventLimit,                // nolint: gosec
			Alarm:    Int32Ptr(t.config.DefaultEventAlarmLimit), // nolint: gosec
			Window:   &t.config.DefaultEventWindow,
		},
		{
			Resource: enums.LimitResourceWORKER,
			Limit:    t.config.DefaultWorkerLimit,                // nolint: gosec
			Alarm:    Int32Ptr(t.config.DefaultWorkerAlarmLimit), // nolint: gosec
		},
		{
			Resource: enums.LimitResourceWORKERSLOT,
			Limit:    t.config.DefaultWorkerSlotLimit,                // nolint: gosec
			Alarm:    Int32Ptr(t.config.DefaultWorkerSlotAlarmLimit), // nolint: gosec
		},
		{
			Resource: enums.LimitResourceINCOMINGWEBHOOK,
			Limit:    t.config.DefaultIncomingWebhookLimit,                // nolint: gosec
			Alarm:    Int32Ptr(t.config.DefaultIncomingWebhookAlarmLimit), // nolint: gosec
		},
		{
			Resource: enums.LimitResourceOUTBOUNDWEBHOOK,
			Limit:    t.config.DefaultOutboundWebhookLimit,                // nolint: gosec
			Alarm:    Int32Ptr(t.config.DefaultOutboundWebhookAlarmLimit), // nolint: gosec
		},
		{
			Resource: enums.LimitResourceSTREAMTOPIC,
			Limit:    t.config.DefaultStreamTopicLimit,                // nolint: gosec
			Alarm:    Int32Ptr(t.config.DefaultStreamTopicAlarmLimit), // nolint: gosec
		},
		{
			Resource: enums.LimitResourceSTREAMMESSAGE,
			Limit:    t.config.DefaultStreamMessageLimit,                // nolint: gosec
			Alarm:    Int32Ptr(t.config.DefaultStreamMessageAlarmLimit), // nolint: gosec
			Window:   &t.config.DefaultStreamMessageWindow,
		},
		{
			// hours, not a count; nothing meters it
			Resource: enums.LimitResourceSTREAMRETENTION,
			Limit:    t.DefaultStreamRetentionHours(),
		},
	}
}

func (t *tenantLimitRepository) GetLimits(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.TenantResourceLimit, error) {
	db := t.pool.ForTenant(tenantId)

	if !t.enforceLimits {
		return []*sqlcv1.TenantResourceLimit{}, nil
	}

	limits, err := t.queries.ListTenantResourceLimits(ctx, db, tenantId)

	if err != nil {
		return nil, err
	}

	// patch custom worker limits
	for _, limit := range limits {

		if limit.Resource == enums.LimitResourceWORKER {
			workerCount, err := t.queries.CountTenantWorkers(ctx, db, tenantId)
			if err != nil {
				return nil, err
			}
			limit.Value = int32(workerCount) // nolint: gosec
		}

		if limit.Resource == enums.LimitResourceWORKERSLOT {
			totalSlots, err := t.queries.GetTotalActiveSlotsForTenant(ctx, db, tenantId)
			if err != nil {
				return nil, err
			}
			limit.Value = int32(totalSlots) // nolint: gosec
		}

		if limit.Resource == enums.LimitResourceOUTBOUNDWEBHOOK {
			webhooks, err := t.queries.ListOutboundWebhooksForTenant(ctx, db, tenantId)
			if err != nil {
				return nil, err
			}
			limit.Value = int32(len(webhooks)) // nolint: gosec
		}

	}

	return limits, nil
}

func (t *tenantLimitRepository) CanCreate(ctx context.Context, resource enums.LimitResource, tenantId uuid.UUID, numberOfResources int32) (bool, int, error) {
	return t.canCreate(ctx, nil, resource, tenantId, numberOfResources)
}

func (t *tenantLimitRepository) canCreate(ctx context.Context, dbtx sqlcv1.DBTX, resource enums.LimitResource, tenantId uuid.UUID, numberOfResources int32) (bool, int, error) {
	db := t.pool.ForTenant(tenantId)

	if !t.enforceLimits {
		return true, 0, nil
	}

	if dbtx == nil {
		dbtx = db
	}

	limit, err := t.queries.GetTenantResourceLimit(ctx, dbtx, sqlcv1.GetTenantResourceLimitParams{
		Tenantid: tenantId,
		Resource: &resource,
	})

	if err != nil && errors.Is(err, pgx.ErrNoRows) {
		t.l.Warn().Ctx(ctx).Msgf("no %s tenant limit found, creating default limit", string(resource))

		// Insert-only so concurrent first-use and existing paid/custom limits are not overwritten.
		err = t.insertDefaultLimitsIfMissing(ctx, dbtx, tenantId)
		if err != nil {
			return false, 0, err
		}

		limit, err = t.queries.GetTenantResourceLimit(ctx, dbtx, sqlcv1.GetTenantResourceLimitParams{
			Tenantid: tenantId,
			Resource: &resource,
		})
		if err != nil {
			return false, 0, err
		}
	} else if err != nil {
		return false, 0, err
	}

	var value = limit.Value

	// patch custom worker limits aggregate methods
	if resource == enums.LimitResourceWORKER {
		count, err := t.queries.CountTenantWorkers(ctx, dbtx, tenantId)
		value = int32(count) // nolint: gosec

		if err != nil {
			return false, 0, err
		}
	}

	// counted live: nothing meters topic creation, and the idle sweep deletes topics
	if resource == enums.LimitResourceSTREAMTOPIC {
		count, err := t.queries.CountStreamTopics(ctx, dbtx, tenantId)
		value = int32(count) // nolint: gosec

		if err != nil {
			return false, 0, err
		}
	}

	if resource == enums.LimitResourceOUTBOUNDWEBHOOK {
		webhooks, err := t.queries.ListOutboundWebhooksForTenant(ctx, dbtx, tenantId)
		value = int32(len(webhooks)) // nolint: gosec

		if err != nil {
			return false, 0, err
		}
	}

	// include meters accepted but not yet flushed (same idea as rateLimiter.subtractUnflushed)
	if !hasCustomValueMeter(resource) {
		value += t.unflushedAmount(tenantId, resource)
	}

	// subtract 1 for backwards compatibility

	if value+numberOfResources-1 >= limit.LimitValue {
		return false, 100, nil
	}

	return true, calcPercent(value+numberOfResources, limit.LimitValue), nil
}

func calcPercent(value int32, limit int32) int {
	return int((float64(value) / float64(limit)) * 100)
}

func (t *tenantLimitRepository) unflushedAmount(tenantId uuid.UUID, resource enums.LimitResource) int32 {
	t.unflushedMu.RLock()
	defer t.unflushedMu.RUnlock()

	return t.unflushed[meterKey{tenantId: tenantId, resource: resource}]
}

func (t *tenantLimitRepository) addToUnflushed(resource enums.LimitResource, tenantId uuid.UUID, numberOfResources int32) {
	if numberOfResources == 0 {
		return
	}

	t.unflushedMu.Lock()
	defer t.unflushedMu.Unlock()

	t.unflushed[meterKey{tenantId: tenantId, resource: resource}] += numberOfResources
}

func (t *tenantLimitRepository) loopFlush(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := t.flushToDatabase(ctx)

			if err != nil {
				t.l.Error().Ctx(ctx).Err(err).Msg("error flushing tenant resource meters")
			}
		}
	}
}

// flushToDatabase writes coalesced meter deltas in a single bulk update. The
// unflushed set is swapped out before the DB call so the hot paths (Meter
// postcommit, canCreate) never block on a slow flush since mutex is global.
func (t *tenantLimitRepository) flushToDatabase(ctx context.Context) error {
	if !t.enforceLimits {
		return nil
	}

	t.unflushedMu.Lock()

	if len(t.unflushed) == 0 {
		t.unflushedMu.Unlock()
		return nil
	}

	updates := t.unflushed
	t.unflushed = make(meterSet)
	t.unflushedMu.Unlock()

	tenantIds := make([]uuid.UUID, 0, len(updates))
	resources := make([]string, 0, len(updates))
	numResources := make([]int32, 0, len(updates))

	for key, n := range updates {
		tenantIds = append(tenantIds, key.tenantId)
		resources = append(resources, string(key.resource))
		numResources = append(numResources, n)
	}

	limits, err := t.queries.BulkMeterTenantResources(ctx, t.pool.ForShared(), sqlcv1.BulkMeterTenantResourcesParams{
		Tenantids:    tenantIds,
		Resources:    resources,
		Numresources: numResources,
	})

	if err != nil {
		// merge the deltas back so the next flush retries them
		t.unflushedMu.Lock()
		for key, n := range updates {
			t.unflushed[key] += n
		}
		t.unflushedMu.Unlock()

		return err
	}

	for _, limit := range limits {
		percent := calcPercent(limit.Value, limit.LimitValue)
		if percent <= 50 || percent >= 100 {
			key := meterKey{tenantId: limit.TenantId, resource: limit.Resource}
			t.c.Set(key.cacheKey(), limit.Value < limit.LimitValue)
		}
	}

	return nil
}

func (t *tenantLimitRepository) cachedCanCreate(ctx context.Context, dbtx sqlcv1.DBTX, resource enums.LimitResource, tenantId uuid.UUID, numberOfResources int32) (bool, int, error) {
	key := meterKey{tenantId: tenantId, resource: resource}.cacheKey()

	var canCreate *bool
	var percent int

	if hit, ok := t.c.Get(key); ok {
		c := hit.(bool)
		canCreate = &c
	}

	if canCreate == nil {
		c, p, err := t.canCreate(ctx, dbtx, resource, tenantId, numberOfResources)

		if err != nil {
			return false, 0, fmt.Errorf("could not check tenant limit: %w", err)
		}

		canCreate = &c
		percent = p

		if percent <= 50 || percent >= 100 {
			t.c.Set(key, c)
		}
	}

	return *canCreate, percent, nil
}

func (t *tenantLimitRepository) Meter(ctx context.Context, dbtx sqlcv1.DBTX, resource enums.LimitResource, tenantId uuid.UUID, numberOfResources int32) (precommit func() error, postcommit func()) {
	return func() error {
			// skip the limit check when there's nothing to meter, so a running DAG can
			// still trigger its steps after the tenant reaches its limit
			if numberOfResources == 0 {
				return nil
			}

			canCreate, _, err := t.cachedCanCreate(ctx, dbtx, resource, tenantId, numberOfResources)

			if err != nil {
				return fmt.Errorf("could not check tenant limit: %w", err)
			}

			if !canCreate {
				return ErrResourceExhausted
			}

			return nil
		}, func() {
			if !t.enforceLimits || numberOfResources == 0 {
				return
			}

			t.addToUnflushed(resource, tenantId, numberOfResources)
		}
}

func (t *tenantLimitRepository) UpdateLimits(ctx context.Context, tenantId uuid.UUID, limits []Limit) error {
	return t.updateLimits(ctx, nil, tenantId, limits)
}

// prepareTenantResourceLimitParams builds the shared SQL array params used by both
// overwrite (upsert) and insert-only paths.
func prepareTenantResourceLimitParams(limits []Limit) (resources []string, limitValues, alarmValues []int32, windows []string, customValueMeters []bool) {
	resources = make([]string, len(limits))
	limitValues = make([]int32, len(limits))
	alarmValues = make([]int32, len(limits))
	windows = make([]string, len(limits))
	customValueMeters = make([]bool, len(limits))

	for i, limit := range limits {
		resources[i] = string(limit.Resource)
		limitValues[i] = limit.Limit
		customValueMeters[i] = hasCustomValueMeter(limit.Resource)

		if limit.Alarm != nil {
			alarmValues[i] = *limit.Alarm
		} else {
			alarmValues[i] = int32(float64(limit.Limit) * 0.8) // nolint: gosec
		}

		if limit.Window != nil {
			windows[i] = limit.Window.String()
		}
	}

	return resources, limitValues, alarmValues, windows, customValueMeters
}

func (t *tenantLimitRepository) updateLimits(ctx context.Context, dbtx sqlcv1.DBTX, tenantId uuid.UUID, limits []Limit) error {
	db := t.pool.ForTenant(tenantId)

	if len(limits) == 0 {
		return nil
	}

	if dbtx == nil {
		dbtx = db
	}

	resources, limitValues, alarmValues, windows, customValueMeters := prepareTenantResourceLimitParams(limits)

	return t.queries.UpsertTenantResourceLimits(ctx, dbtx, sqlcv1.UpsertTenantResourceLimitsParams{
		Tenantid:          tenantId,
		Resources:         resources,
		Limitvalues:       limitValues,
		Alarmvalues:       alarmValues,
		Windows:           windows,
		Customvaluemeters: customValueMeters,
	})
}

// insertDefaultLimitsIfMissing inserts DefaultLimits() with ON CONFLICT DO NOTHING so
// first-use of a missing resource cannot overwrite existing paid/custom limit rows.
// Caller must pass a non-nil dbtx (canCreate always normalizes nil → pool first).
func (t *tenantLimitRepository) insertDefaultLimitsIfMissing(ctx context.Context, dbtx sqlcv1.DBTX, tenantId uuid.UUID) error {
	limits := t.DefaultLimits()
	if len(limits) == 0 {
		return nil
	}

	resources, limitValues, alarmValues, windows, customValueMeters := prepareTenantResourceLimitParams(limits)

	return t.queries.InsertTenantResourceLimitsIfNotExists(ctx, dbtx, sqlcv1.InsertTenantResourceLimitsIfNotExistsParams{
		Tenantid:          tenantId,
		Resources:         resources,
		Limitvalues:       limitValues,
		Alarmvalues:       alarmValues,
		Windows:           windows,
		Customvaluemeters: customValueMeters,
	})
}

var ErrResourceExhausted = fmt.Errorf("resource exhausted")

func (t *tenantLimitRepository) Stop() {
	if t.cleanup != nil {
		t.cleanup()
	}

	// final flush (rateLimiter leaves this to the next process; metering should not drop counts)
	flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := t.flushToDatabase(flushCtx); err != nil {
		t.l.Error().Err(err).Msg("error flushing tenant resource meters on shutdown")
	}

	t.c.Stop()
}

func (t *tenantLimitRepository) DefaultStreamRetentionHours() int32 {
	// the loader validates it, so this only fails for configs built without it
	d, err := time.ParseDuration(t.config.DefaultTenantRetentionPeriod)

	if err != nil {
		return defaultStreamRetentionHours
	}

	return clampStreamRetentionHours(int32(min(d.Hours(), maxStreamRetentionHours)), defaultStreamRetentionHours)
}

// defaultStreamRetentionHours matches DefaultTenantRetentionPeriod's own default.
const defaultStreamRetentionHours = 720

func (t *tenantLimitRepository) StreamRetention(ctx context.Context, tenantId uuid.UUID) (time.Duration, error) {
	key := meterKey{resource: enums.LimitResourceSTREAMRETENTION, tenantId: tenantId}.cacheKey()

	if v, ok := t.c.Get(key); ok {
		return v.(time.Duration), nil
	}

	hours := t.DefaultStreamRetentionHours()

	limit, err := t.queries.GetTenantResourceLimit(ctx, t.pool.ForTenant(tenantId), sqlcv1.GetTenantResourceLimitParams{
		Tenantid: tenantId,
		Resource: new(enums.LimitResourceSTREAMRETENTION),
	})

	switch {
	case err == nil:
		hours = clampStreamRetentionHours(limit.LimitValue, hours)
	case errors.Is(err, pgx.ErrNoRows):
		// best-effort, so the retention becomes editable in the database
		if insertErr := t.insertDefaultLimitsIfMissing(ctx, t.pool.ForTenant(tenantId), tenantId); insertErr != nil {
			t.l.Warn().Ctx(ctx).Err(insertErr).Msg("could not store default stream retention limit")
		}
	default:
		return 0, err
	}

	retention := time.Duration(hours) * time.Hour
	t.c.Set(key, retention)

	return retention, nil
}

// ~50 years: "unlimited" values like MaxInt32 hours overflow a time.Duration
const maxStreamRetentionHours = 50 * 365 * 24

// non-positive hours mean unset
func clampStreamRetentionHours(hours, fallback int32) int32 {
	if hours <= 0 {
		return fallback
	}

	return min(hours, maxStreamRetentionHours)
}
