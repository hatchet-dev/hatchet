package run

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/rs/zerolog"
	"golang.org/x/time/rate"

	"github.com/hatchet-dev/hatchet/api/v1/server/authn"
	"github.com/hatchet-dev/hatchet/api/v1/server/authz"
	apitokens "github.com/hatchet-dev/hatchet/api/v1/server/handlers/api-tokens"
	"github.com/hatchet-dev/hatchet/api/v1/server/handlers/events"
	"github.com/hatchet-dev/hatchet/api/v1/server/handlers/info"
	"github.com/hatchet-dev/hatchet/api/v1/server/handlers/ingestors"
	"github.com/hatchet-dev/hatchet/api/v1/server/handlers/metadata"
	"github.com/hatchet-dev/hatchet/api/v1/server/handlers/monitoring"
	rate_limits "github.com/hatchet-dev/hatchet/api/v1/server/handlers/rate-limits"
	slackapp "github.com/hatchet-dev/hatchet/api/v1/server/handlers/slack-app"
	stepruns "github.com/hatchet-dev/hatchet/api/v1/server/handlers/step-runs"
	"github.com/hatchet-dev/hatchet/api/v1/server/handlers/tenants"
	"github.com/hatchet-dev/hatchet/api/v1/server/handlers/users"
	celv1 "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/cel"
	concurrencyv1 "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/concurrency"
	durabletasksv1 "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/durable-tasks"
	dynamicdagsv1 "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/dynamic-dags"
	eventsv1 "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/events"
	featureflagsv1 "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/feature-flags"
	filtersv1 "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/filters"
	"github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/logs"
	"github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/observability"
	"github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/proxy"
	sandboxv1 "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/sandbox"
	serverlessv1 "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/serverless"
	streamsv1 "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/streams"
	"github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/tasks"
	webhooksv1 "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/webhooks"
	workflowrunsv1 "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1/workflow-runs"
	webhookworker "github.com/hatchet-dev/hatchet/api/v1/server/handlers/webhook-worker"
	"github.com/hatchet-dev/hatchet/api/v1/server/handlers/workers"
	workflowruns "github.com/hatchet-dev/hatchet/api/v1/server/handlers/workflow-runs"
	"github.com/hatchet-dev/hatchet/api/v1/server/handlers/workflows"
	"github.com/hatchet-dev/hatchet/api/v1/server/headers"
	hatchetmiddleware "github.com/hatchet-dev/hatchet/api/v1/server/middleware"
	"github.com/hatchet-dev/hatchet/api/v1/server/middleware/cors"
	"github.com/hatchet-dev/hatchet/api/v1/server/middleware/populator"
	"github.com/hatchet-dev/hatchet/api/v1/server/middleware/ratelimit"
	"github.com/hatchet-dev/hatchet/api/v1/server/middleware/telemetry"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
	hatchetprom "github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
	"github.com/hatchet-dev/hatchet/pkg/o11yusage"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

type apiService struct {
	*users.UserService
	*tenants.TenantService
	*events.EventService
	*rate_limits.RateLimitService
	*logs.LogsService
	*workflows.WorkflowService
	*workers.WorkerService
	*metadata.MetadataService
	*apitokens.APITokenService
	*stepruns.StepRunService
	*ingestors.IngestorsService
	*slackapp.SlackAppService
	*webhookworker.WebhookWorkersService
	*workflowruns.WorkflowRunsService
	*monitoring.MonitoringService
	*info.InfoService
	*tasks.TasksService
	*workflowrunsv1.V1WorkflowRunsService
	*eventsv1.V1EventsService
	*filtersv1.V1FiltersService
	*serverlessv1.V1ServerlessService
	*sandboxv1.V1SandboxService
	*concurrencyv1.V1ConcurrencyService
	*webhooksv1.V1WebhooksService
	*celv1.V1CELService
	*observability.V1ObservabilityService
	*featureflagsv1.V1FeatureFlagsService
	*durabletasksv1.DurableTasksService
	*dynamicdagsv1.V1DynamicDagsService
	*streamsv1.V1StreamsService
}

