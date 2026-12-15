package authz

import (
	"sync"

	"github.com/hatchet-dev/hatchet/internal/permissions"
	pkgauthz "github.com/hatchet-dev/hatchet/pkg/auth/authz"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
)

func LoadPermissions(config *server.ServerConfig) (*pkgauthz.RESTPermissions, *pkgauthz.TokenPermissions, error) {
	perms, err := permissions.Users()
	if err != nil {
		return nil, nil, err
	}

	extension := pkgauthz.ExtensionOperations{Read: config.Auth.AllowedOperations, Write: config.Auth.AllowedWriteOperations}

	// Extension operations are not in the OSS spec, so they are granted after both files are validated
	// against it. Users() and Tokens() return fresh copies, so these grants stay local to this server.
	if err := perms.GrantExtension(extension); err != nil {
		return nil, nil, err
	}

	tokens, err := permissions.Tokens()
	if err != nil {
		return nil, nil, err
	}

	if err := tokens.GrantExtension(extension); err != nil {
		return nil, nil, err
	}

	return perms, tokens, nil
}

// CachedPermissions defers loading to the first request because the service constructors cannot return an error.
func CachedPermissions(config *server.ServerConfig) func() (*pkgauthz.RESTPermissions, *pkgauthz.TokenPermissions, error) {
	type loaded struct {
		perms  *pkgauthz.RESTPermissions
		tokens *pkgauthz.TokenPermissions
	}

	load := sync.OnceValues(func() (loaded, error) {
		perms, tokens, err := LoadPermissions(config)
		return loaded{perms: perms, tokens: tokens}, err
	})

	return func() (*pkgauthz.RESTPermissions, *pkgauthz.TokenPermissions, error) {
		l, err := load()
		return l.perms, l.tokens, err
	}
}
