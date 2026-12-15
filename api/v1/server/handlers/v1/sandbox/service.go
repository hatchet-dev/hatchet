package sandboxv1

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hatchet-dev/hatchet/pkg/config/server"
)

const (
	pgUniqueViolation = "23505"

	notEntitledMessage = "sandboxes are not enabled for this tenant"
)

type V1SandboxService struct {
	config *server.ServerConfig
}

func NewV1SandboxService(config *server.ServerConfig) *V1SandboxService {
	return &V1SandboxService{config: config}
}

func marshalObject[M ~map[string]V, V any](obj *M) (json.RawMessage, error) {
	if obj == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(*obj)
	if err != nil {
		return nil, fmt.Errorf("must be a JSON object: %w", err)
	}
	return encoded, nil
}

func badRequestMessage(err error) (string, bool) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
		return "a sandbox provider with this name already exists", true
	}
	return "", false
}
