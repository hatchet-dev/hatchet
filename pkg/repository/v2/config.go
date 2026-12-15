package v2

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// DefaultNamespace is the namespace of every task until SDKs send one.
const DefaultNamespace = "default"

const (
	SlotTypeDefault = "default"
	SlotTypeDurable = "durable"
)

// TaskConfig is the part of a v2_task_version row the hot path uses.
type TaskConfig struct {
	ID              uuid.UUID
	Name            string
	Kind            sqlcv2.V2TaskVersionKind
	Version         string
	ActionID        string
	Priority        int32
	ScheduleTimeout time.Duration
	// ExecutionTimeout is how long an assignment may run
	ExecutionTimeout time.Duration
	Sticky           sqlcv2.V2StickyStrategy
	// Retries is how many times a failed attempt is retried; a retry waits RetryBackoffFactor^n
	// seconds, at most RetryMaxBackoff, when there is a factor, else runs at once
	Retries            int32
	RetryBackoffFactor *float64
	RetryMaxBackoff    *time.Duration
	// MaxReassignments is how many times the task may be taken off a worker that died, nil for
	// the server's limit
	MaxReassignments *int32
	// Idempotency is nil for a version without a key expression.
	Idempotency *IdempotencyOpts
	// Concurrency is in position order, shared strategies resolved
	Concurrency []ConcurrencyConfig
	RateLimits  []RateLimitOpts
	// DesiredLabels are the labels the task wants of its worker, unless its trigger names others
	DesiredLabels []DesiredLabel
	// Conditions are a step's wait_for, skip_if and cancel_if conditions, in position order
	Conditions []WaitConditionOpts

	// DAG only: the steps in readable id order, the on-failure step apart
	Steps     []*TaskConfig
	OnFailure *TaskConfig
	// steps only: Parents are the readable ids of the steps this one waits for
	StepReadableID string
	Parents        []string
}

// ConcurrencyConfig is one concurrency strategy of a version as a task is created under it.
type ConcurrencyConfig struct {
	// StrategyID names the strategy whose groups the task's key falls in: ConcurrencyStrategyID
	StrategyID        string
	Strategy          sqlcv2.V2ConcurrencyLimitStrategy
	Expression        string
	MaxRuns           int32
	MaxRunsExpression *string
}

// ConcurrencyStrategyID names a strategy: a shared one by its name, so every version that
// references it shares its groups, and any other by the version and position that declare it.
func ConcurrencyStrategyID(taskVersionID uuid.UUID, position int16, sharedName *string) string {
	if sharedName != nil {
		return "shared/" + *sharedName
	}

	return fmt.Sprintf("%s/%d", taskVersionID, position)
}

// RateLimitWindow is the window a duration name (RateLimitDuration, SECOND to YEAR) stands for.
func RateLimitWindow(name string) (time.Duration, error) {
	switch strings.ToUpper(name) {
	case "SECOND":
		return time.Second, nil
	case "MINUTE":
		return time.Minute, nil
	case "HOUR":
		return time.Hour, nil
	case "DAY":
		return 24 * time.Hour, nil
	case "WEEK":
		return 7 * 24 * time.Hour, nil
	case "MONTH":
		return 30 * 24 * time.Hour, nil
	case "YEAR":
		return 365 * 24 * time.Hour, nil
	}

	return 0, fmt.Errorf("unknown rate limit duration %q", name)
}

// IsDurable: a DAG run is a durable task too, whose log holds its steps.
func (c *TaskConfig) IsDurable() bool {
	return c.Kind == sqlcv2.V2TaskVersionKindDURABLETASK || c.isDAG()
}

func (c *TaskConfig) isDAG() bool {
	return c.Kind == sqlcv2.V2TaskVersionKindDAG && c.StepReadableID == ""
}

func (c *TaskConfig) SlotType() string {
	if c.IsDurable() {
		return SlotTypeDurable
	}

	return SlotTypeDefault
}

// ConcurrencyOpts is one v2_task_version_concurrency row. SharedStrategyName names a
// v2_concurrency_strategy of the namespace instead of the limit fields.
type ConcurrencyOpts struct {
	Strategy           *sqlcv2.V2ConcurrencyLimitStrategy
	Expression         string
	MaxRuns            *int32
	MaxRunsExpression  *string
	SharedStrategyName *string
}

// SharedConcurrencyStrategyOpts is a v2_concurrency_strategy row, written by the registration that
// declares it.
type SharedConcurrencyStrategyOpts struct {
	Name              string
	Strategy          sqlcv2.V2ConcurrencyLimitStrategy
	Expression        string
	MaxRuns           int32
	MaxRunsExpression *string
}

// RateLimitOpts is one v2_task_version_rate_limit row; the *Expression fields are CEL over the input.
type RateLimitOpts struct {
	Key                string
	KeyExpression      *string
	Units              int32
	UnitsExpression    *string
	LimitValue         *int32
	LimitExpression    *string
	Duration           *string
	DurationExpression *string
}

// DesiredWorkerLabelOpts is one v2_task_version_desired_worker_label row; exactly one of StrValue and
// IntValue is set.
type DesiredWorkerLabelOpts struct {
	Key        string
	StrValue   *string
	IntValue   *int32
	Required   bool
	Comparator sqlcv2.V2WorkerLabelComparator
	Weight     int32
}

