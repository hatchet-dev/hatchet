//go:build e2e

package e2e

import (
	"fmt"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
)

// --- Dynamic DAG test tasks (mirrors sdks/python/examples/dynamic_dag/worker.py) ---

type DynamicDagInput struct {
	Name string `json:"name"`
}

type DynamicDagOutput struct {
	Message string `json:"message"`
}

var (
	testDynamicDagGreet   *hatchet.StandaloneTask
	testDynamicDagShout   *hatchet.StandaloneTask
	testDynamicDagSkipped *hatchet.StandaloneTask
)

func registerDynamicDagTasks(client *hatchet.Client) {
	testDynamicDagGreet = client.NewStandaloneTask("dynamic-dag-greet",
		func(ctx hatchet.Context, input DynamicDagInput) (DynamicDagOutput, error) {
			return DynamicDagOutput{Message: fmt.Sprintf("Hello, %s!", input.Name)}, nil
		},
	)

	testDynamicDagShout = client.NewStandaloneTask("dynamic-dag-shout",
		func(ctx hatchet.Context, input DynamicDagInput) (DynamicDagOutput, error) {
			if ctx.WasSkipped(testDynamicDagGreet) {
				return DynamicDagOutput{Message: strings.ToUpper(input.Name)}, nil
			}

			var greeting DynamicDagOutput
			if err := ctx.ParentOutput(testDynamicDagGreet, &greeting); err != nil {
				return DynamicDagOutput{}, err
			}

			return DynamicDagOutput{Message: strings.ToUpper(greeting.Message)}, nil
		},
	)

	testDynamicDagSkipped = client.NewStandaloneTask("dynamic-dag-skipped",
		func(ctx hatchet.Context, input DynamicDagInput) (DynamicDagOutput, error) {
			return DynamicDagOutput{Message: "should be skipped"}, nil
		},
	)
}
