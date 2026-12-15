package main

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/hatchet-dev/hatchet/pkg/cmdutils"
	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
)

// DynamicDagInput is the input every task in the dynamic DAG takes.
type DynamicDagInput struct {
	Name string `json:"name"`
}

// DynamicDagOutput is the output every task in the dynamic DAG returns.
type DynamicDagOutput struct {
	Message string `json:"message"`
}

func main() {
	client, err := hatchet.NewClient()
	if err != nil {
		log.Fatalf("failed to create hatchet client: %v", err)
	}

	// > Define standalone tasks
	greet := client.NewStandaloneTask("dynamic-dag-greet",
		func(ctx hatchet.Context, input DynamicDagInput) (DynamicDagOutput, error) {
			return DynamicDagOutput{Message: fmt.Sprintf("Hello, %s!", input.Name)}, nil
		},
	)

	shout := client.NewStandaloneTask("dynamic-dag-shout",
		func(ctx hatchet.Context, input DynamicDagInput) (DynamicDagOutput, error) {
			if ctx.WasSkipped(greet) {
				return DynamicDagOutput{Message: strings.ToUpper(input.Name)}, nil
			}

			var greeting DynamicDagOutput
			if err := ctx.ParentOutput(greet, &greeting); err != nil {
				return DynamicDagOutput{}, err
			}

			return DynamicDagOutput{Message: strings.ToUpper(greeting.Message)}, nil
		},
	)
	// !!

	skipped := client.NewStandaloneTask("dynamic-dag-skipped",
		func(ctx hatchet.Context, input DynamicDagInput) (DynamicDagOutput, error) {
			return DynamicDagOutput{Message: "should be skipped"}, nil
		},
	)

	worker, err := client.NewWorker("dynamic-dag-worker", hatchet.WithWorkflows(greet, shout, skipped))
	if err != nil {
		log.Fatalf("failed to create worker: %v", err)
	}

	interruptCtx, cancel := cmdutils.NewInterruptContext()
	defer cancel()

	go func() {
		if err := worker.StartBlocking(interruptCtx); err != nil {
			log.Fatalf("failed to start worker: %v", err)
		}
	}()

	ctx := context.Background()

	// > Build a dynamic DAG
	dag, err := client.NewDynamicDag("greeting-dag", []hatchet.DynamicDagTask{
		{Task: greet},
		{Task: shout, Parents: []*hatchet.StandaloneTask{greet}},
		{
			Task:    skipped,
			Parents: []*hatchet.StandaloneTask{greet},
			SkipIf:  hatchet.ParentCondition(greet, "output.message != ''"),
		},
	})
	if err != nil {
		log.Fatalf("failed to build dynamic dag: %v", err)
	}
	// !!

	// > Create the DAG
	created, err := dag.Create(ctx)
	if err != nil {
		log.Fatalf("failed to create dynamic dag: %v", err)
	}
	// !!

	// > Save and rebuild the DAG
	saved, err := created.ToJSON()
	if err != nil {
		log.Fatalf("failed to serialize dynamic dag: %v", err)
	}

	rebuilt, err := client.DynamicDags().FromJSON(saved, []*hatchet.StandaloneTask{greet, shout, skipped})
	if err != nil {
		log.Fatalf("failed to rebuild dynamic dag: %v", err)
	}
	// !!

	// > Run the DAG
	result, err := rebuilt.Run(ctx, DynamicDagInput{Name: "Hatchet"})
	if err != nil {
		log.Fatalf("failed to run dynamic dag: %v", err)
	}

	greetResult, err := rebuilt.GetTaskOutput(result, greet)
	if err != nil {
		log.Fatalf("failed to get task output: %v", err)
	}

	var greeting DynamicDagOutput
	if err := greetResult.Into(&greeting); err != nil {
		log.Fatalf("failed to decode task output: %v", err)
	}
	// !!

	fmt.Println(greeting.Message)

	<-interruptCtx.Done()
}
