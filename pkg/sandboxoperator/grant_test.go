package sandboxoperator

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/auth/token"
	"github.com/hatchet-dev/hatchet/pkg/client/operatorclient"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/operator"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

var errMintReached = errors.New("a run token was requested")

type fakeSandboxes struct {
	repository.SandboxRepository
	rows map[string]*sqlcv1.V1Sandbox
}

func (f *fakeSandboxes) GetTurn(context.Context, uuid.UUID, string) (*sqlcv1.V1SandboxTurn, error) {
	return nil, repository.ErrSandboxNotFound
}

func (f *fakeSandboxes) GetSandbox(_ context.Context, _ uuid.UUID, id string) (*sqlcv1.V1Sandbox, error) {
	if row, ok := f.rows[id]; ok {
		return row, nil
	}

	return nil, repository.ErrSandboxNotFound
}

func (f *fakeSandboxes) CreateSandbox(_ context.Context, _ uuid.UUID, opts repository.CreateSandboxOpts) (*sqlcv1.V1Sandbox, error) {
	f.rows[opts.ID] = &sqlcv1.V1Sandbox{ID: opts.ID, ProviderID: opts.ProviderID, Status: enums.V1SandboxStatusCREATING}
	return f.rows[opts.ID], nil
}

func (f *fakeSandboxes) SetSandboxInstance(context.Context, uuid.UUID, string, string, enums.V1SandboxStatus, string) error {
	return nil
}

func (f *fakeSandboxes) PutTurn(context.Context, uuid.UUID, string, string, string, json.RawMessage) error {
	return nil
}

func (f *fakeSandboxes) TouchSandbox(context.Context, uuid.UUID, string) error { return nil }

func (f *fakeSandboxes) InsertEvent(context.Context, uuid.UUID, uuid.UUID, string, enums.V1SandboxEventKind, string, map[string]any) error {
	return nil
}

type fakeTokens struct {
	repository.APITokenRepository
}

func (fakeTokens) GetAPITokenById(context.Context, uuid.UUID) (*sqlcv1.APIToken, error) {
	return &sqlcv1.APIToken{RunContext: []byte(`{"session_id":"session","workflows":["tool-*"]}`)}, nil
}

type fakeJWT struct {
	token.JWTManager
	requested int
}

func (f *fakeJWT) GenerateTenantToken(context.Context, uuid.UUID, string, bool, bool, *time.Time, ...token.GenerateOption) (*token.Token, error) {
	f.requested++
	return nil, errMintReached
}

type fakeProvider struct {
	Provider
}

func (fakeProvider) Create(context.Context, CreateOpts) (Instance, error) {
	return Instance{ID: "instance"}, nil
}

type fakeSession struct {
	operator.Session
	last *operatorclient.StepActionEvent
}

func (f *fakeSession) SendStepActionEvent(_ context.Context, ev *operatorclient.StepActionEvent) error {
	f.last = ev
	return nil
}

func TestRunTokenIsIssuedOnlyForTurnsAWorkerTriggered(t *testing.T) {
	const (
		marked  = `{"team":"a","hatchet__triggered_by_worker":"true"}`
		grant   = `{"input":{"fn":"$create","sandboxId":"new","input":{},"grant":{"session":{"id":"session"},"workflows":["tool-*"]}}}`
		plain   = `{"input":{"fn":"$create","sandboxId":"new","input":{}}}`
		restart = `{"input":{"fn":"$connect","sandboxId":"stopped","input":{}}}`
	)

	parent := uuid.NewString()

	for _, tc := range []struct {
		name     string
		payload  string
		metadata string
		parent   *string
		want     operatorclient.StepActionEventType
		message  string
		issues   int
	}{
		{"create with a grant from a worker", grant, marked, &parent, operatorclient.StepEventTypeFailed, errMintReached.Error(), 1},
		{"create with a grant from another caller", grant, `{"team":"a"}`, &parent, operatorclient.StepEventTypeFailed, errNoOwningRun.Error(), 0},
		{"create with a grant and no parent", grant, marked, nil, operatorclient.StepEventTypeFailed, errNoOwningRun.Error(), 0},
		{"restart of a granted sandbox from a worker", restart, marked, &parent, operatorclient.StepEventTypeFailed, errMintReached.Error(), 1},
		{"restart of a granted sandbox from another caller", restart, `{}`, &parent, operatorclient.StepEventTypeFailed, errNoOwningRun.Error(), 0},
		{"create without a grant from another caller", plain, `{}`, &parent, operatorclient.StepEventTypeCompleted, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &sqlcv1.V1SandboxProvider{ID: uuid.New(), Name: "provider", Enabled: true, MaxIdleTtlSeconds: 60}
			previous := uuid.New()
			jwt := &fakeJWT{}
			session := &fakeSession{}
			l := zerolog.Nop()

			ts := newTenantSession(Deps{
				Repo: &fakeSandboxes{rows: map[string]*sqlcv1.V1Sandbox{
					"stopped": {ID: "stopped", ProviderID: provider.ID, Status: enums.V1SandboxStatusDESTROYED, RunTokenID: &previous},
				}},
				Tokens:     fakeTokens{},
				JWTManager: jwt,
				Analytics:  analytics.NoOpAnalytics{},
				Logger:     &l,
				Config:     Config{TurnTimeout: time.Minute},
			}, uuid.New())
			ts.session = session

			entry := &providerEntry{row: provider, provider: fakeProvider{}}
			ts.runner.setProviders(&providerSet{byID: map[uuid.UUID]*providerEntry{provider.ID: entry}, byName: map[string]*providerEntry{provider.Name: entry}})

			ts.wg.Add(1)
			ts.execute(&operatorclient.AssignedAction{
				TaskRunExternalId:   uuid.NewString(),
				ActionId:            actionID,
				ActionPayload:       tc.payload,
				ParentWorkflowRunId: tc.parent,
				AdditionalMetadata:  &tc.metadata,
			})

			require.Equal(t, tc.issues, jwt.requested)
			require.Equal(t, tc.want, session.last.EventType, session.last.EventPayload)
			require.Contains(t, session.last.EventPayload, tc.message)
		})
	}
}
