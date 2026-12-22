package middleware

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/services/shared/routing"
	authtoken "github.com/hatchet-dev/hatchet/pkg/auth/token"
	"github.com/hatchet-dev/hatchet/pkg/config/database"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

func TestCouldNotCheckTokenKeepsLimitErrorRetryable(t *testing.T) {
	l := zerolog.Nop()
	a := &GRPCAuthN{l: &l}

	err := a.couldNotCheckToken(context.Background(), fmt.Errorf("%w: %w", authtoken.ErrCouldNotReadTokenFromDatabase, &fairpool.LimitError{Key: "shared", Limit: 2}))

	assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
}

type fakeV2Repository struct {
	repov2.Repository
	repov2.TenantRepository
	id uuid.UUID
}

func (r fakeV2Repository) Tenants() repov2.TenantRepository { return r }
func (r fakeV2Repository) IsV2(id uuid.UUID) bool           { return id == r.id }

func TestMiddlewareEngineRouting(t *testing.T) {
	for _, tc := range []struct {
		name   string
		member uuid.UUID
		want   bool
	}{
		{"legacy", uuid.Nil, false},
		{"v2", testTenantID, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := &server.ServerConfig{Layer: &database.Layer{V1: fakeRepository{}}, V2: fakeV2Repository{id: tc.member}}
			sc.Auth.JWTManager = &fakeJWTManager{}
			ctx, err := NewAuthN(sc).Middleware(t.Context(), http.Header{"Authorization": {"Bearer " + testToken}})
			require.NoError(t, err)
			assert.Equal(t, tc.want, routing.IsV2(ctx))
		})
	}
}
