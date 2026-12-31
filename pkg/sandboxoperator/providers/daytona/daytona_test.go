//go:build !e2e && !load && !rampup && !integration

package daytona

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/sandboxoperator"
)

const toolboxHost = "toolbox.invalid"

// toolboxDialer is the only route to toolboxHost, whose name does not resolve.
type toolboxDialer struct {
	target string
}

func (d toolboxDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if addr != toolboxHost+":80" {
		return nil, &net.AddrError{Err: "unexpected address", Addr: addr}
	}
	return (&net.Dialer{}).DialContext(ctx, network, d.target)
}

func serveJSON(t *testing.T, routes map[string]string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	for pattern, body := range routes {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestToolboxCallsUseConfiguredDialer(t *testing.T) {
	const sandbox = `{"id":"sb1","organizationId":"org","name":"sb1","user":"daytona","env":{},"labels":{},"public":false,
		"networkBlockAll":false,"target":"region","cpu":1,"gpu":0,"memory":1,"disk":1,"state":"started",
		"toolboxProxyUrl":"http://` + toolboxHost + `/toolbox"}`
	const file = `{"name":"f","size":1,"isDir":false,"group":"g","owner":"o","mode":"0644","modTime":"","modifiedAt":"","permissions":"0644"}`

	api := serveJSON(t, map[string]string{"POST /sandbox": sandbox, "GET /sandbox/sb1": sandbox})
	t.Setenv("DAYTONA_API_URL", api.URL)
	toolbox := serveJSON(t, map[string]string{
		"POST /toolbox/sb1/files/folder":    ``,
		"POST /toolbox/sb1/process/execute": `{"exitCode":0,"result":"ok"}`,
		"GET /toolbox/sb1/files/download":   `x`,
		"POST /toolbox/sb1/files/upload":    `{}`,
		"GET /toolbox/sb1/files":            `[` + file + `]`,
		"GET /toolbox/sb1/files/info":       file,
	})

	for _, source := range []string{"create", "get"} {
		t.Run(source, func(t *testing.T) {
			l := zerolog.Nop()
			p, err := New("key", nil, toolboxDialer{target: toolbox.Listener.Addr().String()}, &l)
			require.NoError(t, err)

			inst := sandboxoperator.Instance{ID: "sb1"}
			if source == "create" {
				inst, err = p.Create(t.Context(), sandboxoperator.CreateOpts{})
				require.NoError(t, err)
			}

			_, err = p.Exec(t.Context(), inst, "true", time.Second)
			assert.NoError(t, err)
			_, err = p.Read(t.Context(), inst, "f", 1)
			assert.NoError(t, err)
			assert.NoError(t, p.Write(t.Context(), inst, "f", []byte("x")))
			_, err = p.List(t.Context(), inst, ".", 1)
			assert.NoError(t, err)
			_, err = p.Stat(t.Context(), inst, "f")
			assert.NoError(t, err)
		})
	}
}
