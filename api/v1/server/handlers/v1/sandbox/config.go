package sandboxv1

import (
	"fmt"
	"slices"
	"strings"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/operator/safeclient"
)

var archilRegions = []string{"aws-us-east-1", "aws-us-west-2", "aws-eu-west-1", "gcp-us-central1"}

var configKeys = map[enums.V1SandboxProviderKind][]string{
	enums.V1SandboxProviderKindDAYTONA:   {"template", "workdir", "snapshotEveryTurn"},
	enums.V1SandboxProviderKindE2B:       {"apiUrl", "template", "workdir", "snapshotEveryTurn"},
	enums.V1SandboxProviderKindARCHIL:    {"region", "template", "workdir", "snapshotEveryTurn"},
	enums.V1SandboxProviderKindFREESTYLE: {"template", "workdir", "snapshotEveryTurn"},
	enums.V1SandboxProviderKindMODAL:     {"tokenId", "app", "environment", "template", "workdir", "snapshotEveryTurn"},
	enums.V1SandboxProviderKindVERCEL:    {"teamId", "projectId", "template", "workdir", "snapshotEveryTurn"},
}

var requiredKeys = map[enums.V1SandboxProviderKind][]string{
	enums.V1SandboxProviderKindMODAL:  {"tokenId"},
	enums.V1SandboxProviderKindVERCEL: {"teamId", "projectId"},
}

func validateConfig(kind enums.V1SandboxProviderKind, config *map[string]interface{}) error {
	allowed, ok := configKeys[kind]
	if !ok {
		return fmt.Errorf("unknown provider kind %q", kind)
	}
	if config == nil {
		return nil
	}
	for _, key := range requiredKeys[kind] {
		if (*config)[key] == nil {
			return fmt.Errorf("%s is required for %s", key, kind)
		}
	}
	for key, value := range *config {
		if !slices.Contains(allowed, key) {
			return fmt.Errorf("unknown key %q for %s, allowed keys are %s", key, kind, strings.Join(allowed, ", "))
		}
		switch key {
		case "apiUrl":
			s, ok := value.(string)
			if !ok || s == "" {
				return fmt.Errorf("%s must be a non-empty string", key)
			}
			if err := safeclient.ValidateEndpoint(s); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
		case "template", "tokenId", "app", "environment", "teamId", "projectId":
			if s, ok := value.(string); !ok || s == "" {
				return fmt.Errorf("%s must be a non-empty string", key)
			}
		case "workdir":
			s, ok := value.(string)
			if !ok || !strings.HasPrefix(s, "/") || strings.ContainsRune(s, 0) {
				return fmt.Errorf("%s must be an absolute path", key)
			}
		case "region":
			s, ok := value.(string)
			if !ok || !slices.Contains(archilRegions, s) {
				return fmt.Errorf("%s must be one of %s", key, strings.Join(archilRegions, ", "))
			}
		case "snapshotEveryTurn":
			if _, ok := value.(bool); !ok {
				return fmt.Errorf("%s must be true or false", key)
			}
		}
	}
	return nil
}
