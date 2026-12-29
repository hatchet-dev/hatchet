package cli

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/hatchet-dev/hatchet/pkg/config/loader"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

var optInTenantIdStr string

var tenantCmd = &cobra.Command{
	Use:   "tenant",
	Short: "command for managing tenants.",
}

var tenantOptInV2Cmd = &cobra.Command{
	Use:   "opt-in-v2",
	Short: "opt-in-v2 moves a tenant to the v2 engine.",
	Long: `opt-in-v2 copies a tenant from the v0 tables into the v2 tables: Tenant, its TenantMembers,
their Users and its APITokens, and places the tenant on a v2 partition. The v2_tenant row is what
makes the engine serve the tenant on v2; nothing else creates one. The copy is one-shot and
idempotent.

To flip a local tenant:

  go run ./cmd/hatchet-migrate                              # the v0/v1 schema
  DATABASE_URL=... task v2-schema-apply                     # the v2 schema and its partitions
  go run ./cmd/hatchet-admin quickstart                     # a tenant and a user
  go run ./cmd/hatchet-admin token create --tenant-id <id>  # a token
  go run ./cmd/hatchet-admin tenant opt-in-v2 --tenant-id <id>

To confirm: SELECT id FROM v2_tenant; and within a few seconds the engine answers the tenant's gRPC
calls from the v2 path (in this phase, with Unimplemented).`,
	Run: func(cmd *cobra.Command, args []string) {
		if err := runOptInV2(loader.NewConfigLoader(configDirectory), optInTenantIdStr); err != nil {
			log.Printf("Fatal: could not opt the tenant in to v2: %v", err)
			os.Exit(1)
		}
	},
}

func init() {
	rootCmd.AddCommand(tenantCmd)
	tenantCmd.AddCommand(tenantOptInV2Cmd)

	tenantOptInV2Cmd.PersistentFlags().StringVar(&optInTenantIdStr, "tenant-id", "", "the ID of the tenant to opt in")

	_ = tenantOptInV2Cmd.MarkPersistentFlagRequired("tenant-id")
}

func runOptInV2(cf *loader.ConfigLoader, tenantIdStr string) error {
	tenantId, err := uuid.Parse(tenantIdStr)

	if err != nil {
		return fmt.Errorf("invalid tenant id %q: %w", tenantIdStr, err)
	}

	dc, err := cf.InitDataLayer()

	if err != nil {
		return fmt.Errorf("could not initialize database layer: %w", err)
	}

	defer dc.Disconnect() // nolint: errcheck

	ctx := context.Background()
	repo, cleanupV2, err := repov2.NewRepository(ctx, dc.Pool, nil, dc.GetLogger())
	if err != nil {
		return fmt.Errorf("could not initialize v2 repository: %w", err)
	}

	defer cleanupV2()

	return repo.Tenants().OptIn(ctx, tenantId)
}