// BatchOpts are the batch_* columns of a row; nil means the task is not batched.
type BatchOpts struct {
	MaxSize         int32
	MaxInterval     *time.Duration
	GroupKey        *string
	GroupMaxRuns    *int32
	BroadcastOutput bool
}

// WaitConditionOpts is one v2_task_version_wait_condition row.
type WaitConditionOpts struct {
	Kind             sqlcv2.V2TaskVersionWaitKind
	ReadableDataKey  string
	Action           sqlcv2.V2WaitAction
	OrGroupID        uuid.UUID
	Expression       *string
	SleepDuration    *time.Duration
	EventKey         *string
	ParentReadableID *string
}

// IdempotencyOpts are the idempotency_* columns of a root row.
type IdempotencyOpts struct {
	KeyExpression string
	KeyTTL        *time.Duration
	Method        sqlcv2.V2IdempotencyMethod
}

// TaskConfigOpts are the execution columns of one row and its policy child rows: a single task's, a
// DAG step's, or the defaults a DAG root carries. Concurrency and WaitConditions are in position order.
type TaskConfigOpts struct {
	ActionID            string // empty for a DAG root
	ScheduleTimeout     time.Duration
	ExecutionTimeout    time.Duration
	Retries             int32
	MaxReassignments    *int32
	RetryBackoffFactor  *float64
	RetryMaxBackoff     *time.Duration
	Batch               *BatchOpts
	Concurrency         []ConcurrencyOpts
	RateLimits          []RateLimitOpts
	DesiredWorkerLabels []DesiredWorkerLabelOpts
	SlotRequests        map[string]int32 // slot_type -> units
	WaitConditions      []WaitConditionOpts
}

// StepOpts is one step of a DAG; Parents are the readable ids of the steps it waits for.
type StepOpts struct {
	ReadableID string
	Kind       sqlcv2.V2TaskVersionKind
	Parents    []string
	TaskConfigOpts
}

type PutTaskConfigOpts struct {
	Name string
	Kind sqlcv2.V2TaskVersionKind
	// Version, normalized by NormalizeVersion, names the row to write; nil overwrites the latest.
	Version         *string
	Checksum        string
	DefaultPriority int32
	Sticky          sqlcv2.V2StickyStrategy
	EventTriggers   []string
	InputSchema     []byte
	Idempotency     *IdempotencyOpts
	// SharedStrategies are the shared concurrency strategies the registration declares.
	SharedStrategies []SharedConcurrencyStrategyOpts
	TaskConfigOpts
	// Steps and OnFailure are the child rows of a DAG; empty for a single task.
	Steps     []StepOpts
	OnFailure *StepOpts
}

type ConfigRepository interface {
	// PutTaskConfig registers a version of a definition: the row of the named version, or of the
	// latest one when no version is named, is overwritten in place; a version that does not exist
	// yet is inserted and becomes the latest. Steps are upserted by readable id and tombstoned
	// when gone; the policy rows of every row written are replaced. Nothing is written when the
	// checksum is the row's current one.
	PutTaskConfig(ctx context.Context, tenantID uuid.UUID, namespace string, opts PutTaskConfigOpts) (*TaskConfig, error)
	GetLatest(ctx context.Context, tenantID uuid.UUID, namespace, name string) (*TaskConfig, error)
	Get(ctx context.Context, id uuid.UUID) (*TaskConfig, error)
	ListForEventKey(ctx context.Context, tenantID uuid.UUID, namespace, eventKey string) ([]*TaskConfig, error)
}

// configCacheTTL bounds how stale a cached task version can be on the hot path. A registration
// on this process invalidates the cache at once; one on another process is seen within the TTL,
// as in the prototype (whose note was that a registration message should refresh it instead).
const configCacheTTL = 5 * time.Second

type cachedConfigs struct {
	at      time.Time
	configs []*TaskConfig
}

type configRepository struct {
	*sharedRepository

	// the hot path's reads: the latest version by name (SpawnDurable) and the versions an event
	// key triggers (push), keyed by tenant, namespace and name or key
	mu      sync.RWMutex
	byName  map[string]cachedConfigs
	byEvent map[string]cachedConfigs
	// byID is what a DAG's orchestration reads on every step that ends
	byID map[string]cachedConfigs
}

func newConfigRepository(shared *sharedRepository) ConfigRepository {
	return &configRepository{
		sharedRepository: shared,
		byName:           make(map[string]cachedConfigs),
		byEvent:          make(map[string]cachedConfigs),
		byID:             make(map[string]cachedConfigs),
	}
}

func configCacheKey(tenantID uuid.UUID, namespace, key string) string {
	return tenantID.String() + "\x00" + namespace + "\x00" + key
}

// cached returns the entry under key when it is younger than the TTL.
func (r *configRepository) cached(m map[string]cachedConfigs, key string) ([]*TaskConfig, bool) {
	r.mu.RLock()
	c, ok := m[key]
	r.mu.RUnlock()

	if !ok || time.Since(c.at) >= configCacheTTL {
		return nil, false
	}

	return c.configs, true
}

