package v2

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// pollRepo answers polls from a script; it holds nothing else a reader uses.
type pollRepo struct {
	repov2.SchedulerRepository
	polls  [][]int64
	answer func(chunks []int64) (*repov2.PollResult, error)
}

func (p *pollRepo) PollNamespaces(_ context.Context, _ int16, chunks []int64, _ []repov2.NamespaceCursor, _ int32) (*repov2.PollResult, error) {
	p.polls = append(p.polls, chunks)
	return p.answer(chunks)
}

func TestDroppedChunkRefreshesTheChunkListInsteadOfFailingThePoll(t *testing.T) {
	r := newReader(100, []int64{1, 2})
	r.add(7, 0, 0)

	repo := &pollRepo{answer: func(chunks []int64) (*repov2.PollResult, error) {
		if len(chunks) > 0 && chunks[0] == 1 {
			return nil, fmt.Errorf("%w: chunk 1", repov2.ErrChunkGone)
		}

		return &repov2.PollResult{Chunks: []int64{2}, Rows: map[int64]*repov2.NamespaceRows{}}, nil
	}}
	all := func(int64) bool { return true }

	rows, err := r.poll(context.Background(), repo, 0, all)
	require.NoError(t, err)
	require.Empty(t, rows)

	_, err = r.poll(context.Background(), repo, 0, all)
	require.NoError(t, err)
	require.Equal(t, [][]int64{{1, 2}, nil}, repo.polls, "the poll after the drop reads no chunk and takes the current list")
	require.Equal(t, []int64{2}, r.chunks)
}
