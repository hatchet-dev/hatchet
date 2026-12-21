package handlers

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

type listShardUsersInput struct{}

// shardUser carries one shard-local user row.
type shardUser struct {
	ID    uuid.UUID `json:"id"`
	Email string    `json:"email"`
}

// listShardUsersOutput carries all users registered on this shard.
type listShardUsersOutput struct {
	Users []*shardUser `json:"users"`
}

// The control plane audits user mappings against all non-deleted users on the shard.
func (h *shard) listShardUsers(ctx context.Context, _ listShardUsersInput) (*listShardUsersOutput, error) {
	syncRepo := h.server.V1.Sync()
	rows, err := syncRepo.SyncListUsers(ctx, syncRepo.Pool())
	if err != nil {
		return nil, fmt.Errorf("error listing shard users: %w", err)
	}
	users := make([]*shardUser, 0, len(rows))
	for _, row := range rows {
		users = append(users, &shardUser{ID: row.ID, Email: row.Email})
	}
	return &listShardUsersOutput{Users: users}, nil
}
