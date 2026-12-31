package authz

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/google/uuid"
)

// Principal is sealed so the authorizer can switch over every implementation.
type Principal interface {
	isPrincipal()
}

type UserAuthMethod string

const (
	ViaCookie        UserAuthMethod = "cookie"
	ViaExchangeToken UserAuthMethod = "exchange-token"
)

type UserPrincipal struct {
	UserID        uuid.UUID
	EmailVerified bool
	Via           UserAuthMethod
}

type TokenKind string

const (
	TenantAPIToken  TokenKind = "tenant-api-token"
	ManagementToken TokenKind = "management-token"
	RunToken        TokenKind = "run-token"
)

type RunContext struct {
	RunID           uuid.UUID         `json:"run_id"`
	SandboxID       string            `json:"sandbox_id"`
	SessionID       string            `json:"session_id"`
	SessionMetadata map[string]string `json:"session_metadata,omitempty"`
	Workflows       []string          `json:"workflows"`
	MaxRuns         int32             `json:"max_runs,omitempty"`
}

type AuthContext struct {
	SessionID       string            `json:"sessionId"`
	SessionMetadata map[string]string `json:"sessionMetadata,omitempty"`
	SandboxID       string            `json:"sandboxId"`
	TokenID         uuid.UUID         `json:"tokenId"`
}

func (rc RunContext) AuthContext(tokenID uuid.UUID) AuthContext {
	return AuthContext{
		SessionID:       rc.SessionID,
		SessionMetadata: rc.SessionMetadata,
		SandboxID:       rc.SandboxID,
		TokenID:         tokenID,
	}
}

func (p TokenPrincipal) MayReadRun(authContext []byte) bool {
	if p.Kind != RunToken {
		return true
	}

	var ac AuthContext
	if err := json.Unmarshal(authContext, &ac); err != nil {
		return false
	}

	return ac.TokenID == p.TokenID
}

func (rc RunContext) MayRun(workflowName string) bool {
	for _, pattern := range rc.Workflows {
		if pattern == workflowName {
			return true
		}

		if prefix, ok := strings.CutSuffix(pattern, "*"); ok && strings.HasPrefix(workflowName, prefix) {
			return true
		}
	}

	return false
}

type TokenPrincipal struct {
	TokenID  uuid.UUID
	Kind     TokenKind
	TenantID *uuid.UUID // some token types aren't bound to tenants
	ReadOnly bool
	// capabilities gate token access to gRPC and REST endpoints. Defaults to AllCapabilities for backwards compat.
	Capabilities []string
	Run          *RunContext
}

func IsWorker(p Principal) bool {
	t, ok := p.(TokenPrincipal)

	return ok && (slices.Contains(t.Capabilities, WorkerCapability) || slices.Contains(t.Capabilities, AllCapabilities))
}

func (UserPrincipal) isPrincipal()  {}
func (TokenPrincipal) isPrincipal() {}

func TokenPrincipalFromRow(tokenID, tenantID uuid.UUID, readOnly bool, capabilities []string, runContext []byte) (TokenPrincipal, error) {
	p := TokenPrincipal{
		TokenID:      tokenID,
		Kind:         TenantAPIToken,
		TenantID:     &tenantID,
		ReadOnly:     readOnly,
		Capabilities: TokenCapabilities(capabilities, readOnly),
	}

	if len(runContext) == 0 {
		return p, nil
	}

	var rc RunContext
	if err := json.Unmarshal(runContext, &rc); err != nil {
		return TokenPrincipal{}, err
	}

	p.Kind = RunToken
	p.Run = &rc

	return p, nil
}

type principalCtxKey struct{}

// WithPrincipal is called once by authn so every later check reads the same principal.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalCtxKey{}, p)
}

// PrincipalFrom returns nil when authn did not run, which the authorizer must treat as a denial.
func PrincipalFrom(ctx context.Context) Principal {
	p, _ := ctx.Value(principalCtxKey{}).(Principal)
	return p
}
