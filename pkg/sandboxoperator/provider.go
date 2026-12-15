package sandboxoperator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/operator/safeclient"
)

type Instance struct {
	ID     string
	Token  string
	Domain string
}

type CreateOpts struct {
	Template     string
	FromSnapshot string
	IdleTTL      time.Duration
	Metadata     map[string]string
	Resources    *Resources
	Egress       *Egress
	Env          map[string]string
}

type CommandOutput struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exitCode"`
}

type Entry struct {
	Name         string     `json:"name"`
	Path         string     `json:"path"`
	Type         string     `json:"type"`
	Size         int64      `json:"size"`
	Mode         uint32     `json:"mode"`
	Permissions  string     `json:"permissions"`
	ModifiedTime *time.Time `json:"modifiedTime,omitempty"`
}

var (
	ErrGone       = errors.New("sandbox instance is gone")
	ErrNotFound   = errors.New("not found")
	ErrLostResult = errors.New("the turn ran but its result was lost before it could be recorded; it cannot be retried safely")
)

type Provider interface {
	Workdir() string
	Create(ctx context.Context, opts CreateOpts) (Instance, error)
	Connect(ctx context.Context, id string, idleTTL time.Duration) (Instance, error)
	Exec(ctx context.Context, inst Instance, cmd string, timeout time.Duration) (CommandOutput, error)
	Read(ctx context.Context, inst Instance, path string, maxBytes int64) ([]byte, error)
	Write(ctx context.Context, inst Instance, path string, data []byte) error
	List(ctx context.Context, inst Instance, path string, depth int) ([]Entry, error)
	Stat(ctx context.Context, inst Instance, path string) (Entry, error)
	Snapshot(ctx context.Context, inst Instance) (string, error)
	DeleteSnapshot(ctx context.Context, externalID string) error
	Destroy(ctx context.Context, inst Instance) error
	Live(ctx context.Context) (map[string]time.Time, error)
}

type ProviderFactory func(apiKey string, config json.RawMessage, dialer safeclient.Dialer, l *zerolog.Logger) (Provider, error)

var factories = map[enums.V1SandboxProviderKind]ProviderFactory{}

func RegisterProvider(kind enums.V1SandboxProviderKind, f ProviderFactory) {
	factories[kind] = f
}

type ErrProviderNotImplemented struct {
	Kind enums.V1SandboxProviderKind
}

func (e ErrProviderNotImplemented) Error() string {
	return fmt.Sprintf("sandbox provider kind %s is not available on this operator yet", e.Kind)
}

func NewProvider(kind enums.V1SandboxProviderKind, apiKey string, config json.RawMessage, dialer safeclient.Dialer, l *zerolog.Logger) (Provider, error) {
	f, ok := factories[kind]
	if !ok {
		return nil, ErrProviderNotImplemented{Kind: kind}
	}
	return f(apiKey, config, dialer, l)
}

func NewHTTPClient(dialer safeclient.Dialer, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{DialContext: dialer.DialContext, ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 8, IdleConnTimeout: 90 * time.Second},
	}
}