func (r *configRepository) remember(m map[string]cachedConfigs, key string, configs []*TaskConfig) {
	r.mu.Lock()
	m[key] = cachedConfigs{at: time.Now(), configs: configs}
	r.mu.Unlock()
}

// invalidate forgets every cached version: a registration changed what the hot path should read.
func (r *configRepository) invalidate() {
	r.mu.Lock()
	r.byName = make(map[string]cachedConfigs)
	r.byEvent = make(map[string]cachedConfigs)
	r.byID = make(map[string]cachedConfigs)
	r.mu.Unlock()
}

const defaultVersion = "v0"

// versionPattern is semver with MINOR and PATCH optional: numeric identifiers without leading zeros,
// dot-separated prerelease identifiers that are such numbers or alphanumeric.
var versionPattern = regexp.MustCompile(`^v?(0|[1-9]\d*)(\.(0|[1-9]\d*)(\.(0|[1-9]\d*))?)?(-(0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*)?$`)

// NormalizeVersion validates a registration's version as v?MAJOR[.MINOR[.PATCH]][-prerelease] and
// returns it with a leading v.
func NormalizeVersion(version string) (string, error) {
	if !versionPattern.MatchString(version) {
		return "", fmt.Errorf("version %q is not a semver string (expected v?MAJOR[.MINOR[.PATCH]][-prerelease])", version)
	}

	return "v" + strings.TrimPrefix(version, "v"), nil
}

func interval(d time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: d.Microseconds(), Valid: true}
}

func nullInterval(d *time.Duration) pgtype.Interval {
	if d == nil {
		return pgtype.Interval{}
	}

	return interval(*d)
}

func nullFloat8(f *float64) pgtype.Float8 {
	if f == nil {
		return pgtype.Float8{}
	}

	return pgtype.Float8{Float64: *f, Valid: true}
}

func nullInt4(i *int32) pgtype.Int4 {
	if i == nil {
		return pgtype.Int4{}
	}

	return pgtype.Int4{Int32: *i, Valid: true}
}

func nullText(s string) pgtype.Text {
	return pgtype.Text{String: s, Valid: s != ""}
}

func nullTextPtr(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}

	return pgtype.Text{String: *s, Valid: true}
}

func fromInterval(i pgtype.Interval) time.Duration {
	return time.Duration(i.Microseconds)*time.Microsecond + time.Duration(i.Days)*24*time.Hour
}

// batchColumns are the batch_* columns of a row as the queries take them.
type batchColumns struct {
	MaxSize         pgtype.Int4
	MaxInterval     pgtype.Interval
	GroupKey        pgtype.Text
	GroupMaxRuns    pgtype.Int4
	BroadcastOutput bool
}

func batchOf(b *BatchOpts) batchColumns {
	if b == nil {
		return batchColumns{}
	}

	return batchColumns{
		MaxSize:         pgtype.Int4{Int32: b.MaxSize, Valid: true},
		MaxInterval:     nullInterval(b.MaxInterval),
		GroupKey:        nullTextPtr(b.GroupKey),
		GroupMaxRuns:    nullInt4(b.GroupMaxRuns),
		BroadcastOutput: b.BroadcastOutput,
	}
}

// idempotencyColumns are the idempotency_* columns of a root row as the queries take them.
type idempotencyColumns struct {
	KeyExpression pgtype.Text
	KeyTTL        pgtype.Interval
	Method        sqlcv2.NullV2IdempotencyMethod
}

func idempotencyOf(i *IdempotencyOpts) idempotencyColumns {
	if i == nil {
		return idempotencyColumns{}
	}

	return idempotencyColumns{
		KeyExpression: nullText(i.KeyExpression),
		KeyTTL:        nullInterval(i.KeyTTL),
		Method:        sqlcv2.NullV2IdempotencyMethod{V2IdempotencyMethod: i.Method, Valid: true},
	}
}

// batchResults is what every :batchexec query returns.
type batchResults interface {
	Exec(func(int, error))
	Close() error
}

// execBatch runs a pipelined batch to the end and returns its first failure.
func execBatch(br batchResults) error {
	var err error

	br.Exec(func(_ int, execErr error) {
		if err == nil {
			err = execErr
		}
	})

	if closeErr := br.Close(); err == nil {
		err = closeErr
	}

	return err
}

