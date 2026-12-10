package v2

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/cel"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

var celParser = sync.OnceValue(cel.NewCELParser)

// policyInput is what a task's CEL expressions are evaluated over, decoded once and only when one
// of them needs it.
type policyInput struct {
	t  *CreateTaskOpts
	in cel.Input
}

func (p *policyInput) get() cel.Input {
	if p.in != nil {
		return p.in
	}

	input := map[string]any{}
	meta := map[string]any{}

	if len(p.t.Input) > 0 {
		_ = json.Unmarshal(p.t.Input, &input)
	}

	if len(p.t.AdditionalMetadata) > 0 {
		_ = json.Unmarshal(p.t.AdditionalMetadata, &meta)
	}

	p.in = cel.NewInput(cel.WithInput(input), cel.WithAdditionalMetadata(meta), cel.WithWorkflowRunID(p.t.RootTaskID))

	return p.in
}

func (p *policyInput) str(expr string) (string, error) {
	out, err := celParser().ParseAndEvalStepRun(expr, p.get())

	if err != nil {
		return "", fmt.Errorf("could not evaluate %q: %w", expr, err)
	}

	if out.String == nil {
		return "", fmt.Errorf("%q must evaluate to a string", expr)
	}

	return strings.TrimSpace(*out.String), nil
}

func (p *policyInput) int(expr string) (int32, error) {
	out, err := celParser().ParseAndEvalStepRun(expr, p.get())

	if err != nil {
		return 0, fmt.Errorf("could not evaluate %q: %w", expr, err)
	}

	if out.Int == nil {
		return 0, fmt.Errorf("%q must evaluate to an integer", expr)
	}

	if *out.Int < 0 {
		return 0, fmt.Errorf("%q must not be negative, got %d", expr, *out.Int)
	}

	return int32(*out.Int), nil //nolint:gosec
}

// evalPolicies evaluates the concurrency keys and rate limits of a task over its input, as they
// stay for the task's life.
func evalPolicies(t *CreateTaskOpts) ([]TaskConcurrency, []TaskRateLimit, error) {
	in := &policyInput{t: t}

	var concurrency []TaskConcurrency

	for _, c := range t.Config.Concurrency {
		key, err := in.str(c.Expression)

		if err != nil {
			return nil, nil, fmt.Errorf("concurrency key: %w", err)
		}

		maxRuns := c.MaxRuns

		if c.MaxRunsExpression != nil {
			if maxRuns, err = in.int(*c.MaxRunsExpression); err != nil {
				return nil, nil, fmt.Errorf("concurrency max runs: %w", err)
			}
		}

		concurrency = append(concurrency, TaskConcurrency{StrategyID: c.StrategyID, Key: key, Strategy: c.Strategy, MaxRuns: maxRuns})
	}

	var limits []TaskRateLimit

	for _, l := range t.Config.RateLimits {
		rl := TaskRateLimit{Key: l.Key, Units: l.Units, Limit: l.LimitValue}

		var err error

		if l.KeyExpression != nil {
			if rl.Key, err = in.str(*l.KeyExpression); err != nil {
				return nil, nil, fmt.Errorf("rate limit key: %w", err)
			}
		}

		if l.UnitsExpression != nil {
			if rl.Units, err = in.int(*l.UnitsExpression); err != nil {
				return nil, nil, fmt.Errorf("rate limit units: %w", err)
			}
		}

		if l.LimitExpression != nil {
			limit, err := in.int(*l.LimitExpression)

			if err != nil {
				return nil, nil, fmt.Errorf("rate limit value: %w", err)
			}

			rl.Limit = &limit
		}

		duration := l.Duration

		if l.DurationExpression != nil {
			d, err := in.str(*l.DurationExpression)

			if err != nil {
				return nil, nil, fmt.Errorf("rate limit duration: %w", err)
			}

			duration = &d
		}

		if rl.Limit != nil {
			// a limit without a duration counts per minute, as in v1
			rl.Window = time.Minute

			if duration != nil {
				if rl.Window, err = RateLimitWindow(*duration); err != nil {
					return nil, nil, err
				}
			}
		}

		limits = append(limits, rl)
	}

	return concurrency, limits, nil
}

// defineRateLimits writes the limits a task defines itself onto their keys' rows, right after the
// task's TASK_CREATED. The scheduler reads the same definitions from that event.
func (r *viewController) defineRateLimits(ctx context.Context, p *Pipeline, tenantID uuid.UUID, namespace string, place Placement, limits []TaskRateLimit) error {
	for _, l := range limits {
		if l.Limit == nil {
			continue
		}

		topicID, err := uuid.NewV7()

		if err != nil {
			return err
		}

		r.queries.UpsertRateLimitDefinition(ctx, p.DB(), []sqlcv2.UpsertRateLimitDefinitionParams{{
			TenantID:      tenantID,
			Namespace:     namespace,
			EventSequence: place.EventSequence,
			ChunkID:       place.ChunkID,
			Key:           l.Key,
			TopicID:       topicID,
			LimitValue:    *l.Limit,
			WindowSize:    interval(l.Window),
		}})
	}

	return nil
}

func concurrencyKeys(cs []TaskConcurrency) []string {
	if len(cs) == 0 {
		return nil
	}

	out := make([]string, len(cs))

	for i, c := range cs {
		out[i] = c.Key
	}

	return out
}

func concurrencyMaxRuns(cs []TaskConcurrency) []int32 {
	if len(cs) == 0 {
		return nil
	}

	out := make([]int32, len(cs))

	for i, c := range cs {
		out[i] = c.MaxRuns
	}

	return out
}

func rateLimitKeys(ls []TaskRateLimit) []string {
	if len(ls) == 0 {
		return nil
	}

	out := make([]string, len(ls))

	for i, l := range ls {
		out[i] = l.Key
	}

	return out
}

func rateLimitUnits(ls []TaskRateLimit) []int32 {
	if len(ls) == 0 {
		return nil
	}

	out := make([]int32, len(ls))

	for i, l := range ls {
		out[i] = l.Units
	}

	return out
}
