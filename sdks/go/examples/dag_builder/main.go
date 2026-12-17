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

type Company struct {
	Employees int `json:"employees"`
}

type CustomerHistory struct {
	PreviousDeals int `json:"previous_deals"`
}

type SentMessage struct {
	Message string `json:"message"`
}

type CrmRecord struct {
	Email string `json:"email"`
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
	CustomerId string           `json:"customer_id"`
	Steps      []StepDefinition `json:"steps"`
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

	return client.NewDynamicDag("lead-routing-"+definition.CustomerId, tasks)
}

// !!

func main() {
	client, err := hatchet.NewClient()
	if err != nil {
		log.Fatalf("failed to create hatchet client: %v", err)
	}

	// > Define the step library
	lookUpCompany := client.NewStandaloneTask("look-up-company",
		func(ctx hatchet.Context, input LeadInput) (Company, error) {
			if strings.HasSuffix(input.Email, "@bigco.com") {
				return Company{Employees: 5000}, nil
			}

			return Company{Employees: 10}, nil
		},
	)

	checkCrm := client.NewStandaloneTask("check-crm",
		func(ctx hatchet.Context, input LeadInput) (CustomerHistory, error) {
			if strings.HasSuffix(input.Email, "@smallco.com") {
				return CustomerHistory{PreviousDeals: 2}, nil
			}

			return CustomerHistory{}, nil
		},
	)

	notifySales := client.NewStandaloneTask("notify-sales",
		func(ctx hatchet.Context, input LeadInput) (SentMessage, error) {
			return SentMessage{Message: "New lead: " + input.Email}, nil
		},
	)

	sendWelcomeEmail := client.NewStandaloneTask("send-welcome-email",
		func(ctx hatchet.Context, input LeadInput) (SentMessage, error) {
			return SentMessage{Message: fmt.Sprintf("Welcome, %s!", input.Email)}, nil
		},
	)

	sendFollowUpEmail := client.NewStandaloneTask("send-follow-up-email",
		func(ctx hatchet.Context, input LeadInput) (SentMessage, error) {
			return SentMessage{Message: fmt.Sprintf("Any questions, %s?", input.Email)}, nil
		},
	)

	updateCrm := client.NewStandaloneTask("update-crm",
		func(ctx hatchet.Context, input LeadInput) (CrmRecord, error) {
			return CrmRecord{Email: input.Email}, nil
		},
	)

	steps := []*hatchet.StandaloneTask{lookUpCompany, checkCrm, notifySales, sendWelcomeEmail, sendFollowUpEmail, updateCrm}

	stepLibrary := map[string]*hatchet.StandaloneTask{}
	for _, step := range steps {
		stepLibrary[step.GetTaskName()] = step
	}
	// !!

	// > Register the step library
	worker, err := client.NewWorker("dag-builder-worker",
		hatchet.WithWorkflows(lookUpCompany, checkCrm, notifySales, sendWelcomeEmail, sendFollowUpEmail, updateCrm),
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

	// > Define the first customer's workflow
	acmeDefinition := DagDefinition{
		CustomerId: "acme",
		Steps: []StepDefinition{
			{Task: lookUpCompany.GetTaskName()},
			{
				Task:   notifySales.GetTaskName(),
				After:  []string{lookUpCompany.GetTaskName()},
				SkipIf: &SkipIf{Step: lookUpCompany.GetTaskName(), Field: "employees", Operator: "<", Value: 1000},
			},
			{
				Task:   sendWelcomeEmail.GetTaskName(),
				After:  []string{lookUpCompany.GetTaskName()},
				SkipIf: &SkipIf{Step: lookUpCompany.GetTaskName(), Field: "employees", Operator: ">=", Value: 1000},
			},
			{Task: updateCrm.GetTaskName(), After: []string{notifySales.GetTaskName(), sendWelcomeEmail.GetTaskName()}},
		},
	}
	// !!

	// > Define the second customer's workflow
	globexDefinition := DagDefinition{
		CustomerId: "globex",
		Steps: []StepDefinition{
			{Task: sendWelcomeEmail.GetTaskName()},
			{Task: sendFollowUpEmail.GetTaskName(), After: []string{sendWelcomeEmail.GetTaskName()}, DelaySeconds: 2},
			{Task: checkCrm.GetTaskName()},
			{
				Task:   notifySales.GetTaskName(),
				After:  []string{checkCrm.GetTaskName()},
				SkipIf: &SkipIf{Step: checkCrm.GetTaskName(), Field: "previous_deals", Operator: "<", Value: 1},
			},
		},
	}
	// !!

	// > Create a DAG when a customer saves
	savedDags := map[string][]byte{}

	for _, definition := range []DagDefinition{acmeDefinition, globexDefinition} {
		dag, err := buildDag(client, stepLibrary, definition)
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

		savedDags[definition.CustomerId] = savedDag
	}
	// !!

	// > Run a customer's DAG
	routeLead := func(customerId string, lead LeadInput) (*hatchet.WorkflowResult, error) {
		dag, err := client.DynamicDags().FromJSON(savedDags[customerId], steps)
		if err != nil {
			return nil, err
		}

		return dag.Run(ctx, lead)
	}

	lead := LeadInput{Email: "ada@bigco.com"}

	for _, customerId := range []string{"acme", "globex"} {
		result, err := routeLead(customerId, lead)
		if err != nil {
			log.Fatalf("failed to route lead: %v", err)
		}

		var notifySalesOutput map[string]any
		if err := result.TaskOutput(notifySales.GetTaskName()).Into(&notifySalesOutput); err != nil {
			log.Fatalf("failed to decode task output: %v", err)
		}

		fmt.Println(customerId, notifySalesOutput)
	}
	// !!

	if err := stopWorker(); err != nil {
		log.Fatalf("failed to stop worker: %v", err)
	}
}
