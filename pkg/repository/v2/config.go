package v2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// DefaultNamespace is the namespace of every task until SDKs send one.
const DefaultNamespace = "default"

const (
	SlotTypeDefault = "default"
	SlotTypeDurable = "durable"
)

// TaskConfig is the part of a v2_task_config row the hot path uses.
type TaskConfig struct {
	ID              uuid.UUID
	Name            string
	Kind            sqlcv2.V2TaskConfigKind
	Version         string
	ActionID        string
	Priority        int32
	ScheduleTimeout time.Duration
	Revision        int64
}

func (c *TaskConfig) IsDurable() bool {
	return c.Kind == sqlcv2.V2TaskConfigKindDURABLETASK
}

func (c *TaskConfig) SlotType() string {
	if c.IsDurable() {
		return SlotTypeDurable
	}

	return SlotTypeDefault
}

// TaskConfigOpts are the execution columns of one row: a single task's, a DAG step's, or the
// defaults a DAG root carries. The jsonb columns are stored as the SDK sent them.
type TaskConfigOpts struct {
	ActionID            string // empty for a DAG root
	ScheduleTimeout     time.Duration
	ExecutionTimeout    time.Duration
	Retries             int32
	RetryBackoffFactor  *float64
	RetryMaxBackoff     *time.Duration
	Concurrency         []byte
	RateLimits          []byte
	DesiredWorkerLabels []byte
	SlotRequests        []byte
	Batch               []byte
	WaitConditions      []byte
}

// StepOpts is one step of a DAG; Parents are the readable ids of the steps it waits for.
type StepOpts struct {
	ReadableID string
	Kind       sqlcv2.V2TaskConfigKind
	Parents    []string
	TaskConfigOpts
}

type PutTaskConfigOpts struct {
	Name string
	Kind sqlcv2.V2TaskConfigKind
	// Version, normalized by NormalizeVersion, names the row to write; nil overwrites the latest.
	Version         *string
	Checksum        string
	DefaultPriority int32
	Sticky          sqlcv2.V2StickyStrategy
	EventTriggers   []string
	InputSchema     []byte
	Idempotency     []byte
	TaskConfigOpts
	// Steps and OnFailure are the child rows of a DAG; empty for a single task.
	Steps     []StepOpts
	OnFailure *StepOpts
}

// DAGShape is the dag_shape column: the DAG's step rows and how they depend on each other.
type DAGShape struct {
	Steps             []DAGStep  `json:"steps"`
	OnFailureConfigID *uuid.UUID `json:"on_failure_config_id"`
}

type DAGStep struct {
	ConfigID   uuid.UUID   `json:"config_id"`
	ReadableID string      `json:"readable_id"`
	Parents    []uuid.UUID `json:"parents"`
}

