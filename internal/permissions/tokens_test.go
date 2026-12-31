package permissions

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	pkgauthz "github.com/hatchet-dev/hatchet/pkg/auth/authz"
)

func TestIsWorkerMatchesTheCapabilitiesThatReceiveTasks(t *testing.T) {
	tokens, err := Tokens()
	require.NoError(t, err)

	for _, c := range tokens.Capabilities() {
		p := pkgauthz.TokenPrincipal{Kind: pkgauthz.TenantAPIToken, Capabilities: []string{c.Name}}

		decision, err := tokens.Decide(context.Background(), pkgauthz.Request{Principal: p, Action: pkgauthz.GRPCAction{Procedure: "/Dispatcher/ListenV2"}})
		require.NoError(t, err)
		require.Equal(t, decision.Allowed, pkgauthz.IsWorker(p), c.Name)
	}

	require.False(t, pkgauthz.IsWorker(nil))
	require.False(t, pkgauthz.IsWorker(pkgauthz.UserPrincipal{}))
}
