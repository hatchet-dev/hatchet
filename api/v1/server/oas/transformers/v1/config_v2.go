package transformers

import (
	"math"
	"strconv"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// The v1 response shapes of a v2 tenant's definitions and workers (05b-olap-core.md, REST reads).

// V1Pagination is the pagination block v1's workflow and worker lists compute: pages counted from
// one with the offset rounded up, and the next page not past the last.
func V1Pagination(total, limit, offset int64) gen.PaginationResponse {
	if limit <= 0 {
		limit = 1
	}

	totalPages := int64(math.Ceil(float64(total) / float64(limit)))
	currPage := 1 + int64(math.Ceil(float64(offset)/float64(limit)))
	nextPage := currPage + 1

	if currPage == totalPages {
		nextPage = currPage
	}

	return gen.PaginationResponse{NumPages: &totalPages, CurrentPage: &currPage, NextPage: &nextPage}
}

// V2TaskVersionToWorkflow renders a root v2_task_version row as v1's Workflow: the version row is
// the workflow (its id is the v0 workflow id at cutover, and the id runs carry as task_version_id),
// and its one listed version is itself.
func V2TaskVersionToWorkflow(v *sqlcv2.V2TaskVersion) gen.Workflow {
	meta := gen.APIResourceMeta{Id: v.ID.String(), CreatedAt: v.CreatedAt.Time, UpdatedAt: v.UpdatedAt.Time}
	isPaused := v.PausedAt.Valid
	events := make([]gen.WorkflowTriggerEventRef, 0, len(v.EventTriggers))

	for i := range v.EventTriggers {
		events = append(events, gen.WorkflowTriggerEventRef{EventKey: &v.EventTriggers[i]})
	}

	crons := []gen.WorkflowTriggerCronRef{}

	return gen.Workflow{
		Metadata: meta,
		Name:     v.Name,
		TenantId: v.TenantID.String(),
		IsPaused: &isPaused,
		Versions: &[]gen.WorkflowVersionMeta{{
			Metadata:   meta,
			WorkflowId: v.ID.String(),
			// the version row is rewritten in place by a registration (v1 appended a new version per
			// change): the one listed version is always the first
			Order:   1,
			Version: v.Version,
		}},
		Triggers: &gen.WorkflowTriggers{Events: &events, Crons: &crons},
	}
}

// V2WorkerToGen renders a v2 worker as v1's Worker. ACTIVE is UP on a live dispatcher process,
// PAUSED up but paused (as v1: a pause shows while the worker is live), everything else INACTIVE.
// The slot config carries the limits only: the units in use are the scheduler's in-memory state.
func V2WorkerToGen(w *repov2.WorkerRow) gen.Worker {
	status := gen.INACTIVE

	if w.Active && w.Paused {
		status = gen.PAUSED
	} else if w.Active {
		status = gen.ACTIVE
	}

	labels := make([]gen.WorkerLabel, 0, len(w.Labels))

	for _, l := range w.Labels {
		value := l.StrValue

		if l.IntValue != nil {
			s := strconv.Itoa(int(*l.IntValue))
			value = &s
		}

		labels = append(labels, gen.WorkerLabel{
			// as v1: labels have no id of their own in the API
			Metadata: gen.APIResourceMeta{Id: uuid.Nil.String(), CreatedAt: l.CreatedAt, UpdatedAt: l.UpdatedAt},
			Key:      l.Key,
			Value:    value,
		})
	}

	var slotConfig *map[string]gen.WorkerSlotConfig

	if len(w.Slots) > 0 {
		m := make(map[string]gen.WorkerSlotConfig, len(w.Slots))

		for slotType, limit := range w.Slots {
			m[slotType] = gen.WorkerSlotConfig{Limit: int(limit)}
		}

		slotConfig = &m
	}

	runtime := &gen.WorkerRuntimeInfo{
		SdkVersion:      &w.SDK.Version,
		LanguageVersion: &w.SDK.LanguageVersion,
		Os:              &w.SDK.OS,
	}

	if w.SDK.Language != "" {
		lang := gen.WorkerRuntimeSDKs(w.SDK.Language)

		// v1 spells the Go SDK GOLANG in the API and GO in the database
		if w.SDK.Language == string(sqlcv2.V2WorkerSdksGO) {
			lang = gen.GOLANG
		}

		runtime.Language = &lang
	}

	actions := w.Actions

	if actions == nil {
		actions = []string{}
	}

	return gen.Worker{
		Metadata:     gen.APIResourceMeta{Id: w.ID.String(), CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt},
		Name:         w.Name,
		Type:         enums.WorkerTypeSELFHOSTED,
		Status:       &status,
		DispatcherId: w.ProcessID,
		OperatorId:   w.OperatorID,
		SlotConfig:   slotConfig,
		RuntimeInfo:  runtime,
		Labels:       &labels,
		Actions:      &actions,
	}
}