type ConfigRepository interface {
	// PutTaskConfig registers a version of a definition: the row of the named version, or of the
	// latest one when no version is named, is overwritten in place; a version that does not exist
	// yet is inserted and becomes the latest. Steps are upserted by readable id and tombstoned
	// when gone. Nothing is written when the checksum is the row's current one.
	PutTaskConfig(ctx context.Context, tenantID uuid.UUID, namespace string, opts PutTaskConfigOpts) (*TaskConfig, error)
	GetLatest(ctx context.Context, tenantID uuid.UUID, namespace, name string) (*TaskConfig, error)
	Get(ctx context.Context, id uuid.UUID) (*TaskConfig, error)
	ListForEventKey(ctx context.Context, tenantID uuid.UUID, namespace, eventKey string) ([]*TaskConfig, error)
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

func nullText(s string) pgtype.Text {
	return pgtype.Text{String: s, Valid: s != ""}
}

func fromInterval(i pgtype.Interval) time.Duration {
	return time.Duration(i.Microseconds)*time.Microsecond + time.Duration(i.Days)*24*time.Hour
}

func fromRow(row *sqlcv2.V2TaskConfig) *TaskConfig {
	return &TaskConfig{
		ID: row.ID, Name: row.Name, Kind: row.Kind, Version: row.Version, ActionID: row.ActionID.String,
		Priority: row.DefaultPriority, ScheduleTimeout: fromInterval(row.ScheduleTimeout), Revision: row.Revision,
	}
}

func (r *configRepository) PutTaskConfig(ctx context.Context, tenantID uuid.UUID, namespace string, opts PutTaskConfigOpts) (*TaskConfig, error) {
	tx, err := r.pool.Begin(ctx)

	if err != nil {
		return nil, err
	}

	defer tx.Rollback(context.Background()) // nolint: errcheck

	err = r.queries.LockTaskConfigName(ctx, tx, sqlcv2.LockTaskConfigNameParams{TenantID: tenantID.String(), Namespace: namespace, Name: opts.Name})

	if err != nil {
		return nil, err
	}

	// an absent list has to delete the definition's trigger rows, which a NULL array would not
	if opts.EventTriggers == nil {
		opts.EventTriggers = []string{}
	}

	latest, err := r.queries.GetLatestTaskConfig(ctx, tx, sqlcv2.GetLatestTaskConfigParams{TenantID: tenantID, Namespace: namespace, Name: opts.Name})

	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}

		latest = nil
	}

	existing := latest

	if opts.Version != nil {
		existing, err = r.queries.GetTaskConfigVersion(ctx, tx, sqlcv2.GetTaskConfigVersionParams{TenantID: tenantID, Namespace: namespace, Name: opts.Name, Version: *opts.Version})

		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}

			existing = nil
		}
	}

	if existing != nil && existing.Checksum == opts.Checksum {
		return fromRow(existing), nil
	}

	var id uuid.UUID

	version := defaultVersion

	// paused is the definition's pause state, copied onto the rows this registration creates
	paused := &sqlcv2.V2TaskConfig{}

	if latest != nil {
		paused = latest
	}

	if existing != nil {
		id, version, paused = existing.ID, existing.Version, existing
	} else {
		if id, err = uuid.NewV7(); err != nil {
			return nil, err
		}

		if opts.Version != nil {
			version = *opts.Version
		}
	}

	// steps go first: the root row's dag_shape names their ids
	dagShape, err := r.putSteps(ctx, tx, tenantID, namespace, id, version, paused, opts)

	if err != nil {
		return nil, err
	}

	var row *sqlcv2.V2TaskConfig

	if existing == nil {
		err = r.queries.ClearTaskConfigLatest(ctx, tx, sqlcv2.ClearTaskConfigLatestParams{TenantID: tenantID, Namespace: namespace, Name: opts.Name})

		if err != nil {
			return nil, err
		}

		row, err = r.queries.InsertTaskConfig(ctx, tx, sqlcv2.InsertTaskConfigParams{
			ID:                      id,
			TenantID:                tenantID,
			Namespace:               namespace,
			Name:                    opts.Name,
			Kind:                    opts.Kind,
			Version:                 version,
			Checksum:                opts.Checksum,
			ActionID:                nullText(opts.ActionID),
			ScheduleTimeout:         interval(opts.ScheduleTimeout),
			ExecutionTimeout:        interval(opts.ExecutionTimeout),
			Retries:                 opts.Retries,
			RetryBackoffFactor:      nullFloat8(opts.RetryBackoffFactor),
			RetryMaxBackoff:         nullInterval(opts.RetryMaxBackoff),
			DefaultPriority:         opts.DefaultPriority,
			Sticky:                  opts.Sticky,
			Concurrency:             opts.Concurrency,
			RateLimits:              opts.RateLimits,
			DesiredWorkerLabels:     opts.DesiredWorkerLabels,
			SlotRequests:            opts.SlotRequests,
			Batch:                   opts.Batch,
			WaitConditions:          opts.WaitConditions,
			DagShape:                dagShape,
			EventTriggers:           opts.EventTriggers,
			InputSchema:             opts.InputSchema,
			Idempotency:             opts.Idempotency,
			PausedAt:                paused.PausedAt,
			PausedCronBehavior:      paused.PausedCronBehavior,
			PausedScheduledBehavior: paused.PausedScheduledBehavior,
			PausedQueueTtl:          paused.PausedQueueTtl,
		})
	} else {
		row, err = r.queries.UpdateTaskConfig(ctx, tx, sqlcv2.UpdateTaskConfigParams{
			ID:                  id,
			Kind:                opts.Kind,
			Checksum:            opts.Checksum,
			ActionID:            nullText(opts.ActionID),
			ScheduleTimeout:     interval(opts.ScheduleTimeout),
			ExecutionTimeout:    interval(opts.ExecutionTimeout),
			Retries:             opts.Retries,
			RetryBackoffFactor:  nullFloat8(opts.RetryBackoffFactor),
			RetryMaxBackoff:     nullInterval(opts.RetryMaxBackoff),
			DefaultPriority:     opts.DefaultPriority,
			Sticky:              opts.Sticky,
			Concurrency:         opts.Concurrency,
			RateLimits:          opts.RateLimits,
			DesiredWorkerLabels: opts.DesiredWorkerLabels,
			SlotRequests:        opts.SlotRequests,
			Batch:               opts.Batch,
			WaitConditions:      opts.WaitConditions,
			DagShape:            dagShape,
			EventTriggers:       opts.EventTriggers,
			InputSchema:         opts.InputSchema,
			Idempotency:         opts.Idempotency,
		})
	}

	if err != nil {
		return nil, fmt.Errorf("could not write task config %s: %w", opts.Name, err)
	}

	// event triggers follow the latest version
	if row.IsLatest {
		err = r.queries.ReplaceEventTriggers(ctx, tx, sqlcv2.ReplaceEventTriggersParams{
			TenantID: tenantID, Namespace: namespace, Name: opts.Name, ConfigID: row.ID, EventKeys: opts.EventTriggers,
		})

		if err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	return fromRow(row), nil
}

