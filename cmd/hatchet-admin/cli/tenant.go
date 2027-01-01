package cli

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/hatchet-dev/hatchet/pkg/config/loader"
)

var optInTenantIdStr string

var tenantCmd = &cobra.Command{
	Use:   "tenant",
	Short: "command for managing tenants.",
}

var tenantOptInV2Cmd = &cobra.Command{
	Use:   "opt-in-v2",
	Short: "opt-in-v2 moves a tenant to the v2 engine.",
	Long: `opt-in-v2 moves a tenant to the v2 engine by setting "Tenant"."v2OptedInAt".

A running engine picks this up when its tenant cache expires (5 seconds by default), without a
restart. The v2 engine only registers workflows so far; the tenant's other gRPC calls then fail
with Unimplemented.`,
	Run: func(cmd *cobra.Command, args []string) {
		if err := runOptInV2(loader.NewConfigLoader(configDirectory), optInTenantIdStr); err != nil {
			log.Printf("Fatal: could not opt the tenant into v2: %v", err)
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

	return dc.V1.Tenant().OptInToV2(context.Background(), tenantId)
}
