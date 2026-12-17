package v2

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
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
	ID      uuid.UUID
	Name    string
	Version string
	// ActionID is the worker action the task runs as; a DAG's is its orchestrator's, which the
	// namespace's DAG operator holds (repository.DAGOrchestratorActionId)
	ActionID string
	// Durable: the task keeps a durable log; DAGs are durable. Which slot it takes is Slots.
	Durable         bool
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

	// DAG only (a version with a v2_dag_version row): the steps in registration order, the
	// on-failure step apart. Each is the step's definition (its own v2_task_version row) with
	// StepReadableID and Parents set from the DAG's v2_dag_step row.
	Steps     []*TaskConfig
	OnFailure *TaskConfig
	// steps only: the step's name within its DAG, and the readable ids of the steps it waits for
	StepReadableID string
	Parents        []string
	// Slots is what the task needs free on its worker to run: units by slot type, the version's
	// v2_task_version_slot_request rows. Never empty for a registered version (DefaultSlots fills
	// it when a client sends none).
	Slots map[string]int32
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

// IsDurable: the task keeps a durable log; a DAG run is one, its log holds its steps.
func (c *TaskConfig) IsDurable() bool {
	return c.Durable
}

// IsDAG: the version has a DAG shape, which the DAG operator runs.
func (c *TaskConfig) IsDAG() bool {
	return len(c.Steps) > 0 || c.OnFailure != nil
}

// SlotType is the slot type a task takes by convention when it requests none: durable for a
// durable task, default otherwise.
func (c *TaskConfig) SlotType() string {
	if c.IsDurable() {
		return SlotTypeDurable
	}

	return SlotTypeDefault
}

// DefaultSlots is the slot request of a task that declares none: one unit of the durable slot type
// for a durable task, one of the default type otherwise, which is what every SDK sends in that case.
func DefaultSlots(durable bool) map[string]int32 {
	if durable {
		return map[string]int32{SlotTypeDurable: 1}
	}

	return map[string]int32{SlotTypeDefault: 1}
}