func newAPIService(config *server.ServerConfig, usage, usageV2 *o11yusage.Aggregator) *apiService {
	return &apiService{
		UserService:            users.NewUserService(config),
		TenantService:          tenants.NewTenantService(config),
		EventService:           events.NewEventService(config),
		RateLimitService:       rate_limits.NewRateLimitService(config),
		LogsService:            logs.NewLogsService(config),
		WorkflowService:        workflows.NewWorkflowService(config),
		WorkflowRunsService:    workflowruns.NewWorkflowRunsService(config),
		WorkerService:          workers.NewWorkerService(config),
		MetadataService:        metadata.NewMetadataService(config),
		APITokenService:        apitokens.NewAPITokenService(config),
		StepRunService:         stepruns.NewStepRunService(config),
		IngestorsService:       ingestors.NewIngestorsService(config),
		SlackAppService:        slackapp.NewSlackAppService(config),
		WebhookWorkersService:  webhookworker.NewWebhookWorkersService(config),
		MonitoringService:      monitoring.NewMonitoringService(config),
		InfoService:            info.NewInfoService(config),
		TasksService:           tasks.NewTasksService(config),
		V1WorkflowRunsService:  workflowrunsv1.NewV1WorkflowRunsService(config),
		V1EventsService:        eventsv1.NewV1EventsService(config),
		V1FiltersService:       filtersv1.NewV1FiltersService(config),
		V1ServerlessService:    serverlessv1.NewV1ServerlessService(config),
		V1SandboxService:       sandboxv1.NewV1SandboxService(config),
		V1ConcurrencyService:   concurrencyv1.NewV1ConcurrencyService(config),
		V1WebhooksService:      webhooksv1.NewV1WebhooksService(config),
		V1CELService:           celv1.NewV1CELService(config),
		V1ObservabilityService: observability.NewV1ObservabilityService(config),
		V1FeatureFlagsService:  featureflagsv1.NewV1FeatureFlagsService(config),
		DurableTasksService:    durabletasksv1.NewDurableTasksService(config),
		V1DynamicDagsService:   dynamicdagsv1.NewV1DynamicDagsService(config),
		V1StreamsService:       streamsv1.NewV1StreamsService(config, usage, usageV2),
	}
}

type APIServer struct {
	config                *server.ServerConfig
	additionalMiddlewares []hatchetmiddleware.MiddlewareFunc
	usage                 *o11yusage.Aggregator
	// usageV2 is the v2 tenants' durable stream bytes (repov2.NewStreamUsage); nil without the v2 engine
	usageV2 *o11yusage.Aggregator
}

func NewAPIServer(config *server.ServerConfig) *APIServer {
	return &APIServer{
		config: config,
		// a no-op without a flush callback, as in OSS
		usage: o11yusage.NewAggregator(config.Logger, config.Runtime.O11yUsageFlushInterval, config.O11yUsageFlush),
		// nil without the v2 repository (the API serves v2 tenants whenever it has one, whatever
		// the engine flag says)
		usageV2: repov2.NewStreamUsage(config.V2, config.Logger, config.Runtime.O11yUsageFlushInterval),
	}
}

// APIServerExtensionOpt returns a spec and a way to register handlers with an echo group
type APIServerExtensionOpt func(config *server.ServerConfig) (*openapi3.T, func(*echo.Group, *populator.Populator) error, error)

func (t *APIServer) Run(opts ...APIServerExtensionOpt) (func() error, error) {
	e, err := t.getCoreEchoService()

	if err != nil {
		return nil, err
	}

	for _, opt := range opts {
		// extensions are implemented as their own echo group which validate against the
		// extension's spec
		g := e.Group("")

		spec, f, err := opt(t.config)

		if err != nil {
			return nil, err
		}

		populator, err := t.registerSpec(g, spec)

		if err != nil {
			return nil, err
		}

		if err := f(g, populator); err != nil {
			return nil, err
		}
	}

	return t.RunWithServer(e)
}

func (t *APIServer) RunWithMiddlewares(middlewares []hatchetmiddleware.MiddlewareFunc, opts ...APIServerExtensionOpt) (func() error, error) {
	t.additionalMiddlewares = middlewares

	return t.Run(opts...)
}

