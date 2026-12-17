package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
)

// > Define the models
type LeadInput struct {
	Email string `json:"email"`
}

type EnrichedLead struct {
	Employees int `json:"employees"`
}

type CustomerHistory struct {
	PreviousDeals int `json:"previous_deals"`
}

type LeadScore struct {
	Score int `json:"score"`
}

type SentMessage struct {
	Message string `json:"message"`
}

type CrmRecord struct {
	LastMessage string `json:"last_message"`
}

// !!

// > Define the definition format
type SkipIf struct {
	Step     string `json:"step"`
	Field    string `json:"field"`
	Operator string `json:"operator"`
	Value    int    `json:"value"`
}

type StepDefinition struct {
	Task         string   `json:"task"`
	After        []string `json:"after,omitempty"`
	DelaySeconds int      `json:"delay_seconds,omitempty"`
	SkipIf       *SkipIf  `json:"skip_if,omitempty"`
}

type DagDefinition struct {
	Id    string           `json:"id"`
	Steps []StepDefinition `json:"steps"`
}

// !!

// > Build a DAG from a definition
func buildDag(client *hatchet.Client, stepLibrary map[string]*hatchet.StandaloneTask, definition DagDefinition) (*hatchet.DynamicDag, error) {
	tasks := make([]hatchet.DynamicDagTask, len(definition.Steps))

	for i, step := range definition.Steps {
		task, ok := stepLibrary[step.Task]
		if !ok {
			return nil, fmt.Errorf("unknown step %q", step.Task)
		}

		parents := make([]*hatchet.StandaloneTask, len(step.After))
		for j, name := range step.After {
			parent, ok := stepLibrary[name]
			if !ok {
				return nil, fmt.Errorf("unknown step %q", name)
			}

			parents[j] = parent
		}

		tasks[i] = hatchet.DynamicDagTask{Task: task, Parents: parents}

		if step.DelaySeconds > 0 {
			tasks[i].WaitFor = hatchet.SleepCondition(time.Duration(step.DelaySeconds) * time.Second)
		}

		if step.SkipIf != nil {
			parent, ok := stepLibrary[step.SkipIf.Step]
			if !ok {
				return nil, fmt.Errorf("unknown step %q", step.SkipIf.Step)
			}

			tasks[i].SkipIf = hatchet.ParentCondition(
				parent,
				fmt.Sprintf("output.%s %s %d", step.SkipIf.Field, step.SkipIf.Operator, step.SkipIf.Value),
			)
		}
	}

	return client.NewDynamicDag("lead-routing-"+definition.Id, tasks)
}

// !!

