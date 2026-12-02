//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func bp(parent, next, firstNode int64) *sqlcv1.ListDurableEventLogBranchPointsRow {
	return &sqlcv1.ListDurableEventLogBranchPointsRow{ParentBranchID: parent, NextBranchID: next, FirstNodeIDInNewBranch: firstNode}
}

func TestDurableBranchPath(t *testing.T) {
	const open = int64(math.MaxInt64)

	tests := []struct {
		name     string
		branchId int64
		latest   int64
		points   []*sqlcv1.ListDurableEventLogBranchPointsRow
		want     []durableBranchSegment
		wantErr  bool
	}{
		{
			name:     "no replays",
			branchId: 1, latest: 1,
			want: []durableBranchSegment{{1, 0, open}},
		},
		{
			name:     "one replay",
			branchId: 2, latest: 2,
			points: []*sqlcv1.ListDurableEventLogBranchPointsRow{bp(1, 2, 8)},
			want:   []durableBranchSegment{{1, 0, 8}, {2, 8, open}},
		},
		{
			name:     "abandoned branch keeps its own nodes",
			branchId: 1, latest: 2,
			points: []*sqlcv1.ListDurableEventLogBranchPointsRow{bp(1, 2, 8)},
			want:   []durableBranchSegment{{1, 0, open}},
		},
		{
			name:     "replayed twice from the same node",
			branchId: 3, latest: 3,
			points: []*sqlcv1.ListDurableEventLogBranchPointsRow{bp(1, 2, 8), bp(2, 3, 8)},
			want:   []durableBranchSegment{{1, 0, 8}, {2, 8, 8}, {3, 8, open}},
		},
		{
			name:     "sibling branches off the root",
			branchId: 3, latest: 3,
			points: []*sqlcv1.ListDurableEventLogBranchPointsRow{bp(1, 2, 8), bp(1, 3, 4)},
			want:   []durableBranchSegment{{1, 0, 4}, {3, 4, open}},
		},
		{
			name:     "unknown branch",
			branchId: 4, latest: 3,
			wantErr: true,
		},
		{
			name:     "cycle",
			branchId: 2, latest: 3,
			points:  []*sqlcv1.ListDurableEventLogBranchPointsRow{bp(3, 2, 5), bp(2, 3, 4)},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := durableBranchPath(tt.branchId, tt.latest, tt.points)
			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// The stages query must pick the same entry for every node as the engine does on replay.
func TestDurableBranchPathMatchesResolveBranchForNode(t *testing.T) {
	points := []*sqlcv1.ListDurableEventLogBranchPointsRow{bp(1, 2, 8), bp(2, 3, 8), bp(3, 4, 12), bp(1, 5, 3), bp(4, 6, 2)}

	byNext := make(map[int64]*sqlcv1.V1DurableEventLogBranchPoint, len(points))
	for _, p := range points {
		byNext[p.NextBranchID] = &sqlcv1.V1DurableEventLogBranchPoint{
			ParentBranchID:         p.ParentBranchID,
			NextBranchID:           p.NextBranchID,
			FirstNodeIDInNewBranch: p.FirstNodeIDInNewBranch,
		}
	}

	for branch := int64(1); branch <= 6; branch++ {
		path, err := durableBranchPath(branch, 6, points)
		require.NoError(t, err)

		for node := int64(1); node <= 20; node++ {
			var owners []int64
			for _, seg := range path {
				if node >= seg.fromNodeId && node < seg.toNodeId {
					owners = append(owners, seg.branchId)
				}
			}

			require.Len(t, owners, 1, "branch %d node %d", branch, node)
			assert.Equal(t, resolveBranchForNode(node, branch, byNext), owners[0], "branch %d node %d", branch, node)
		}
	}
}