func (t *APIServer) RunWithServer(e *echo.Echo) (func() error, error) {
	routes := e.Routes()

	for _, route := range routes {
		t.config.Logger.Debug().Msgf("registered route: %s %s", route.Method, route.Path)
	}

	var stopPrometheus func() error

	if t.config.Prometheus.Enabled {
		stopPrometheus = hatchetprom.StartServer(t.config.Logger, t.config.Prometheus.Address, t.config.Prometheus.Path)
	}

	go func() {
		if err := e.Start(fmt.Sprintf(":%d", t.config.Runtime.Port)); err != nil && !errors.Is(err, http.ErrServerClosed) {
			panic(err)
		}
	}()

	t.usage.Start()
	t.usageV2.Start()

	cleanup := func() error {
		err := e.Shutdown(context.Background())

		if stopPrometheus != nil {
			err = errors.Join(err, stopPrometheus())
		}

		// after the server, so bytes from requests that were still finishing are flushed
		return errors.Join(err, t.usage.Shutdown(), t.usageV2.Shutdown())
	}

	return cleanup, nil
}

func hatchetIPExtractor(trustPrivateProxies bool, trustedProxies []string, logger *zerolog.Logger) echo.IPExtractor {
	trustOpts := []echo.TrustOption{}

	if trustPrivateProxies {
		trustOpts = append(trustOpts,
			echo.TrustLoopback(true),
			echo.TrustLinkLocal(true),
			echo.TrustPrivateNet(true),
		)
	}

	for _, cidr := range trustedProxies {
		cidr = strings.TrimSpace(cidr)
		if cidr == "" {
			continue
		}

		_, ipNet, err := net.ParseCIDR(cidr)
		if err != nil {
			logger.Warn().Msgf("ignoring invalid apiTrustedProxies CIDR %q: %v", cidr, err)
			continue
		}

		trustOpts = append(trustOpts, echo.TrustIPRange(ipNet))
	}

	if !trustPrivateProxies && len(trustOpts) == 0 {
		return echo.ExtractIPDirect()
	}

	xffExtractor := echo.ExtractIPFromXFFHeader(trustOpts...)
	realIPExtractor := echo.ExtractIPFromRealIPHeader(trustOpts...)

	return func(r *http.Request) string {
		if r.Header.Get(echo.HeaderXForwardedFor) != "" {
			return xffExtractor(r)
		}

		return realIPExtractor(r)
	}
}

// retryableLimitErrorHandler answers 429 with a Retry-After header and an APIErrors body when a
// request was throttled by the connection cap, and defers to next for everything else. Handlers
// that proxy to the engine see the engine's cap as a ResourceExhausted status carrying RetryInfo;
// a ResourceExhausted status without it is a tenant quota and keeps the default handling.
// If the client has already disconnected, it answers 499 so the failure isn't logged as a 500.
func retryableLimitErrorHandler(next echo.HTTPErrorHandler) echo.HTTPErrorHandler {
	return func(err error, c echo.Context) {
		var limitErr *fairpool.LimitError

		if c.Request().Context().Err() != nil {
			if !c.Response().Committed {
				c.Response().WriteHeader(hatchetmiddleware.StatusClientClosedRequest)
			}
		} else if errors.As(err, &limitErr) {
			writeThrottled(limitErr.ClientMessage(), fairpool.RetryAfter, c)
		} else if retryAfter, ok := proxy.ThrottleRetryAfter(err); ok {
			// the engine's status does not say which bucket was full
			writeThrottled(fairpool.ThrottledMessage, retryAfter, c)
		} else {
			next(err, c)
		}
	}
}

// writeThrottled writes the 429 response. The cause stays with the caller: the access logger
// records the error returned by the handler chain, not what is written here.
func writeThrottled(message string, retryAfter time.Duration, c echo.Context) {
	if c.Response().Committed {
		return
	}

	c.Response().Header().Set(echo.HeaderRetryAfter, strconv.Itoa(max(1, int(math.Ceil(retryAfter.Seconds())))))

	var err error

	if c.Request().Method == http.MethodHead {
		err = c.NoContent(http.StatusTooManyRequests)
	} else {
		err = c.JSON(http.StatusTooManyRequests, apierrors.NewAPIErrors(message))
	}

	if err != nil {
		c.Logger().Error(err)
	}
}