func main() {
	client, err := hatchet.NewClient()
	if err != nil {
		log.Fatalf("failed to create hatchet client: %v", err)
	}

	// > Define the step library
	enrichLead := client.NewStandaloneTask("enrich-lead",
		func(ctx hatchet.Context, input LeadInput) (EnrichedLead, error) {
			if strings.HasSuffix(input.Email, "@bigco.com") {
				return EnrichedLead{Employees: 5000}, nil
			}

			return EnrichedLead{Employees: 10}, nil
		},
	)

	checkCrm := client.NewStandaloneTask("check-crm",
		func(ctx hatchet.Context, input LeadInput) (CustomerHistory, error) {
			if strings.HasSuffix(input.Email, "@bigco.com") {
				return CustomerHistory{PreviousDeals: 1}, nil
			}

			return CustomerHistory{}, nil
		},
	)

	scoreLead := client.NewStandaloneTask("score-lead",
		func(ctx hatchet.Context, input LeadInput) (LeadScore, error) {
			var enriched EnrichedLead
			if err := ctx.ParentOutput(enrichLead, &enriched); err != nil {
				return LeadScore{}, err
			}

			var history CustomerHistory
			if err := ctx.ParentOutput(checkCrm, &history); err != nil {
				return LeadScore{}, err
			}

			return LeadScore{Score: min(enriched.Employees/100+history.PreviousDeals*25, 100)}, nil
		},
	)

	notifySales := client.NewStandaloneTask("notify-sales",
		func(ctx hatchet.Context, input LeadInput) (SentMessage, error) {
			return SentMessage{Message: "New lead: " + input.Email}, nil
		},
	)

	sendFollowUp := client.NewStandaloneTask("send-follow-up",
		func(ctx hatchet.Context, input LeadInput) (SentMessage, error) {
			return SentMessage{Message: fmt.Sprintf("Do you have time for a call, %s?", input.Email)}, nil
		},
	)

	sendNurtureEmail := client.NewStandaloneTask("send-nurture-email",
		func(ctx hatchet.Context, input LeadInput) (SentMessage, error) {
			return SentMessage{Message: fmt.Sprintf("Welcome, %s!", input.Email)}, nil
		},
	)

	updateCrm := client.NewStandaloneTask("update-crm",
		func(ctx hatchet.Context, input LeadInput) (CrmRecord, error) {
			lastStep := sendFollowUp
			if ctx.WasSkipped(sendFollowUp) {
				lastStep = sendNurtureEmail
			}

			var sent SentMessage
			if err := ctx.ParentOutput(lastStep, &sent); err != nil {
				return CrmRecord{}, err
			}

			return CrmRecord{LastMessage: sent.Message}, nil
		},
	)

	steps := []*hatchet.StandaloneTask{enrichLead, checkCrm, scoreLead, notifySales, sendFollowUp, sendNurtureEmail, updateCrm}

	stepLibrary := map[string]*hatchet.StandaloneTask{}
	for _, step := range steps {
		stepLibrary[step.GetTaskName()] = step
	}
	// !!

	// > Register the step library
	worker, err := client.NewWorker("dag-builder-worker",
		hatchet.WithWorkflows(enrichLead, checkCrm, scoreLead, notifySales, sendFollowUp, sendNurtureEmail, updateCrm),
	)
	if err != nil {
		log.Fatalf("failed to create worker: %v", err)
	}

	stopWorker, err := worker.Start()
	if err != nil {
		log.Fatalf("failed to start worker: %v", err)
	}
	// !!

	ctx := context.Background()

	// > Write an example definition
	leadRoutingDefinition := DagDefinition{
		Id: "customer-123",
		Steps: []StepDefinition{
			{Task: enrichLead.GetTaskName()},
			{Task: checkCrm.GetTaskName()},
			{Task: scoreLead.GetTaskName(), After: []string{enrichLead.GetTaskName(), checkCrm.GetTaskName()}},
			{
				Task:   notifySales.GetTaskName(),
				After:  []string{scoreLead.GetTaskName()},
				SkipIf: &SkipIf{Step: scoreLead.GetTaskName(), Field: "score", Operator: "<", Value: 50},
			},
			{Task: sendFollowUp.GetTaskName(), After: []string{notifySales.GetTaskName()}, DelaySeconds: 2},
			{
				Task:   sendNurtureEmail.GetTaskName(),
				After:  []string{scoreLead.GetTaskName()},
				SkipIf: &SkipIf{Step: scoreLead.GetTaskName(), Field: "score", Operator: ">=", Value: 50},
			},
			{Task: updateCrm.GetTaskName(), After: []string{sendFollowUp.GetTaskName(), sendNurtureEmail.GetTaskName()}},
		},
	}

	// !!

	// > Create the DAG when a customer saves
	dag, err := buildDag(client, stepLibrary, leadRoutingDefinition)
	if err != nil {
		log.Fatalf("failed to build dag: %v", err)
	}

	created, err := dag.Create(ctx)
	if err != nil {
		log.Fatalf("failed to create dag: %v", err)
	}

	savedDag, err := created.ToJSON()
	if err != nil {
		log.Fatalf("failed to serialize dag: %v", err)
	}
	// !!

	// > Run the saved DAG
	rebuilt, err := client.DynamicDags().FromJSON(savedDag, steps)
	if err != nil {
		log.Fatalf("failed to rebuild dag: %v", err)
	}

	result, err := rebuilt.Run(ctx, LeadInput{Email: "ada@bigco.com"})
	if err != nil {
		log.Fatalf("failed to run dag: %v", err)
	}
	// !!

	updateCrmResult, err := rebuilt.GetTaskOutput(result, updateCrm)
	if err != nil {
		log.Fatalf("failed to get task output: %v", err)
	}

	var record CrmRecord
	if err := updateCrmResult.Into(&record); err != nil {
		log.Fatalf("failed to decode task output: %v", err)
	}

	fmt.Println(record.LastMessage)

	if err := stopWorker(); err != nil {
		log.Fatalf("failed to stop worker: %v", err)
	}
}