// policies reads the version's concurrency strategies and rate limits onto the config.
func (r *configRepository) policies(ctx context.Context, db sqlcv2.DBTX, cfg *TaskConfig) error {
	concurrency, err := r.queries.ListTaskVersionConcurrency(ctx, db, cfg.ID)

	if err != nil {
		return fmt.Errorf("could not read the concurrency strategies of %s: %w", cfg.Name, err)
	}

	for _, c := range concurrency {
		cc := ConcurrencyConfig{
			StrategyID: ConcurrencyStrategyID(cfg.ID, c.Position, textPtr(c.SharedStrategyName)),
			Strategy:   c.Strategy,
			Expression: c.Expression,
			MaxRuns:    c.MaxRuns,
		}

		if c.MaxRunsExpression != "" {
			cc.MaxRunsExpression = &c.MaxRunsExpression
		}

		cfg.Concurrency = append(cfg.Concurrency, cc)
	}

	conditions, err := r.queries.ListTaskVersionWaitConditions(ctx, db, cfg.ID)

	if err != nil {
		return fmt.Errorf("could not read the conditions of %s: %w", cfg.Name, err)
	}

	cfg.Conditions = enumerables.Map(conditions, waitConditionOpts)

	labels, err := r.queries.ListTaskVersionDesiredWorkerLabels(ctx, db, cfg.ID)

	if err != nil {
		return fmt.Errorf("could not read the desired worker labels of %s: %w", cfg.Name, err)
	}

	cfg.DesiredLabels = enumerables.Map(labels, desiredLabel)

	limits, err := r.queries.ListTaskVersionRateLimits(ctx, db, cfg.ID)

	if err != nil {
		return fmt.Errorf("could not read the rate limits of %s: %w", cfg.Name, err)
	}

	for _, l := range limits {
		cfg.RateLimits = append(cfg.RateLimits, RateLimitOpts{
			Key:                l.Key,
			KeyExpression:      textPtr(l.KeyExpression),
			Units:              l.Units,
			UnitsExpression:    textPtr(l.UnitsExpression),
			LimitValue:         int4Ptr(l.LimitValue),
			LimitExpression:    textPtr(l.LimitExpression),
			Duration:           textPtr(l.Duration),
			DurationExpression: textPtr(l.DurationExpression),
		})
	}

	return nil
}

func textPtr(t pgtype.Text) *string {
	if !t.Valid {
		return nil
	}

	return &t.String
}

func int4Ptr(i pgtype.Int4) *int32 {
	if !i.Valid {
		return nil
	}

	return &i.Int32
}

func fromRow(row *sqlcv2.V2TaskVersion) *TaskConfig {
	cfg := &TaskConfig{
		ID: row.ID, Name: row.Name, Kind: row.Kind, Version: row.Version, ActionID: row.ActionID.String,
		Priority: row.DefaultPriority, ScheduleTimeout: fromInterval(row.ScheduleTimeout), ExecutionTimeout: fromInterval(row.ExecutionTimeout), Sticky: row.Sticky,
		Retries: row.Retries, MaxReassignments: int4Ptr(row.MaxReassignments),
	}

	if row.RetryBackoffFactor.Valid {
		cfg.RetryBackoffFactor = &row.RetryBackoffFactor.Float64
	}

	if row.RetryMaxBackoff.Valid {
		maxBackoff := fromInterval(row.RetryMaxBackoff)
		cfg.RetryMaxBackoff = &maxBackoff
	}

	if row.IdempotencyKeyExpression.Valid {
		cfg.Idempotency = &IdempotencyOpts{KeyExpression: row.IdempotencyKeyExpression.String, Method: row.IdempotencyMethod.V2IdempotencyMethod}

		if row.IdempotencyKeyTtl.Valid {
			ttl := fromInterval(row.IdempotencyKeyTtl)
			cfg.Idempotency.KeyTTL = &ttl
		}
	}

	// a DAG run is a durable task of its DAG's action, which the DAG operator holds
	if row.Kind == sqlcv2.V2TaskVersionKindDAG && row.ParentTaskVersionID == nil {
		cfg.ActionID = repository.DAGOrchestratorActionId(row.Name)
	}

	return cfg
}