func (t *APIServer) getCoreEchoService() (*echo.Echo, error) {
	oaspec, err := gen.GetSwagger()

	if err != nil {
		return nil, err
	}

	e := echo.New()
	e.Binder = &requestBinder{Binder: e.Binder, l: t.config.Logger}

	e.Use(cors.Middleware(t.config))

	e.HideBanner = true
	e.HidePort = true

	e.HTTPErrorHandler = retryableLimitErrorHandler(e.DefaultHTTPErrorHandler)

	e.IPExtractor = hatchetIPExtractor(t.config.Runtime.APITrustPrivateProxies, t.config.Runtime.APITrustedProxies, t.config.Logger)

	g := e.Group("")

	if _, err := t.registerSpec(g, oaspec); err != nil {
		return nil, err
	}

	service := newAPIService(t.config, t.usage, t.usageV2)

	myStrictApiHandler := gen.NewStrictHandler(service)

	gen.RegisterHandlers(g, myStrictApiHandler)

	return e, nil
}

func (t *APIServer) registerSpec(g *echo.Group, spec *openapi3.T) (*populator.Populator, error) {
	// application middleware
	populatorMW := populator.NewPopulator(t.config)

	populatorMW.RegisterGetter("tenant", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		ctxTimeout, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		idUuid, err := uuid.Parse(id)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid tenant id")
		}

		tenant, err := config.V1.Tenant().GetTenantByID(ctxTimeout, idUuid)

		if err != nil {
			return nil, "", err
		}

		return tenant, "", nil
	})

	populatorMW.RegisterGetter("member", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		ctxTimeout, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		idUuid, err := uuid.Parse(id)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid tenant member id")
		}

		member, err := config.V1.Tenant().GetTenantMemberByID(ctxTimeout, idUuid)

		if err != nil {
			return nil, "", err
		}

		return member, member.TenantId.String(), nil
	})

	populatorMW.RegisterGetter("api-token", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		ctxTimeout, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		idUuid, err := uuid.Parse(id)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid api token id")
		}

		apiToken, err := config.V1.APIToken().GetAPITokenById(ctxTimeout, idUuid)

		if err != nil {
			return nil, "", err
		}

		// at the moment, API tokens should have a tenant id, because there are no other types of
		// API tokens. If we add other types of API tokens, we'll need to pass in a parent id to query
		// for.
		if apiToken.TenantId == nil {
			return nil, "", fmt.Errorf("api token has no tenant id")
		}

		return apiToken, apiToken.TenantId.String(), nil
	})

	populatorMW.RegisterGetter("tenant-invite", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		timeoutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		idUuid, err := uuid.Parse(id)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid tenant invite id")
		}

		tenantInvite, err := config.V1.TenantInvite().GetTenantInvite(timeoutCtx, idUuid)

		if err != nil {
			return nil, "", err
		}

		return tenantInvite, tenantInvite.TenantId.String(), nil
	})

	populatorMW.RegisterGetter("slack", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		timeoutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		idUuid, err := uuid.Parse(id)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid slack integration id")
		}

		slackWebhook, err := config.V1.Slack().GetSlackWebhookById(timeoutCtx, idUuid)

		if err != nil {
			return nil, "", err
		}

		return slackWebhook, slackWebhook.TenantId.String(), nil
	})

	populatorMW.RegisterGetter("alert-email-group", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		timeoutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		idUuid, err := uuid.Parse(id)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid alert email group id")
		}

		emailGroup, err := config.V1.TenantAlertingSettings().GetTenantAlertGroupById(timeoutCtx, idUuid)

		if err != nil {
			return nil, "", err
		}

		return emailGroup, emailGroup.TenantId.String(), nil
	})

	populatorMW.RegisterGetter("sns", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		timeoutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		idUuid, err := uuid.Parse(id)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid sns integration id")
		}

		snsIntegration, err := config.V1.SNS().GetSNSIntegrationById(timeoutCtx, idUuid)

		if err != nil {
			return nil, "", err
		}

		return snsIntegration, snsIntegration.TenantId.String(), nil
	})

	populatorMW.RegisterGetter("workflow", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		idUuid, err := uuid.Parse(id)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid workflow id")
		}

		// a v2 tenant's workflow is its root task version row (05b-olap-core.md): one primary-key
		// probe, taken only while some tenant is on v2
		if config.V2 != nil && config.V2.Tenants().Any(context.Background()) {
			v, err := config.V2.Configs().GetVersion(context.Background(), idUuid)

			if err != nil {
				return nil, "", err
			}

			if v != nil && config.V2.Tenants().IsV2(context.Background(), v.TenantID) {
				return v, v.TenantID.String(), nil
			}
		}

		workflow, err := config.V1.Workflows().GetWorkflowById(context.Background(), idUuid)

		if err != nil {
			// a workflow of the v2 engine is a task version, not in the v1 tables
			if config.V2 != nil {
				row, v2Err := config.V2.Configs().GetRow(context.Background(), idUuid)

				if v2Err != nil {
					return nil, "", v2Err
				}

				if row != nil && !row.DeletedAt.Valid {
					return row, row.TenantID.String(), nil
				}
			}

			return nil, "", err
		}

		return workflow, workflow.Workflow.TenantId.String(), nil
	})

	populatorMW.RegisterGetter("workflow-run", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		config.Logger.Warn().Msgf("deprecated call to workflow-run with parent id %s and id %s: use 'v1-workflow-run' getter with parent tenant id", parentId, id)
		return nil, "", echo.NewHTTPError(http.StatusBadRequest, "This endpoint is deprecated.")
	})

	populatorMW.RegisterGetter("scheduled-workflow-run", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		idUuid, err := uuid.Parse(id)
		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid scheduled workflow run id")
		}

		parentIdUuid, err := uuid.Parse(parentId)
		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid tenant id")
		}

		scheduled, err := config.V1.WorkflowSchedules().GetScheduledWorkflow(context.Background(), parentIdUuid, idUuid)

		if err != nil {
			return nil, "", err
		}

		if scheduled == nil {
			return nil, "", echo.NewHTTPError(http.StatusNotFound, "scheduled workflow run not found")
		}

		return scheduled, scheduled.TenantId.String(), nil
	})

	populatorMW.RegisterGetter("cron-workflow", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		idUuid, err := uuid.Parse(id)
		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid cron workflow id")
		}

		parentIdUuid, err := uuid.Parse(parentId)
		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid tenant id")
		}

		scheduled, err := config.V1.WorkflowSchedules().GetCronWorkflow(context.Background(), parentIdUuid, idUuid)

		if err != nil {
			return nil, "", err
		}

		if scheduled == nil {
			return nil, "", echo.NewHTTPError(http.StatusNotFound, "cron workflow not found")
		}

		return scheduled, scheduled.TenantId.String(), nil
	})

	populatorMW.RegisterGetter("step-run", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		config.Logger.Warn().Msgf("deprecated call to step-run with parent id %s and id %s: use 'v1-task' getter with parent tenant id", parentId, id)
		return nil, "", echo.NewHTTPError(http.StatusBadRequest, "This endpoint is deprecated.")
	})

	populatorMW.RegisterGetter("event", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		timeoutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		idUuid, err := uuid.Parse(id)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid event id")
		}

		v1Event, err := t.config.V1.OLAP().GetEvent(timeoutCtx, idUuid)

		if err != nil {
			return nil, "", err
		}

		payload, err := t.config.V1.OLAP().ReadPayload(timeoutCtx, v1Event.TenantID, repository.ReadOLAPPayloadOpts{
			ExternalId:         v1Event.ExternalID,
			InsertedAt:         v1Event.SeenAt,
			PayloadReferenceId: v1Event.PayloadReferenceID,
			Kind:               repository.PayloadKindUserEventInput,
		})

		if err != nil {
			return nil, "", err
		}

		event := &sqlcv1.Event{
			ID:                 v1Event.ExternalID,
			TenantId:           v1Event.TenantID,
			Data:               payload,
			CreatedAt:          pgtype.Timestamp(v1Event.SeenAt),
			AdditionalMetadata: v1Event.AdditionalMetadata,
			Key:                v1Event.Key,
		}

		return event, event.TenantId.String(), nil
	})

	// note: this is a hack to allow for the v0 event getter to use the pk on the v1 event lookup table
	populatorMW.RegisterGetter("event-with-tenant", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		timeoutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		idUuid, err := uuid.Parse(id)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid event id")
		}

		parentIdUuid, err := uuid.Parse(parentId)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid tenant id")
		}

		v1Event, err := t.config.V1.OLAP().GetEventWithPayload(timeoutCtx, idUuid, parentIdUuid)

		if err != nil {
			return nil, "", err
		}

		event := &sqlcv1.Event{
			ID:                 v1Event.EventExternalID,
			TenantId:           v1Event.TenantID,
			Data:               v1Event.Payload,
			CreatedAt:          pgtype.Timestamp(v1Event.EventSeenAt),
			AdditionalMetadata: v1Event.EventAdditionalMetadata,
			Key:                v1Event.EventKey,
		}

		return event, event.TenantId.String(), nil
	})

	populatorMW.RegisterGetter("worker", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		idUuid, err := uuid.Parse(id)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid worker id")
		}

		// a v2 tenant's worker is a v2_worker row (05b-olap-core.md): one primary-key probe, taken
		// only while some tenant is on v2
		if config.V2 != nil && config.V2.Tenants().Any(ctx) {
			w, err := config.V2.OLAP().GetWorker(ctx, idUuid)

			if err != nil {
				return nil, "", err
			}

			if w != nil && config.V2.Tenants().IsV2(ctx, w.TenantID) {
				return w, w.TenantID.String(), nil
			}
		}

		worker, err := config.V1.Workers().GetWorkerById(ctx, idUuid)

		if err != nil {
			return nil, "", err
		}

		return worker, worker.Worker.TenantId.String(), nil
	})

	populatorMW.RegisterGetter("webhook", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		config.Logger.Warn().Msgf("deprecated call to webhook with parent id %s and id %s: do not use", parentId, id)
		return nil, "", echo.NewHTTPError(http.StatusBadRequest, "This endpoint is deprecated.")
	})

	populatorMW.RegisterGetter("task", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		// Validate UUID early to avoid panics deeper in the stack.
		var taskID uuid.UUID
		if err := taskID.Scan(id); err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid task id")
		}

		// a v2 tenant's task is a core view row (05b-olap-core.md): one primary-key probe,
		// taken only while some tenant is on v2
		if run, tenantID, err := v2RunGetter(ctx, config, taskID); err != nil || run != nil {
			return run, tenantID, err
		}

		task, err := config.V1.OLAP().ReadTaskRun(ctx, taskID)

		if err != nil {
			return nil, "", err
		}

		if task == nil {
			return nil, "", echo.NewHTTPError(http.StatusNotFound, "task not found")
		}

		return task, task.TenantID.String(), nil
	})

	populatorMW.RegisterGetter("durable-task", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		var taskID uuid.UUID
		if err := taskID.Scan(id); err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid durable task id")
		}

		var tenantId uuid.UUID
		if err := tenantId.Scan(parentId); err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid tenant id")
		}

		if run, tenantID, err := v2RunGetter(ctx, config, taskID); err != nil || run != nil {
			return run, tenantID, err
		}

		// lookup here to see if the task is a dag orchestrator
		coreDBTask, err := config.V1.Tasks().GetTaskByExternalId(ctx, tenantId, taskID, false)

		if coreDBTask != nil && err == nil && coreDBTask.IsDagOrchestrator {
			return &sqlcv1.V1TasksOlap{
				TenantID:          tenantId,
				ID:                coreDBTask.ID,
				InsertedAt:        coreDBTask.InsertedAt,
				ExternalID:        coreDBTask.ExternalID,
				StepID:            coreDBTask.StepID,
				WorkflowID:        coreDBTask.WorkflowID,
				WorkflowRunID:     coreDBTask.WorkflowRunID,
				WorkflowVersionID: coreDBTask.WorkflowVersionID,
				DagID:             coreDBTask.DagID,
				DagInsertedAt:     coreDBTask.DagInsertedAt,
			}, tenantId.String(), nil
		}

		task, err := config.V1.OLAP().ReadTaskRun(ctx, taskID)
		if err != nil {
			return nil, "", err
		}

		if task == nil {
			return nil, "", echo.NewHTTPError(http.StatusNotFound, "durable task not found")
		}

		return task, task.TenantID.String(), nil
	})

	populatorMW.RegisterGetter("v1-workflow-run", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		// Validate UUID early to avoid panics deeper in the stack.
		var workflowRunID uuid.UUID
		if err := workflowRunID.Scan(id); err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid workflow run id")
		}

		if run, tenantID, err := v2RunGetter(context.Background(), config, workflowRunID); err != nil || run != nil {
			return run, tenantID, err
		}

		workflowRun, err := t.config.V1.OLAP().ReadWorkflowRun(context.Background(), workflowRunID)

		if err != nil {
			return nil, "", err
		}

		return workflowRun, workflowRun.WorkflowRun.TenantID.String(), nil
	})

	populatorMW.RegisterGetter("v1-filter", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		idUuid, err := uuid.Parse(id)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid filter id")
		}

		parentIdUuid, err := uuid.Parse(parentId)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid tenant id")
		}

		filter, err := t.config.V1.Filters().GetFilter(
			context.Background(),
			parentIdUuid,
			idUuid,
		)

		if err != nil {
			return nil, "", err
		}

		return filter, filter.TenantID.String(), nil
	})

	populatorMW.RegisterGetter("v1-event", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		idUuid, err := uuid.Parse(id)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid event id")
		}

		parentIdUuid, err := uuid.Parse(parentId)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid tenant id")
		}

		// a v2 tenant's event: from the log, the chunks around its id's time
		if config.V2 != nil && config.V2.Tenants().IsV2(context.Background(), parentIdUuid) {
			ev, err := config.V2.OLAP().GetEvent(context.Background(), parentIdUuid, idUuid, true)

			if err != nil {
				return nil, "", err
			}

			if ev == nil {
				return nil, "", echo.NewHTTPError(http.StatusNotFound, "event not found")
			}

			return ev, ev.TenantID.String(), nil
		}

		event, err := t.config.V1.OLAP().GetEventWithPayload(
			context.Background(),
			idUuid,
			parentIdUuid,
		)

		if err != nil {
			return nil, "", err
		}

		return event, event.TenantID.String(), nil
	})

	populatorMW.RegisterGetter("v1-webhook", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		parentIdUuid, err := uuid.Parse(parentId)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid tenant id")
		}

		webhook, err := t.config.V1.Webhooks().GetWebhook(
			context.Background(),
			parentIdUuid,
			id,
		)

		if err != nil {
			return nil, "", err
		}

		return webhook, webhook.TenantID.String(), nil
	})

	// The endpoint route carries no tenant id, so the endpoint is resolved by id alone and its
	// tenant is returned as the parent for the populator to load and authz to check.
	populatorMW.RegisterGetter("v1-serverless-endpoint", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		idUuid, err := uuid.Parse(id)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid serverless endpoint id")
		}

		endpoint, err := t.config.V1.Serverless().Endpoints().GetById(
			context.Background(),
			idUuid,
		)

		if err != nil {
			return nil, "", err
		}

		return endpoint, endpoint.TenantID.String(), nil
	})

	populatorMW.RegisterGetter("v1-sandbox-provider", func(config *server.ServerConfig, parentId, id string) (result interface{}, uniqueParentId string, err error) {
		idUuid, err := uuid.Parse(id)

		if err != nil {
			return nil, "", echo.NewHTTPError(http.StatusBadRequest, "invalid sandbox provider id")
		}

		provider, err := t.config.V1.Sandbox().GetProviderById(context.Background(), idUuid)

		if err != nil {
			return nil, "", err
		}

		return provider, provider.TenantID.String(), nil
	})

	authnMW := authn.NewAuthN(t.config)
	authzMW, err := authz.NewAuthZ(t.config)
	if err != nil {
		return nil, err
	}

	mw, err := hatchetmiddleware.NewMiddlewareHandler(spec)

	if err != nil {
		return nil, err
	}
	mw.Use(headers.Middleware())
	mw.Use(populatorMW.Middleware)
	mw.Use(authnMW.Middleware)
	mw.Use(authzMW.Middleware)
	// Must stay after authn and authz: only requests authorized for the tenant may consume its bucket.
	mw.Use(ratelimit.NewTaskStatsMiddleware(
		rate.Limit(t.config.Runtime.TaskStatsRateLimit),
		t.config.Runtime.TaskStatsRateLimitBurst,
	))
	for _, m := range t.additionalMiddlewares {
		mw.Use(m)
	}

	allHatchetMiddleware, err := mw.Middleware()

	if err != nil {
		return nil, err
	}

	loggerMiddleware := middleware.RequestLoggerWithConfig(middleware.RequestLoggerConfig{
		// The error handler runs inside the logger so the logged status is the one actually
		// written (e.g. 429), not the 200 a not-yet-handled error would show.
		HandleError:  true,
		LogStatus:    true,
		LogError:     true,
		LogLatency:   true,
		LogRemoteIP:  true,
		LogHost:      true,
		LogMethod:    true,
		LogURIPath:   true,
		LogUserAgent: true,
		LogValuesFunc: func(c echo.Context, v middleware.RequestLoggerValues) error {
			statusCode := v.Status
			if v.Error != nil && statusCode == http.StatusOK {
				statusCode = http.StatusInternalServerError
			}

			level := accessLogLevel(statusCode)

			e := t.config.Logger.WithLevel(level)

			if level == zerolog.ErrorLevel {
				e = e.Err(v.Error)
			}

			e.
				Dur("latency", v.Latency).
				Int("status", statusCode).
				Str("method", v.Method).
				Str("uri", v.URIPath).
				Str("user_agent", v.UserAgent).
				Str("remote_ip", v.RemoteIP).
				Str("host", v.Host).
				Msg("API")

			return nil
		},
	})

	rateLimitMW := ratelimit.NewRateLimitMiddleware(t.config, spec)
	webhookRateLimitMW := hatchetmiddleware.WebhookRateLimitMiddleware(
		rate.Limit(t.config.Runtime.WebhookRateLimit),
		t.config.Runtime.WebhookRateLimitBurst,
		t.config.Logger,
	)
	otelMW := telemetry.NewOTelMiddleware(t.config)

	// register echo middleware
	g.Use(
		loggerMiddleware,
		middleware.Recover(),
		rateLimitMW.Middleware(),
		webhookRateLimitMW,
		otelMW.Middleware(),
		otelMW.QueryParamMiddleware(),
		otelMW.ErrorStatusMiddleware(),
		allHatchetMiddleware,
	)

	return populatorMW, nil
}

