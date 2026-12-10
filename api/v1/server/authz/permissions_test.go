package authz

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	pkgauthz "github.com/hatchet-dev/hatchet/pkg/auth/authz"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
)

func TestListedCapabilitiesAndRolesFollowTheExtension(t *testing.T) {
	byName := func(caps []pkgauthz.CapabilityInfo) map[string]pkgauthz.CapabilityInfo {
		return enumerables.KeyBy(caps, func(c pkgauthz.CapabilityInfo) string { return c.Name })
	}

	// without an extension the infrastructure capabilities grant nothing, so they are never offered
	_, oss, err := LoadPermissions(&server.ServerConfig{})
	require.NoError(t, err)

	ossCaps := byName(oss.Capabilities())
	require.NotContains(t, ossCaps, "infra:read")
	require.NotContains(t, ossCaps[pkgauthz.ReadOnlyCapability].Includes, "infra:read")
	require.Contains(t, ossCaps["worker"].Includes, "runs:trigger", "worker lists what it inherits")
	require.Equal(t, "Read", ossCaps[pkgauthz.ReadOnlyCapability].Label)

	config := &server.ServerConfig{}
	config.Auth.AllowedOperations = []string{"ManagedWorkerList"}
	config.Auth.AllowedWriteOperations = []string{"ManagedWorkerCreate"}

	perms, cloud, err := LoadPermissions(config)
	require.NoError(t, err)

	cloudCaps := byName(cloud.Capabilities())
	require.Contains(t, cloudCaps, "infra:write")
	require.Contains(t, cloudCaps[pkgauthz.ReadOnlyCapability].Includes, "infra:read")
	require.NotContains(t, cloudCaps[pkgauthz.ReadOnlyCapability].Includes, "infra:write")

	all := cloudCaps[pkgauthz.AllCapabilities]
	require.True(t, all.Bundle)
	selectable := enumerables.Filter(cloud.Capabilities(), func(c pkgauthz.CapabilityInfo) bool { return !c.Bundle })
	require.ElementsMatch(t, all.Includes, enumerables.Map(selectable, func(c pkgauthz.CapabilityInfo) string { return c.Name }),
		"all stands for every listed capability")

	roles := enumerables.ToMap(perms.AssignableRoles(),
		func(r pkgauthz.AssignableRole) string { return r.Name },
		func(r pkgauthz.AssignableRole) []string { return r.Operations },
	)

	require.Len(t, roles, 4, "only assignable roles are listed")
	require.Contains(t, roles["VIEWER"], "ManagedWorkerList")
	require.NotContains(t, roles["VIEWER"], "ManagedWorkerCreate")
	require.NotContains(t, roles["VIEWER"], "V1TaskCancel")
	require.Contains(t, roles["MEMBER"], "ManagedWorkerCreate")
	require.Contains(t, roles["ADMIN"], "ApiTokenCreate")
	require.NotContains(t, roles["MEMBER"], "ApiTokenCreate")
}

func TestOperatorOpensTheRunStreamsDurableTasksWaitOn(t *testing.T) {
	_, tokens, err := LoadPermissions(&server.ServerConfig{})
	require.NoError(t, err)

	tenantID := uuid.New()
	operator := pkgauthz.TokenPrincipal{Kind: pkgauthz.TenantAPIToken, TenantID: &tenantID, Capabilities: []string{"operator"}}

	for _, procedure := range []string{
		"/Dispatcher/SubscribeToWorkflowRuns",
		"/Dispatcher/SubscribeToWorkflowEvents",
		"/v1.V1Dispatcher/ListenForDurableEvent",
		"/v1.V1Streams/Subscribe",
	} {
		decision, err := tokens.Decide(context.Background(), pkgauthz.Request{Principal: operator, Action: pkgauthz.GRPC(procedure)})
		require.NoError(t, err)
		require.True(t, decision.Allowed, procedure)
	}
}