// putSteps upserts the version row's step rows by readable id, tombstones the ones no longer in the
// DAG and returns the dag_shape column, nil for a single task.
func (r *configRepository) putSteps(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, namespace string, rootID uuid.UUID, version string, paused *sqlcv2.V2TaskConfig, opts PutTaskConfigOpts) ([]byte, error) {
	steps := opts.Steps

	if opts.OnFailure != nil {
		steps = append(slices.Clone(steps), *opts.OnFailure)
	}

	ids := make(map[string]uuid.UUID, len(steps))
	readableIDs := make([]string, 0, len(steps))

	for _, step := range steps {
		id, err := uuid.NewV7()

		if err != nil {
			return nil, err
		}

		row, err := r.queries.UpsertStepConfig(ctx, tx, sqlcv2.UpsertStepConfigParams{
			ID:                      id,
			TenantID:                tenantID,
			Namespace:               namespace,
			Name:                    opts.Name + "/" + step.ReadableID,
			Kind:                    step.Kind,
			ParentConfigID:          rootID,
			StepReadableID:          step.ReadableID,
			Version:                 version,
			Checksum:                opts.Checksum,
			ActionID:                step.ActionID,
			ScheduleTimeout:         interval(step.ScheduleTimeout),
			ExecutionTimeout:        interval(step.ExecutionTimeout),
			Retries:                 step.Retries,
			RetryBackoffFactor:      nullFloat8(step.RetryBackoffFactor),
			RetryMaxBackoff:         nullInterval(step.RetryMaxBackoff),
			DefaultPriority:         opts.DefaultPriority,
			Sticky:                  opts.Sticky,
			Concurrency:             step.Concurrency,
			RateLimits:              step.RateLimits,
			DesiredWorkerLabels:     step.DesiredWorkerLabels,
			SlotRequests:            step.SlotRequests,
			Batch:                   step.Batch,
			WaitConditions:          step.WaitConditions,
			PausedAt:                paused.PausedAt,
			PausedCronBehavior:      paused.PausedCronBehavior,
			PausedScheduledBehavior: paused.PausedScheduledBehavior,
			PausedQueueTtl:          paused.PausedQueueTtl,
		})

		if err != nil {
			return nil, fmt.Errorf("could not write step config %s: %w", step.ReadableID, err)
		}

		ids[step.ReadableID] = row
		readableIDs = append(readableIDs, step.ReadableID)
	}

	err := r.queries.TombstoneMissingSteps(ctx, tx, sqlcv2.TombstoneMissingStepsParams{ParentConfigID: rootID, StepReadableIds: readableIDs})

	if err != nil {
		return nil, err
	}

	if opts.Kind != sqlcv2.V2TaskConfigKindDAG {
		return nil, nil
	}

	shape := DAGShape{Steps: make([]DAGStep, len(opts.Steps))}

	for i, step := range opts.Steps {
		parents := make([]uuid.UUID, len(step.Parents))

		for j, parent := range step.Parents {
			parentID, ok := ids[parent]

			if !ok {
				return nil, fmt.Errorf("step %s has unknown parent %s", step.ReadableID, parent)
			}

			parents[j] = parentID
		}

		shape.Steps[i] = DAGStep{ConfigID: ids[step.ReadableID], ReadableID: step.ReadableID, Parents: parents}
	}

	if opts.OnFailure != nil {
		onFailureID := ids[opts.OnFailure.ReadableID]
		shape.OnFailureConfigID = &onFailureID
	}

	return json.Marshal(shape)
}

func (r *configRepository) GetLatest(ctx context.Context, tenantID uuid.UUID, namespace, name string) (*TaskConfig, error) {
	row, err := r.queries.GetLatestTaskConfig(ctx, r.pool, sqlcv2.GetLatestTaskConfigParams{TenantID: tenantID, Namespace: namespace, Name: name})

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("task %q is not registered in namespace %q: %w", name, namespace, err)
		}

		return nil, err
	}

	return fromRow(row), nil
}

func (r *configRepository) Get(ctx context.Context, id uuid.UUID) (*TaskConfig, error) {
	row, err := r.queries.GetTaskConfig(ctx, r.pool, id)

	if err != nil {
		return nil, err
	}

	return fromRow(row), nil
}

func (r *configRepository) ListForEventKey(ctx context.Context, tenantID uuid.UUID, namespace, eventKey string) ([]*TaskConfig, error) {
	rows, err := r.queries.ListTaskConfigsForEventKey(ctx, r.pool, sqlcv2.ListTaskConfigsForEventKeyParams{TenantID: tenantID, Namespace: namespace, EventKey: eventKey})

	if err != nil {
		return nil, err
	}

	configs := make([]*TaskConfig, len(rows))

	for i, row := range rows {
		configs[i] = fromRow(row)
	}

	return configs, nil
}
