package transformers

import (
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	pkgauthz "github.com/hatchet-dev/hatchet/pkg/auth/authz"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func ToAPIToken(token *sqlcv1.APIToken) *gen.APIToken {
	res := &gen.APIToken{
		ReadOnly:     token.ReadOnly,
		Capabilities: new(pkgauthz.TokenCapabilities(token.Capabilities, token.ReadOnly)),
		Metadata:     *toAPIMetadata(token.ID, token.CreatedAt.Time, token.UpdatedAt.Time),
	}

	if token.ExpiresAt.Valid {
		res.ExpiresAt = token.ExpiresAt.Time
	}

	if token.Name.Valid {
		res.Name = token.Name.String
	}

	return res
}