func (r *configRepository) PutTaskConfig(ctx context.Context, tenantID uuid.UUID, namespace string, opts PutTaskConfigOpts) (*TaskConfig, error) {
	tx, err := r.pool.Begin(ctx)

	if err != nil {
		return nil, err
	}

	defer tx.Rollback(context.Background()) // nolint: errcheck

	err = r.queries.LockTaskVersionName(ctx, tx, sqlcv2.LockTaskVersionNameParams{TenantID: tenantID.String(), Namespace: namespace, Name: opts.Name})

	if err != nil {
		return nil, err
	}

	// an absent list has to delete the definition's trigger rows, which a NULL array would not
	if opts.EventTriggers == nil {
		opts.EventTriggers = []string{}
	}

	latest, err := r.queries.GetLatestTaskVersion(ctx, tx, sqlcv2.GetLatestTaskVersionParams{TenantID: tenantID, Namespace: namespace, Name: opts.Name})

	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}

		latest = nil
	}

	existing := latest

	if opts.Version != nil {
		existing, err = r.queries.GetTaskVersion(ctx, tx, sqlcv2.GetTaskVersionParams{TenantID: tenantID, Namespace: namespace, Name: opts.Name, Version: *opts.Version})

		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}

			existing = nil
		}
	}

	// shared strategies are the namespace's, not the version's: the latest declaration wins even when
	// the version itself is unchanged, and the upserts take their row locks in name order so two
	// registrations declaring the same strategies cannot deadlock
	shared := slices.Clone(opts.SharedStrategies)

	slices.SortStableFunc(shared, func(a, b SharedConcurrencyStrategyOpts) int { return strings.Compare(a.Name, b.Name) })

	for i, strategy := range shared {
		if i > 0 && shared[i-1].Name == strategy.Name {
			continue
		}

		topicID, err := uuid.NewV7()

		if err != nil {
			return nil, err
		}

		// the topic is kept when the strategy exists already
		err = r.queries.UpsertConcurrencyStrategy(ctx, tx, sqlcv2.UpsertConcurrencyStrategyParams{
			TenantID: tenantID, Namespace: namespace, TopicID: topicID, Name: strategy.Name, Strategy: strategy.Strategy, Expression: strategy.Expression,
			MaxRuns: strategy.MaxRuns, MaxRunsExpression: nullTextPtr(strategy.MaxRunsExpression),
		})

		if err != nil {
			return nil, fmt.Errorf("could not write concurrency strategy %s: %w", strategy.Name, err)
		}
	}

	if existing != nil && existing.Checksum == opts.Checksum {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}

		r.invalidate()

		return fromRow(existing), nil
	}

	id := uuid.New()

	version := defaultVersion

	// paused is the definition's pause state, copied onto the rows this registration creates
	paused := &sqlcv2.V2TaskVersion{}

	if latest != nil {
		paused = latest
	}

	if existing != nil {
		id, version, paused = existing.ID, existing.Version, existing
	} else if opts.Version != nil {
		version = *opts.Version
	}

	// steps go first: the root row's on_failure_task_version_id is a step row's id
	ids, err := r.putSteps(ctx, tx, tenantID, namespace, id, version, paused, opts)

	if err != nil {
		return nil, err
	}

	var onFailureID *uuid.UUID

	if opts.OnFailure != nil {
		onFailure := ids[opts.OnFailure.ReadableID]
		onFailureID = &onFailure
	}

	batch, idempotency := batchOf(opts.Batch), idempotencyOf(opts.Idempotency)

	var row *sqlcv2.V2TaskVersion

	if existing == nil {
		err = r.queries.ClearTaskVersionLatest(ctx, tx, sqlcv2.ClearTaskVersionLatestParams{TenantID: tenantID, Namespace: namespace, Name: opts.Name})

		if err != nil {
			return nil, err
		}

		row, err = r.queries.InsertTaskVersion(ctx, tx, sqlcv2.InsertTaskVersionParams{
			ID:                       id,
			TenantID:                 tenantID,
			Namespace:                namespace,
			Name:                     opts.Name,
			Kind:                     opts.Kind,
			Version:                  version,
			Checksum:                 opts.Checksum,
			ActionID:                 nullText(opts.ActionID),
			ScheduleTimeout:          interval(opts.ScheduleTimeout),
			ExecutionTimeout:         interval(opts.ExecutionTimeout),
			Retries:                  opts.Retries,
			MaxReassignments:         nullInt4(opts.MaxReassignments),
			RetryBackoffFactor:       nullFloat8(opts.RetryBackoffFactor),
			RetryMaxBackoff:          nullInterval(opts.RetryMaxBackoff),
			DefaultPriority:          opts.DefaultPriority,
			Sticky:                   opts.Sticky,
			BatchMaxSize:             batch.MaxSize,
			BatchMaxInterval:         batch.MaxInterval,
			BatchGroupKey:            batch.GroupKey,
			BatchGroupMaxRuns:        batch.GroupMaxRuns,
			BatchBroadcastOutput:     batch.BroadcastOutput,
			IdempotencyKeyExpression: idempotency.KeyExpression,
			IdempotencyKeyTtl:        idempotency.KeyTTL,
			IdempotencyMethod:        idempotency.Method,
			OnFailureTaskVersionID:   onFailureID,
			EventTriggers:            opts.EventTriggers,
			InputSchema:              opts.InputSchema,
			PausedAt:                 paused.PausedAt,
			PausedCronBehavior:       paused.PausedCronBehavior,
			PausedScheduledBehavior:  paused.PausedScheduledBehavior,
			PausedQueueTtl:           paused.PausedQueueTtl,
		})
	} else {
		row, err = r.queries.UpdateTaskVersion(ctx, tx, sqlcv2.UpdateTaskVersionParams{
			ID:                       id,
			Kind:                     opts.Kind,
			Checksum:                 opts.Checksum,
			ActionID:                 nullText(opts.ActionID),
			ScheduleTimeout:          interval(opts.ScheduleTimeout),
			ExecutionTimeout:         interval(opts.ExecutionTimeout),
			Retries:                  opts.Retries,
			MaxReassignments:         nullInt4(opts.MaxReassignments),
			RetryBackoffFactor:       nullFloat8(opts.RetryBackoffFactor),
			RetryMaxBackoff:          nullInterval(opts.RetryMaxBackoff),
			DefaultPriority:          opts.DefaultPriority,
			Sticky:                   opts.Sticky,
			BatchMaxSize:             batch.MaxSize,
			BatchMaxInterval:         batch.MaxInterval,
			BatchGroupKey:            batch.GroupKey,
			BatchGroupMaxRuns:        batch.GroupMaxRuns,
			BatchBroadcastOutput:     batch.BroadcastOutput,
			IdempotencyKeyExpression: idempotency.KeyExpression,
			IdempotencyKeyTtl:        idempotency.KeyTTL,
			IdempotencyMethod:        idempotency.Method,
			OnFailureTaskVersionID:   onFailureID,
			EventTriggers:            opts.EventTriggers,
			InputSchema:              opts.InputSchema,
		})
	}

	if err != nil {
		return nil, fmt.Errorf("could not write task version %s: %w", opts.Name, err)
	}

	if err := r.putPolicies(ctx, tx, row.ID, opts.TaskConfigOpts); err != nil {
		return nil, fmt.Errorf("could not write the policies of task version %s: %w", opts.Name, err)
	}

	// event triggers follow the latest version
	if row.IsLatest {
		err = r.queries.ReplaceEventTriggers(ctx, tx, sqlcv2.ReplaceEventTriggersParams{
			TenantID: tenantID, Namespace: namespace, Name: opts.Name, TaskVersionID: row.ID, EventKeys: opts.EventTriggers,
		})

		if err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	r.invalidate()

	cfg := fromRow(row)

	if err := r.policies(ctx, r.pool, cfg); err != nil {
		return nil, err
	}

	return cfg, nil
}