// accessLogLevel resolves the log level for an API access log entry.
// A 499 (client closed request) is the client's outcome, not a server fault, so it logs
// at info.
func accessLogLevel(status int) zerolog.Level {
	switch {
	case status == hatchetmiddleware.StatusClientClosedRequest:
		return zerolog.InfoLevel
	case status >= http.StatusInternalServerError:
		return zerolog.ErrorLevel
	case status >= http.StatusBadRequest:
		return zerolog.WarnLevel
	default:
		return zerolog.InfoLevel
	}
}

// v2RunGetter is the populator's v2 path for a task or workflow run id (05b-olap-core.md): the run
// from the core views when some tenant is on v2 and the row's tenant is one of them; (nil, "", nil)
// otherwise, and the v1 lookup follows.
func v2RunGetter(ctx context.Context, config *server.ServerConfig, id uuid.UUID) (interface{}, string, error) {
	if config.V2 == nil || !config.V2.Tenants().Any(ctx) {
		return nil, "", nil
	}

	run, err := config.V2.OLAP().GetRun(ctx, id, false)

	if err != nil {
		return nil, "", err
	}

	if run == nil || !config.V2.Tenants().IsV2(ctx, run.TenantID) {
		return nil, "", nil
	}

	return run, run.TenantID.String(), nil
}