// effectiveSlotRequests is the slot rows a registration writes for a task: what it requested, or
// DefaultSlots when it requested nothing. A request of no units is refused here and by the
// table's CHECK.
func effectiveSlotRequests(opts TaskConfigOpts) (map[string]int32, error) {
	if len(opts.SlotRequests) == 0 {
		return DefaultSlots(opts.IsDurable), nil
	}

	for slotType, units := range opts.SlotRequests {
		if slotType == "" {
			return nil, errors.New("a slot request has no slot type")
		}

		if units <= 0 {
			return nil, fmt.Errorf("slot request %q must be a positive number of units, got %d", slotType, units)
		}
	}

	return opts.SlotRequests, nil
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
// DAG step's, or the defaults a DAG carries. Concurrency and WaitConditions are in position order.
type TaskConfigOpts struct {
	ActionID            string // empty for a DAG, whose action is its orchestrator's
	IsDurable           bool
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

// StepOpts is one step of a DAG; Parents are the readable ids of the steps it waits for. The step
// is registered as a definition of its own, named "<dag>/<readable id>" under the DAG's version.
type StepOpts struct {
	ReadableID string
	Parents    []string
	TaskConfigOpts
}

type PutTaskConfigOpts struct {
	Name string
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
	// Steps and OnFailure make the definition a DAG: they are registered as definitions of their
	// own and the DAG's shape is written for the operator; empty for a single task.
	Steps     []StepOpts
	OnFailure *StepOpts
}

// IsDAG: the registration has steps, so the definition is run by the DAG operator.
func (o *PutTaskConfigOpts) IsDAG() bool {
	return len(o.Steps) > 0 || o.OnFailure != nil
}

type ConfigRepository interface {
	// PutTaskConfig registers a version of a definition: the row of the named version, or of the
	// latest one when no version is named, is overwritten in place; a version that does not exist
	// yet is inserted and becomes the latest. A DAG's steps are written the same way as
	// definitions named "<dag>/<readable id>", the ones gone from the DAG are tombstoned, and the
	// DAG's shape rows are replaced; the policy rows of every row written are replaced. Nothing is
	// written when the checksum is the row's current one.
	PutTaskConfig(ctx context.Context, tenantID uuid.UUID, namespace string, opts PutTaskConfigOpts) (*TaskConfig, error)
	GetLatest(ctx context.Context, tenantID uuid.UUID, namespace, name string) (*TaskConfig, error)
	Get(ctx context.Context, id uuid.UUID) (*TaskConfig, error)
	// GetRow is a version's row as it is now, uncached; nil when no version has the id.
	GetRow(ctx context.Context, id uuid.UUID) (*sqlcv2.V2TaskVersion, error)
	SetDynamicDAG(ctx context.Context, versionID uuid.UUID, request []byte) error
	DynamicDAG(ctx context.Context, versionID uuid.UUID) ([]byte, error)
	NameTakenByOther(ctx context.Context, tenantID uuid.UUID, namespace, name string) (bool, error)
	ListForEventKey(ctx context.Context, tenantID uuid.UUID, namespace, eventKey string) ([]*TaskConfig, error)
	// DescribeVersions is what the OLAP writer projects of the given versions, by id; a version
	// that does not exist has no entry.
	DescribeVersions(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]*TaskVersionInfo, error)
	// ListLatest is the API's workflow list: the tenant's root definitions as their latest version,
	// newest first, name as a substring search, with the total before the page.
	ListLatest(ctx context.Context, tenantID uuid.UUID, name string, limit, offset int64) ([]*sqlcv2.V2TaskVersion, int64, error)
	// GetVersion is the version row by id alone (the populator learns the tenant from it), nil
	// when there is none.
	GetVersion(ctx context.Context, id uuid.UUID) (*sqlcv2.V2TaskVersion, error)
}

// TaskVersionInfo is the part of a v2_task_version row the OLAP projection needs.
type TaskVersionInfo struct {
	ID   uuid.UUID
	Name string
	// IsDAG: the version has a v2_dag_version row. IsStep: the version is a step definition of a
	// DAG (a v2_dag_step row names it); a run's own step flag is its TASK_CREATED header's
	// (TaskCreatedHeader.isStep), this is the fallback when the header is gone
	IsDAG            bool
	IsStep           bool
	IsDurable        bool
	ActionID         string
	ScheduleTimeout  time.Duration
	ExecutionTimeout time.Duration
	// Steps is how many step versions a DAG has
	Steps int32
	// readAt is when the OLAP writer's cache read the row (olapRepository.describeVersions)
	readAt time.Time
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

// policies reads the version's slot requests, concurrency strategies, conditions, desired labels
// and rate limits onto the config.
func (r *configRepository) policies(ctx context.Context, db sqlcv2.DBTX, cfg *TaskConfig) error {
	if err := r.slotRequests(ctx, db, cfg); err != nil {
		return err
	}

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
		ID: row.ID, Name: row.Name, Version: row.Version, ActionID: row.ActionID, Durable: row.IsDurable,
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

	return cfg
}

// slotRequests reads the version's slot rows onto the config.
func (r *configRepository) slotRequests(ctx context.Context, db sqlcv2.DBTX, cfg *TaskConfig) error {
	rows, err := r.queries.ListTaskVersionSlotRequests(ctx, db, cfg.ID)

	if err != nil {
		return fmt.Errorf("could not read the slot requests of %s: %w", cfg.Name, err)
	}

	cfg.Slots = make(map[string]int32, len(rows))

	for _, row := range rows {
		cfg.Slots[row.SlotType] = row.Units
	}

	return nil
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

	if opts.IsDAG() && opts.ActionID != "" {
		return nil, fmt.Errorf("a DAG has no action of its own (got %q): its action is its orchestrator's", opts.ActionID)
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

		return r.load(ctx, r.pool, existing)
	}

	version := defaultVersion

	// paused is the definition's pause state, copied onto the rows this registration creates
	paused := &sqlcv2.V2TaskVersion{}

	if latest != nil {
		paused = latest
	}

	if existing != nil {
		version, paused = existing.Version, existing
	} else if opts.Version != nil {
		version = *opts.Version
	}

	root := versionColumns{
		Name:            opts.Name,
		Checksum:        opts.Checksum,
		DefaultPriority: opts.DefaultPriority,
		Sticky:          opts.Sticky,
		EventTriggers:   opts.EventTriggers,
		InputSchema:     opts.InputSchema,
		Idempotency:     opts.Idempotency,
		TaskConfigOpts:  opts.TaskConfigOpts,
	}

	// a DAG is a durable task of its orchestrator's action, which the namespace's DAG operator holds
	if opts.IsDAG() {
		root.ActionID, root.IsDurable = repository.DAGOrchestratorActionId(opts.Name), true
	}

	row, err := r.writeVersion(ctx, tx, tenantID, namespace, version, existing, paused, root)

	if err != nil {
		return nil, fmt.Errorf("could not write task version %s: %w", opts.Name, err)
	}

	if err := r.putDAG(ctx, tx, tenantID, namespace, row.ID, version, paused, opts); err != nil {
		return nil, err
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

	return r.load(ctx, r.pool, row)
}

// versionColumns are the columns of one v2_task_version row a registration writes: a single
// task's, a DAG's, or a DAG step's (whose triggers, idempotency and schema are empty).
type versionColumns struct {
	Name            string
	Checksum        string
	DefaultPriority int32
	Sticky          sqlcv2.V2StickyStrategy
	EventTriggers   []string
	InputSchema     []byte
	Idempotency     *IdempotencyOpts
	TaskConfigOpts
}

// writeVersion overwrites existing in place when there is one, else clears the name's latest flag
// and inserts the version as the new latest; then replaces the row's policy rows.
func (r *configRepository) writeVersion(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, namespace, version string, existing, paused *sqlcv2.V2TaskVersion, cols versionColumns) (*sqlcv2.V2TaskVersion, error) {
	batch, idempotency := batchOf(cols.Batch), idempotencyOf(cols.Idempotency)

	if cols.EventTriggers == nil {
		cols.EventTriggers = []string{}
	}

	var (
		row *sqlcv2.V2TaskVersion
		err error
	)

	if existing == nil {
		err = r.queries.ClearTaskVersionLatest(ctx, tx, sqlcv2.ClearTaskVersionLatestParams{TenantID: tenantID, Namespace: namespace, Name: cols.Name})

		if err != nil {
			return nil, err
		}

		row, err = r.queries.InsertTaskVersion(ctx, tx, sqlcv2.InsertTaskVersionParams{
			ID:                       uuid.New(),
			TenantID:                 tenantID,
			Namespace:                namespace,
			Name:                     cols.Name,
			IsDurable:                cols.IsDurable,
			Version:                  version,
			Checksum:                 cols.Checksum,
			ActionID:                 cols.ActionID,
			ScheduleTimeout:          interval(cols.ScheduleTimeout),
			ExecutionTimeout:         interval(cols.ExecutionTimeout),
			Retries:                  cols.Retries,
			MaxReassignments:         nullInt4(cols.MaxReassignments),
			RetryBackoffFactor:       nullFloat8(cols.RetryBackoffFactor),
			RetryMaxBackoff:          nullInterval(cols.RetryMaxBackoff),
			DefaultPriority:          cols.DefaultPriority,
			Sticky:                   cols.Sticky,
			BatchMaxSize:             batch.MaxSize,
			BatchMaxInterval:         batch.MaxInterval,
			BatchGroupKey:            batch.GroupKey,
			BatchGroupMaxRuns:        batch.GroupMaxRuns,
			BatchBroadcastOutput:     batch.BroadcastOutput,
			IdempotencyKeyExpression: idempotency.KeyExpression,
			IdempotencyKeyTtl:        idempotency.KeyTTL,
			IdempotencyMethod:        idempotency.Method,
			EventTriggers:            cols.EventTriggers,
			InputSchema:              cols.InputSchema,
			PausedAt:                 paused.PausedAt,
			PausedCronBehavior:       paused.PausedCronBehavior,
			PausedScheduledBehavior:  paused.PausedScheduledBehavior,
			PausedQueueTtl:           paused.PausedQueueTtl,
		})
	} else {
		row, err = r.queries.UpdateTaskVersion(ctx, tx, sqlcv2.UpdateTaskVersionParams{
			ID:                       existing.ID,
			IsDurable:                cols.IsDurable,
			Checksum:                 cols.Checksum,
			ActionID:                 cols.ActionID,
			ScheduleTimeout:          interval(cols.ScheduleTimeout),
			ExecutionTimeout:         interval(cols.ExecutionTimeout),
			Retries:                  cols.Retries,
			MaxReassignments:         nullInt4(cols.MaxReassignments),
			RetryBackoffFactor:       nullFloat8(cols.RetryBackoffFactor),
			RetryMaxBackoff:          nullInterval(cols.RetryMaxBackoff),
			DefaultPriority:          cols.DefaultPriority,
			Sticky:                   cols.Sticky,
			BatchMaxSize:             batch.MaxSize,
			BatchMaxInterval:         batch.MaxInterval,
			BatchGroupKey:            batch.GroupKey,
			BatchGroupMaxRuns:        batch.GroupMaxRuns,
			BatchBroadcastOutput:     batch.BroadcastOutput,
			IdempotencyKeyExpression: idempotency.KeyExpression,
			IdempotencyKeyTtl:        idempotency.KeyTTL,
			IdempotencyMethod:        idempotency.Method,
			EventTriggers:            cols.EventTriggers,
			InputSchema:              cols.InputSchema,
		})
	}

	if err != nil {
		return nil, err
	}

	if err := r.putPolicies(ctx, tx, row.ID, cols.TaskConfigOpts); err != nil {
		return nil, fmt.Errorf("could not write the policies of %s: %w", cols.Name, err)
	}

	return row, nil
}

// StepDefinitionName is the name of the definition a DAG's step is registered as.
func StepDefinitionName(dagName, readableID string) string {
	return dagName + "/" + readableID
}

// putDAG writes the DAG side of a registration for the version row dagID: each step as a definition
// of its own under the same version (overwritten in place when it exists), the definitions of steps
// gone from the DAG tombstoned, and the shape rows replaced. A registration without steps removes
// the shape: the definition is a single task again.
func (r *configRepository) putDAG(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, namespace string, dagID uuid.UUID, version string, paused *sqlcv2.V2TaskVersion, opts PutTaskConfigOpts) error {
	steps := opts.Steps

	if opts.OnFailure != nil {
		steps = append(slices.Clone(steps), *opts.OnFailure)
	}

	// position is a smallint
	if len(steps) > math.MaxInt16+1 {
		return fmt.Errorf("a DAG has at most %d steps (got %d)", math.MaxInt16+1, len(steps))
	}

	readableIDs := make([]string, 0, len(steps))

	for _, step := range steps {
		readableIDs = append(readableIDs, step.ReadableID)
	}

	err := r.queries.TombstoneDAGStepDefinitions(ctx, tx, sqlcv2.TombstoneDAGStepDefinitionsParams{DagTaskVersionID: dagID, ReadableIds: readableIDs})

	if err != nil {
		return err
	}

	if err := r.queries.DeleteDAGSteps(ctx, tx, dagID); err != nil {
		return err
	}

	if !opts.IsDAG() {
		return r.queries.DeleteDAGVersion(ctx, tx, dagID)
	}

	rows := make([]sqlcv2.InsertDAGStepParams, 0, len(steps))

	for i, step := range steps {
		name := StepDefinitionName(opts.Name, step.ReadableID)

		existing, err := r.queries.GetTaskVersion(ctx, tx, sqlcv2.GetTaskVersionParams{TenantID: tenantID, Namespace: namespace, Name: name, Version: version})

		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}

			existing = nil
		}

		cols := versionColumns{Name: name, Checksum: opts.Checksum, DefaultPriority: opts.DefaultPriority, Sticky: opts.Sticky, TaskConfigOpts: step.TaskConfigOpts}

		row, err := r.writeVersion(ctx, tx, tenantID, namespace, version, existing, paused, cols)

		if err != nil {
			return fmt.Errorf("could not write step %s: %w", step.ReadableID, err)
		}

		parents := step.Parents

		if parents == nil {
			parents = []string{}
		}

		rows = append(rows, sqlcv2.InsertDAGStepParams{
			DagTaskVersionID:  dagID,
			ReadableID:        step.ReadableID,
			TaskVersionID:     row.ID,
			Position:          int16(i), // nolint: gosec
			ParentReadableIds: parents,
			IsOnFailure:       opts.OnFailure != nil && step.ReadableID == opts.OnFailure.ReadableID,
		})
	}

	if err := r.queries.UpsertDAGVersion(ctx, tx, sqlcv2.UpsertDAGVersionParams{TaskVersionID: dagID, TenantID: tenantID, Namespace: namespace}); err != nil {
		return fmt.Errorf("could not write the DAG of %s: %w", opts.Name, err)
	}

	if err := execBatch(r.queries.InsertDAGStep(ctx, tx, rows)); err != nil {
		return fmt.Errorf("could not write the steps of %s: %w", opts.Name, err)
	}

	// the namespace's DAG runs are run by its DAG operator, which every engine process hosts: an
	// INTERNAL row, leased through the dispatcher process
	err = r.queries.EnsureOperator(ctx, tx, sqlcv2.EnsureOperatorParams{
		TenantID:  tenantID,
		Namespace: namespace,
		Name:      DAGOperatorName,
		Kind:      sqlcv2.V2OperatorKindINTERNAL,
	})

	if err != nil {
		return fmt.Errorf("could not create the DAG operator of %s: %w", namespace, err)
	}

	return nil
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

	requested, err := effectiveSlotRequests(opts)

	if err != nil {
		return err
	}

	slots := make([]sqlcv2.InsertTaskVersionSlotRequestParams, 0, len(requested))

	for _, slotType := range slices.Sorted(maps.Keys(requested)) {
		slots = append(slots, sqlcv2.InsertTaskVersionSlotRequestParams{TaskVersionID: id, SlotType: slotType, Units: requested[slotType]})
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

func (r *configRepository) GetRow(ctx context.Context, id uuid.UUID) (*sqlcv2.V2TaskVersion, error) {
	row, err := r.queries.GetTaskVersionByID(ctx, r.pool, id)

	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}

	return row, err
}

// SetDynamicDAG marks a registered DAG version as dynamic, keeping the request it was created with.
func (r *configRepository) SetDynamicDAG(ctx context.Context, versionID uuid.UUID, request []byte) error {
	return r.queries.SetDynamicDAGRequest(ctx, r.pool, sqlcv2.SetDynamicDAGRequestParams{TaskVersionID: versionID, Request: request})
}

// DynamicDAG is the request a dynamic DAG version was created with, nil for a version that is no
// dynamic DAG.
func (r *configRepository) DynamicDAG(ctx context.Context, versionID uuid.UUID) ([]byte, error) {
	row, err := r.queries.GetDAGVersion(ctx, r.pool, versionID)

	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	return row.DynamicRequest, nil
}

// NameTakenByOther reports whether the name's latest version is anything but a dynamic DAG: a
// dynamic DAG may not take over another workflow's name.
func (r *configRepository) NameTakenByOther(ctx context.Context, tenantID uuid.UUID, namespace, name string) (bool, error) {
	row, err := r.queries.GetLatestDAGKind(ctx, r.pool, sqlcv2.GetLatestDAGKindParams{TenantID: tenantID, Namespace: namespace, Name: name})

	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	return !row.IsDynamic, nil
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

// load is a version row with its policies and, for a DAG, its steps: each step's definition, as
// Get reads it, with the step's place in the DAG set on a copy.
func (r *configRepository) load(ctx context.Context, db sqlcv2.DBTX, row *sqlcv2.V2TaskVersion) (*TaskConfig, error) {
	cfg := fromRow(row)

	if err := r.policies(ctx, db, cfg); err != nil {
		return nil, err
	}

	steps, err := r.queries.ListDAGSteps(ctx, db, cfg.ID)

	if err != nil {
		return nil, fmt.Errorf("could not read the steps of %s: %w", cfg.Name, err)
	}

	for _, s := range steps {
		def, err := r.getIn(ctx, db, s.TaskVersionID)

		if err != nil {
			return nil, fmt.Errorf("could not read step %s of %s: %w", s.ReadableID, cfg.Name, err)
		}

		step := *def
		step.StepReadableID, step.Parents = s.ReadableID, s.ParentReadableIds

		if s.IsOnFailure {
			cfg.OnFailure = &step
		} else {
			cfg.Steps = append(cfg.Steps, &step)
		}
	}

	return cfg, nil
}

func (r *configRepository) ListLatest(ctx context.Context, tenantID uuid.UUID, name string, limit, offset int64) ([]*sqlcv2.V2TaskVersion, int64, error) {
	params := sqlcv2.ListLatestTaskVersionsParams{TenantID: tenantID, RowLimit: limit, RowOffset: offset}

	if name != "" {
		params.Name = pgtype.Text{String: name, Valid: true}
	}

	rows, err := r.queries.ListLatestTaskVersions(ctx, r.pool, params)

	if err != nil {
		return nil, 0, fmt.Errorf("could not list task versions: %w", err)
	}

	out := make([]*sqlcv2.V2TaskVersion, 0, len(rows))
	var total int64

	// the total rides on the rows; an offset past the last row has none, so the first row is asked
	if len(rows) == 0 && offset > 0 {
		params.RowOffset, params.RowLimit = 0, 1

		if first, err := r.queries.ListLatestTaskVersions(ctx, r.pool, params); err != nil {
			return nil, 0, fmt.Errorf("could not count task versions: %w", err)
		} else if len(first) > 0 {
			total = first[0].Total
		}
	}

	for _, row := range rows {
		v := row.V2TaskVersion
		out = append(out, &v)
		total = row.Total
	}

	return out, total, nil
}

func (r *configRepository) GetVersion(ctx context.Context, id uuid.UUID) (*sqlcv2.V2TaskVersion, error) {
	row, err := r.queries.GetTaskVersionByID(ctx, r.pool, id)

	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}

	return row, err
}

func (r *configRepository) DescribeVersions(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]*TaskVersionInfo, error) {
	rows, err := r.queries.ListTaskVersionsByIDs(ctx, r.pool, ids)

	if err != nil {
		return nil, err
	}

	infos := make(map[uuid.UUID]*TaskVersionInfo, len(rows))

	for _, row := range rows {
		infos[row.ID] = taskVersionInfoOf(row)
	}

	return infos, nil
}

func taskVersionInfoOf(row *sqlcv2.ListTaskVersionsByIDsRow) *TaskVersionInfo {
	return &TaskVersionInfo{
		ID:               row.ID,
		Name:             row.Name,
		IsDAG:            row.IsDag,
		IsStep:           row.IsStep,
		IsDurable:        row.IsDurable,
		ActionID:         row.ActionID,
		ScheduleTimeout:  fromInterval(row.ScheduleTimeout),
		ExecutionTimeout: fromInterval(row.ExecutionTimeout),
		Steps:            row.Steps,
	}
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