// putSteps upserts the version row's step rows by readable id with their policies, tombstones the
// ones no longer in the DAG, replaces the DAG's step-parent rows and returns the step ids by readable
// id.
func (r *configRepository) putSteps(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, namespace string, rootID uuid.UUID, version string, paused *sqlcv2.V2TaskVersion, opts PutTaskConfigOpts) (map[string]uuid.UUID, error) {
	steps := opts.Steps

	if opts.OnFailure != nil {
		steps = append(slices.Clone(steps), *opts.OnFailure)
	}

	ids := make(map[string]uuid.UUID, len(steps))
	readableIDs := make([]string, 0, len(steps))

	for _, step := range steps {
		batch := batchOf(step.Batch)

		row, err := r.queries.UpsertStepVersion(ctx, tx, sqlcv2.UpsertStepVersionParams{
			ID:                      uuid.New(),
			TenantID:                tenantID,
			Namespace:               namespace,
			Name:                    opts.Name + "/" + step.ReadableID,
			Kind:                    step.Kind,
			ParentTaskVersionID:     rootID,
			StepReadableID:          step.ReadableID,
			Version:                 version,
			Checksum:                opts.Checksum,
			ActionID:                step.ActionID,
			ScheduleTimeout:         interval(step.ScheduleTimeout),
			ExecutionTimeout:        interval(step.ExecutionTimeout),
			Retries:                 step.Retries,
			MaxReassignments:        nullInt4(step.MaxReassignments),
			RetryBackoffFactor:      nullFloat8(step.RetryBackoffFactor),
			RetryMaxBackoff:         nullInterval(step.RetryMaxBackoff),
			DefaultPriority:         opts.DefaultPriority,
			Sticky:                  opts.Sticky,
			BatchMaxSize:            batch.MaxSize,
			BatchMaxInterval:        batch.MaxInterval,
			BatchGroupKey:           batch.GroupKey,
			BatchGroupMaxRuns:       batch.GroupMaxRuns,
			BatchBroadcastOutput:    batch.BroadcastOutput,
			PausedAt:                paused.PausedAt,
			PausedCronBehavior:      paused.PausedCronBehavior,
			PausedScheduledBehavior: paused.PausedScheduledBehavior,
			PausedQueueTtl:          paused.PausedQueueTtl,
		})

		if err != nil {
			return nil, fmt.Errorf("could not write step version %s: %w", step.ReadableID, err)
		}

		if err := r.putPolicies(ctx, tx, row, step.TaskConfigOpts); err != nil {
			return nil, fmt.Errorf("could not write the policies of step version %s: %w", step.ReadableID, err)
		}

		ids[step.ReadableID] = row
		readableIDs = append(readableIDs, step.ReadableID)
	}

	err := r.queries.TombstoneMissingSteps(ctx, tx, sqlcv2.TombstoneMissingStepsParams{ParentTaskVersionID: rootID, StepReadableIds: readableIDs})

	if err != nil {
		return nil, err
	}

	// a definition re-registered as a single task keeps no edges
	if err := r.queries.DeleteTaskVersionStepParents(ctx, tx, rootID); err != nil {
		return nil, err
	}

	if opts.Kind != sqlcv2.V2TaskVersionKindDAG {
		return ids, nil
	}

	// the namespace's DAG runs are run by its DAG operator, which every engine process hosts
	err = r.queries.EnsureOperator(ctx, tx, sqlcv2.EnsureOperatorParams{
		TenantID:       tenantID,
		Namespace:      namespace,
		Name:           DAGOperatorName,
		Kind:           sqlcv2.V2OperatorKindDAG,
		LeasingManager: sqlcv2.V2OperatorLeasingManagerDISPATCHER,
	})

	if err != nil {
		return nil, fmt.Errorf("could not create the DAG operator of %s: %w", namespace, err)
	}

	parents := make([]sqlcv2.InsertTaskVersionStepParentParams, 0, len(opts.Steps))

	for _, step := range opts.Steps {
		for _, parent := range step.Parents {
			parentID, ok := ids[parent]

			if !ok {
				return nil, fmt.Errorf("step %s has unknown parent %s", step.ReadableID, parent)
			}

			parents = append(parents, sqlcv2.InsertTaskVersionStepParentParams{TaskVersionID: rootID, StepTaskVersionID: ids[step.ReadableID], ParentStepTaskVersionID: parentID})
		}
	}

	if err := execBatch(r.queries.InsertTaskVersionStepParent(ctx, tx, parents)); err != nil {
		return nil, fmt.Errorf("could not write the step parents of %s: %w", opts.Name, err)
	}

	return ids, nil
}

