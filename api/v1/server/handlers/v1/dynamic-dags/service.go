package dynamicdags

import (
	"context"

	"github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/proxy"
	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	client "github.com/hatchet-dev/hatchet/pkg/client/v1"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
)

type V1DynamicDagsService struct {
	proxyCreateDynamicDag *proxy.Proxy[contracts.CreateWorkflowVersionRequest, contracts.DynamicDag]
	proxyGetDynamicDag    *proxy.Proxy[contracts.GetDynamicDagRequest, contracts.DynamicDag]
}

func NewV1DynamicDagsService(config *server.ServerConfig) *V1DynamicDagsService {
	return &V1DynamicDagsService{
		proxyCreateDynamicDag: proxy.NewProxy(config, func(ctx context.Context, cli *client.GRPCClient, in *contracts.CreateWorkflowVersionRequest) (*contracts.DynamicDag, error) {
			return cli.Admin().CreateDynamicDag(ctx, in)
		}),
		proxyGetDynamicDag: proxy.NewProxy(config, func(ctx context.Context, cli *client.GRPCClient, in *contracts.GetDynamicDagRequest) (*contracts.DynamicDag, error) {
			return cli.Admin().GetDynamicDag(ctx, in)
		}),
	}
}
