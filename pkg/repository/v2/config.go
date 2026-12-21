package v2

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// TaskConfig is the part of a v2_task_version row the hot path uses.
type TaskConfig struct {
	ID      uuid.UUID
	Name    string
	Version string
	// ActionID is the worker action the task runs as
	ActionID string
	// Durable: the task keeps a durable log.
	Durable         bool
	Priority        int32
	ScheduleTimeout time.Duration
	// RequiresAuth: a sandbox can trigger the task
	RequiresAuth bool
}

// IsDurable: the task keeps a durable log.
func (c *TaskConfig) IsDurable() bool {
	return c.Durable
}

// BatchOpts are the batch_* columns of a row; nil means the task is not batched.
type BatchOpts struct {
	MaxSize         int32
	MaxInterval     *time.Duration
	GroupKey        *string
	GroupMaxRuns    *int32
	BroadcastOutput bool
}

// IdempotencyOpts are the idempotency_* columns of a root row.
type IdempotencyOpts struct {
	KeyExpression string
	KeyTTL        *time.Duration
	Method        sqlcv2.V2IdempotencyMethod
}

// TaskConfigOpts are the execution columns of one row.
type TaskConfigOpts struct {
	ActionID           string
	IsDurable          bool
	ScheduleTimeout    time.Duration
	ExecutionTimeout   time.Duration
	Retries            int32
	RetryBackoffFactor *float64
	RetryMaxBackoff    *time.Duration
	Batch              *BatchOpts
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
	RequiresAuth    bool
	Idempotency     *IdempotencyOpts
	TaskConfigOpts
}

type ConfigRepository interface {
	// PutTaskConfig registers a version of a definition: the row of the named version, or of the
	// latest one when no version is named, is overwritten in place; a version that does not exist
	// yet is inserted and becomes the latest. Nothing is written when the checksum is the row's
	// current one.
	PutTaskConfig(ctx context.Context, tenantID uuid.UUID, namespace string, opts PutTaskConfigOpts) (*TaskConfig, error)
	GetLatest(ctx context.Context, tenantID uuid.UUID, namespace, name string) (*TaskConfig, error)
	Get(ctx context.Context, id uuid.UUID) (*TaskConfig, error)
}

type configRepository struct {
	*sharedRepository
}

func newConfigRepository(shared *sharedRepository) ConfigRepository {
	return &configRepository{sharedRepository: shared}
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

func fromRow(row *sqlcv2.V2TaskVersion) *TaskConfig {
	return &TaskConfig{
		ID: row.ID, Name: row.Name, Version: row.Version, ActionID: row.ActionID, Durable: row.IsDurable,
		Priority: row.DefaultPriority, ScheduleTimeout: fromInterval(row.ScheduleTimeout), RequiresAuth: row.RequiresAuth,
	}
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

	if existing != nil && existing.Checksum == opts.Checksum {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}

		return fromRow(existing), nil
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
		RequiresAuth:    opts.RequiresAuth,
		Idempotency:     opts.Idempotency,
		TaskConfigOpts:  opts.TaskConfigOpts,
	}

	row, err := r.writeVersion(ctx, tx, tenantID, namespace, version, existing, paused, root)

	if err != nil {
		return nil, fmt.Errorf("could not write task version %s: %w", opts.Name, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	return fromRow(row), nil
}

// versionColumns are the columns of one v2_task_version row a registration writes.
type versionColumns struct {
	Name            string
	Checksum        string
	DefaultPriority int32
	Sticky          sqlcv2.V2StickyStrategy
	EventTriggers   []string
	InputSchema     []byte
	RequiresAuth    bool
	Idempotency     *IdempotencyOpts
	TaskConfigOpts
}

// writeVersion overwrites existing in place when there is one, else clears the name's latest flag
// and inserts the version as the new latest.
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
			RequiresAuth:             cols.RequiresAuth,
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
			RequiresAuth:             cols.RequiresAuth,
		})
	}

	if err != nil {
		return nil, err
	}

	return row, nil
}

func (r *configRepository) GetLatest(ctx context.Context, tenantID uuid.UUID, namespace, name string) (*TaskConfig, error) {
	row, err := r.queries.GetLatestTaskVersion(ctx, r.pool, sqlcv2.GetLatestTaskVersionParams{TenantID: tenantID, Namespace: namespace, Name: name})

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("task %q is not registered in namespace %q: %w", name, namespace, err)
		}

		return nil, err
	}

	return fromRow(row), nil
}

func (r *configRepository) Get(ctx context.Context, id uuid.UUID) (*TaskConfig, error) {
	row, err := r.queries.GetTaskVersionByID(ctx, r.pool, id)

	if err != nil {
		return nil, err
	}

	return fromRow(row), nil
}