// putPolicies replaces the policy rows of one version row (concurrency, rate limits, desired worker
// labels, slot requests, wait conditions) with the ones in opts: delete, then insert.
func (r *configRepository) putPolicies(ctx context.Context, tx pgx.Tx, id uuid.UUID, opts TaskConfigOpts) error {
	deletes := []func(context.Context, sqlcv2.DBTX, uuid.UUID) error{
		r.queries.DeleteTaskVersionConcurrency,
		r.queries.DeleteTaskVersionRateLimits,
		r.queries.DeleteTaskVersionDesiredWorkerLabels,
		r.queries.DeleteTaskVersionSlotRequests,
		r.queries.DeleteTaskVersionWaitConditions,
	}

	for _, del := range deletes {
		if err := del(ctx, tx, id); err != nil {
			return err
		}
	}

	concurrency := make([]sqlcv2.InsertTaskVersionConcurrencyParams, len(opts.Concurrency))

	for i, c := range opts.Concurrency {
		concurrency[i] = sqlcv2.InsertTaskVersionConcurrencyParams{
			TaskVersionID:      id,
			Position:           int16(i), // nolint: gosec
			Expression:         nullText(c.Expression),
			MaxRuns:            nullInt4(c.MaxRuns),
			MaxRunsExpression:  nullTextPtr(c.MaxRunsExpression),
			SharedStrategyName: nullTextPtr(c.SharedStrategyName),
		}

		if c.Strategy != nil {
			concurrency[i].Strategy = sqlcv2.NullV2ConcurrencyLimitStrategy{V2ConcurrencyLimitStrategy: *c.Strategy, Valid: true}
		}
	}

	if err := execBatch(r.queries.InsertTaskVersionConcurrency(ctx, tx, concurrency)); err != nil {
		return err
	}

	rateLimits := make([]sqlcv2.InsertTaskVersionRateLimitParams, len(opts.RateLimits))

	for i, l := range opts.RateLimits {
		rateLimits[i] = sqlcv2.InsertTaskVersionRateLimitParams{
			TaskVersionID:      id,
			Key:                l.Key,
			KeyExpression:      nullTextPtr(l.KeyExpression),
			Units:              l.Units,
			UnitsExpression:    nullTextPtr(l.UnitsExpression),
			LimitValue:         nullInt4(l.LimitValue),
			LimitExpression:    nullTextPtr(l.LimitExpression),
			Duration:           nullTextPtr(l.Duration),
			DurationExpression: nullTextPtr(l.DurationExpression),
		}
	}

	if err := execBatch(r.queries.InsertTaskVersionRateLimit(ctx, tx, rateLimits)); err != nil {
		return err
	}

	labels := make([]sqlcv2.InsertTaskVersionDesiredWorkerLabelParams, len(opts.DesiredWorkerLabels))

	for i, l := range opts.DesiredWorkerLabels {
		labels[i] = sqlcv2.InsertTaskVersionDesiredWorkerLabelParams{
			TaskVersionID: id,
			Key:           l.Key,
			StrValue:      nullTextPtr(l.StrValue),
			IntValue:      nullInt4(l.IntValue),
			Required:      l.Required,
			Comparator:    l.Comparator,
			Weight:        l.Weight,
		}
	}

	if err := execBatch(r.queries.InsertTaskVersionDesiredWorkerLabel(ctx, tx, labels)); err != nil {
		return err
	}

	slots := make([]sqlcv2.InsertTaskVersionSlotRequestParams, 0, len(opts.SlotRequests))

	for slotType, units := range opts.SlotRequests {
		slots = append(slots, sqlcv2.InsertTaskVersionSlotRequestParams{TaskVersionID: id, SlotType: slotType, Units: units})
	}

	if err := execBatch(r.queries.InsertTaskVersionSlotRequest(ctx, tx, slots)); err != nil {
		return err
	}

	conditions := make([]sqlcv2.InsertTaskVersionWaitConditionParams, len(opts.WaitConditions))

	for i, c := range opts.WaitConditions {
		conditions[i] = sqlcv2.InsertTaskVersionWaitConditionParams{
			TaskVersionID:    id,
			Position:         int16(i), // nolint: gosec
			Kind:             c.Kind,
			ReadableDataKey:  c.ReadableDataKey,
			Action:           c.Action,
			OrGroupID:        c.OrGroupID,
			Expression:       nullTextPtr(c.Expression),
			SleepDuration:    nullInterval(c.SleepDuration),
			EventKey:         nullTextPtr(c.EventKey),
			ParentReadableID: nullTextPtr(c.ParentReadableID),
		}
	}

	return execBatch(r.queries.InsertTaskVersionWaitCondition(ctx, tx, conditions))
}

