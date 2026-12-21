//go:build !e2e && !load && !rampup && !integration

package ingestcheck

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/v2/v2test"
)

// The benchmarks time one ingestion command each, one caller at a time, against a private
// Postgres: a regression check for the write batches, not a capacity number. Everything a command
// needs is created before the timer starts, and commits do not wait for the disk. Compare
// two commits with benchstat:
//
//	go test ./pkg/repository/v2/ingestcheck/ -run '^$' -bench . -count 10 | tee new.txt
//	benchstat old.txt new.txt

func benchDriver(b *testing.B) (context.Context, Driver) {
	b.Helper()

	ctx := context.Background()
	d, err := newViewControllerDriver(ctx, v2test.NewAsyncCommit(b), uuid.Must(uuid.NewV7()))

	if err != nil {
		b.Fatal(err)
	}

	for _, def := range []TaskDef{{Name: "plain", EventKey: "plain"}, {Name: "parent", Durable: true, EventKey: "parent"}, {Name: "child"}} {
		if err := d.RegisterTask(ctx, def); err != nil {
			b.Fatal(err)
		}
	}

	return ctx, d
}

// benchTasks creates n plain tasks and assigns them.
func benchTasks(ctx context.Context, b *testing.B, d Driver, n int) []uuid.UUID {
	b.Helper()

	tasks := make([]uuid.UUID, n)

	for i := range tasks {
		pushed, err := d.PushEvent(ctx, "plain", []byte(`{}`), nil)

		if err != nil {
			b.Fatal(err)
		}

		tasks[i] = pushed.Tasks[0]

		if err := d.Assign(ctx, tasks[i]); err != nil {
			b.Fatal(err)
		}
	}

	return tasks
}

// benchParent creates a durable parent, assigned and started.
func benchParent(ctx context.Context, b *testing.B, d Driver) uuid.UUID {
	b.Helper()

	pushed, err := d.PushEvent(ctx, "parent", []byte(`{}`), nil)

	if err != nil {
		b.Fatal(err)
	}

	parent := pushed.Tasks[0]

	if err := d.Assign(ctx, parent); err != nil {
		b.Fatal(err)
	}

	if err := d.Start(ctx, parent); err != nil {
		b.Fatal(err)
	}

	return parent
}

// BenchmarkPush: an event that creates one task.
func BenchmarkPush(b *testing.B) {
	ctx, d := benchDriver(b)

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		if _, err := d.PushEvent(ctx, "plain", []byte(`{}`), nil); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkStart: a start report.
func BenchmarkStart(b *testing.B) {
	ctx, d := benchDriver(b)
	tasks := benchTasks(ctx, b, d, b.N)

	b.ResetTimer()

	for _, task := range tasks {
		if err := d.Start(ctx, task); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkComplete: a final report on a started task.
func BenchmarkComplete(b *testing.B) {
	ctx, d := benchDriver(b)
	tasks := benchTasks(ctx, b, d, b.N)

	for _, task := range tasks {
		if err := d.Start(ctx, task); err != nil {
			b.Fatal(err)
		}
	}

	b.ResetTimer()

	for _, task := range tasks {
		if _, err := d.Complete(ctx, task, []byte(`{}`)); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkCompleteCarryingStart: a final report whose batch also records the held start, which
// is how a short task ends.
func BenchmarkCompleteCarryingStart(b *testing.B) {
	ctx, d := benchDriver(b)
	tasks := benchTasks(ctx, b, d, b.N)
	at := time.Now()

	b.ResetTimer()

	for _, task := range tasks {
		if _, err := d.CompleteCarryingStart(ctx, task, at, []byte(`{}`)); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSpawn: a durable task spawning one child.
func BenchmarkSpawn(b *testing.B) {
	ctx, d := benchDriver(b)
	parent := benchParent(ctx, b, d)

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		if _, err := d.Spawn(ctx, parent, "child", []byte(`{}`)); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkCompleteChild: a child's final report, which satisfies its parent's entry in the same
// batch.
func BenchmarkCompleteChild(b *testing.B) {
	ctx, d := benchDriver(b)
	parent := benchParent(ctx, b, d)
	children := make([]uuid.UUID, b.N)

	for i := range children {
		spawned, err := d.Spawn(ctx, parent, "child", []byte(`{}`))

		if err != nil {
			b.Fatal(err)
		}

		children[i] = spawned.TaskID

		if err := d.Assign(ctx, children[i]); err != nil {
			b.Fatal(err)
		}

		if err := d.Start(ctx, children[i]); err != nil {
			b.Fatal(err)
		}
	}

	b.ResetTimer()

	for _, child := range children {
		if _, err := d.Complete(ctx, child, []byte(`{}`)); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkHeartbeat: a worker's heartbeat, the most frequent write of all.
func BenchmarkHeartbeat(b *testing.B) {
	ctx, d := benchDriver(b)
	worker, err := d.RegisterWorker(ctx, "worker")

	if err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		if err := d.Heartbeat(ctx, worker); err != nil {
			b.Fatal(err)
		}
	}
}