func (r *configRepository) GetLatest(ctx context.Context, tenantID uuid.UUID, namespace, name string) (*TaskConfig, error) {
	key := configCacheKey(tenantID, namespace, name)

	if configs, ok := r.cached(r.byName, key); ok {
		return configs[0], nil
	}

	row, err := r.queries.GetLatestTaskVersion(ctx, r.pool, sqlcv2.GetLatestTaskVersionParams{TenantID: tenantID, Namespace: namespace, Name: name})

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("task %q is not registered in namespace %q: %w", name, namespace, err)
		}

		return nil, err
	}

	cfg, err := r.load(ctx, r.pool, row)

	if err != nil {
		return nil, err
	}

	r.remember(r.byName, key, []*TaskConfig{cfg})

	return cfg, nil
}

func (r *configRepository) Get(ctx context.Context, id uuid.UUID) (*TaskConfig, error) {
	return r.getIn(ctx, r.pool, id)
}

// getIn is Get reading through db: a transaction that needs a config reads it itself, as one
// waiting on a second connection of the pool can starve it.
func (r *configRepository) getIn(ctx context.Context, db sqlcv2.DBTX, id uuid.UUID) (*TaskConfig, error) {
	key := id.String()

	if configs, ok := r.cached(r.byID, key); ok {
		return configs[0], nil
	}

	row, err := r.queries.GetTaskVersionByID(ctx, db, id)

	if err != nil {
		return nil, err
	}

	cfg, err := r.load(ctx, db, row)

	if err != nil {
		return nil, err
	}

	r.remember(r.byID, key, []*TaskConfig{cfg})

	return cfg, nil
}

// load is a version row with its policies and, for a DAG, its steps.
func (r *configRepository) load(ctx context.Context, db sqlcv2.DBTX, row *sqlcv2.V2TaskVersion) (*TaskConfig, error) {
	cfg := fromRow(row)

	if err := r.policies(ctx, db, cfg); err != nil {
		return nil, err
	}

	if cfg.Kind != sqlcv2.V2TaskVersionKindDAG {
		return cfg, nil
	}

	rows, err := r.queries.ListStepVersions(ctx, db, cfg.ID)

	if err != nil {
		return nil, fmt.Errorf("could not read the steps of %s: %w", cfg.Name, err)
	}

	edges, err := r.queries.ListTaskVersionStepParents(ctx, db, cfg.ID)

	if err != nil {
		return nil, fmt.Errorf("could not read the step parents of %s: %w", cfg.Name, err)
	}

	byID := make(map[uuid.UUID]*TaskConfig, len(rows))

	for _, stepRow := range rows {
		step := fromRow(stepRow)
		step.StepReadableID = stepRow.StepReadableID.String

		if err := r.policies(ctx, db, step); err != nil {
			return nil, err
		}

		byID[step.ID] = step

		if row.OnFailureTaskVersionID != nil && *row.OnFailureTaskVersionID == step.ID {
			cfg.OnFailure = step
		} else {
			cfg.Steps = append(cfg.Steps, step)
		}
	}

	for _, e := range edges {
		step, okStep := byID[e.StepTaskVersionID]
		parent, okParent := byID[e.ParentStepTaskVersionID]

		if okStep && okParent {
			step.Parents = append(step.Parents, parent.StepReadableID)
		}
	}

	return cfg, nil
}

func (r *configRepository) ListForEventKey(ctx context.Context, tenantID uuid.UUID, namespace, eventKey string) ([]*TaskConfig, error) {
	key := configCacheKey(tenantID, namespace, eventKey)

	if configs, ok := r.cached(r.byEvent, key); ok {
		return configs, nil
	}

	rows, err := r.queries.ListTaskVersionsForEventKey(ctx, r.pool, sqlcv2.ListTaskVersionsForEventKeyParams{TenantID: tenantID, Namespace: namespace, EventKey: eventKey})

	if err != nil {
		return nil, err
	}

	configs := make([]*TaskConfig, len(rows))

	for i, row := range rows {
		cfg, err := r.load(ctx, r.pool, row)

		if err != nil {
			return nil, err
		}

		configs[i] = cfg
	}

	r.remember(r.byEvent, key, configs)

	return configs, nil
}

func waitConditionOpts(c *sqlcv2.ListTaskVersionWaitConditionsRow) WaitConditionOpts {
	cond := WaitConditionOpts{
		Kind:             c.Kind,
		ReadableDataKey:  c.ReadableDataKey,
		Action:           c.Action,
		OrGroupID:        c.OrGroupID,
		Expression:       textPtr(c.Expression),
		EventKey:         textPtr(c.EventKey),
		ParentReadableID: textPtr(c.ParentReadableID),
	}

	if c.SleepDuration.Valid {
		d := fromInterval(c.SleepDuration)
		cond.SleepDuration = &d
	}

	return cond
}

func desiredLabel(l *sqlcv2.ListTaskVersionDesiredWorkerLabelsRow) DesiredLabel {
	return DesiredLabel{
		Key:        l.Key,
		StrValue:   textPtr(l.StrValue),
		IntValue:   int4Ptr(l.IntValue),
		Required:   l.Required,
		Weight:     l.Weight,
		Comparator: string(l.Comparator),
	}
}
