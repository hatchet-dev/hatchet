package cli

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/spf13/cobra"

	"github.com/hatchet-dev/hatchet/cmd/hatchet-cli/cli/internal/config/cli"
	"github.com/hatchet-dev/hatchet/cmd/hatchet-cli/cli/internal/styles"
	cliconfig "github.com/hatchet-dev/hatchet/pkg/config/cli"
	"github.com/hatchet-dev/hatchet/pkg/config/loader/loaderutils"
)

const (
	defaultLoginHost = "https://cloud.hatchet.run"
	loginTimeout     = 5 * time.Minute

	// legacyCloudHostname is still saved in profiles, but its dashboard can no longer approve logins.
	legacyCloudHostname = "cloud.onhatchet.run"

	// loginTokenIdField marks a profile whose token 'hatchet login' created, so logout revokes only those.
	loginTokenIdField = "loginTokenId"

	// loginDashboardURLField is the --host a profile logged in through. The token only carries the API
	// address, which differs from the dashboard's when the dashboard is served under a base path.
	loginDashboardURLField = "loginDashboardURL"
)

var loginCmd = &cobra.Command{
	Use:   "login [profile]",
	Args:  cobra.MaximumNArgs(1),
	Short: "Create or renew a profile by approving an API token in the browser",
	Long: `Open the Hatchet dashboard in your browser, where you sign in, pick a tenant, and approve a new API token.
The token is handed back to the CLI and saved as a profile for that tenant.

With a profile name, login renews that profile: it logs in through the same dashboard with its tenant
preselected, and revokes the token it replaces. Without one, it renews the default profile if one is set.
Otherwise, or with --host, it logs in to --host (Hatchet Cloud by default) and saves a profile named after
the tenant you pick.

Login never makes a profile the default; run 'hatchet profile set-default' for that.`,
	Example: `  # Renew the default profile, or log in to Hatchet Cloud when none is set
  hatchet login

  # Log in to a self-hosted Hatchet instance and name the profile
  hatchet login production --host https://hatchet.example.com

  # Renew a specific profile
  hatchet login production`,
	Run: func(cmd *cobra.Command, args []string) {
		host, _ := cmd.Flags().GetString("host")
		name := profileArg(cmd, args)
		tenant, _ := cmd.Flags().GetString("tenant")
		tlsStrategy, _ := cmd.Flags().GetString("tls-strategy")
		hostSet := cmd.Flags().Changed("host")

		// --host alone means a new server, so only a bare login falls back to the default profile
		if name == "" && !hostSet {
			name = cli.Profiles.GetDefaultProfile()
		}

		var renewing *cliconfig.Profile

		if name != "" {
			if existing, err := cli.Profiles.GetProfileMetadata(name); err == nil {
				renewing = existing

				if !hostSet {
					host = cli.Profiles.ProfileExtra(name, loginDashboardURLField)

					// profiles added before login saved the dashboard URL, or through 'hatchet profile add'
					if host == "" {
						host = existing.ApiServerURL
					}
				}

				if tenant == "" {
					tenant = existing.TenantId
				}
			}
		}

		if tenant != "" {
			if _, err := uuid.Parse(tenant); err != nil {
				cli.Logger.Fatalf("--tenant must be a tenant id: %v", err)
			}
		}

		host = currentLoginHost(host)

		token, err := loginWithBrowser(cmd.Context(), host, tenant)
		if err != nil {
			cli.Logger.Fatalf("could not log in: %v", err)
		}

		conf, err := loaderutils.GetConfFromJWT(token)
		if err != nil {
			cli.Logger.Fatalf("invalid token provided: %v", err)
		}

		// probing again would ask to confirm a plaintext endpoint, which fails without a terminal
		if tlsStrategy == "" && renewing != nil && renewing.GrpcHostPort == conf.GrpcBroadcastAddress {
			tlsStrategy = renewing.TLSStrategy
		}

		profile, err := getProfileFromToken(cmd, token, name, tlsStrategy)
		if err != nil {
			cli.Logger.Fatalf("could not get profile from token: %v", err)
		}

		name = profile.Name
		action := "added"

		var previous *savedLogin

		if existing, err := cli.Profiles.GetProfileMetadata(name); err == nil {
			// replacing is how an expired login is renewed, but a profile for another tenant is left alone
			if existing.TenantId != profile.TenantId {
				cli.Logger.Fatalf("profile '%s' belongs to another tenant. Pass a profile name to save this login under a different name. The new token stays valid until you revoke it from the API Tokens page of the tenant settings", name)
			}

			previous = readSavedLogin(name)
			action = "updated"
		}

		extra := map[string]any{
			loginTokenIdField:      conf.TokenId,
			loginDashboardURLField: strings.TrimRight(strings.TrimSpace(host), "/"),
		}

		if err := cli.Profiles.UpsertProfile(name, profile, extra); err != nil {
			cli.Logger.Fatalf("could not save profile: %v", err)
		}

		// revoked only once the new token is saved, so a failed save leaves the previous token working
		revokeOrWarn(cmd, previous)

		fmt.Println(profileActionView(action, name))

		printPlaintextTokenWarning()
	},
}

var logoutCmd = &cobra.Command{
	Use:   "logout [profile]",
	Args:  cobra.MaximumNArgs(1),
	Short: "Revoke a profile's token and remove the profile",
	Long: `Revoke the API token 'hatchet login' created for a profile, then remove the profile.
Without a profile, logout uses the default profile, or the only profile, and asks only when that is ambiguous.
A profile whose token was added with 'hatchet profile add' is removed, but its token stays valid.`,
	Example: `  # Log out of the default profile
  hatchet logout

  # Log out of a specific profile
  hatchet logout production`,
	Run: func(cmd *cobra.Command, args []string) {
		name := profileArg(cmd, args)

		if name == "" {
			name = selectProfileForm(true)

			if name == "" {
				cli.Logger.Info("No profile selected, exiting")
				return
			}
		}

		if _, err := cli.Profiles.GetProfileMetadata(name); err != nil {
			cli.Logger.Fatalf("could not find profile: %v", err)
		}

		revokeOrWarn(cmd, readSavedLogin(name))

		if err := cli.Profiles.RemoveProfile(name); err != nil {
			cli.Logger.Fatalf("could not remove profile: %v", err)
		}

		fmt.Println(profileActionView("removed", name))
	},
}

func init() {
	rootCmd.AddCommand(loginCmd)
	rootCmd.AddCommand(logoutCmd)

	loginCmd.Flags().String("host", defaultLoginHost, "URL of the Hatchet dashboard to log in to (defaults to the dashboard the profile last logged in through, then Hatchet Cloud)")
	loginCmd.Flags().StringP("name", "n", "", "Same as the profile argument")
	loginCmd.Flags().String("tenant", "", "Tenant id to preselect on the approval page")
	loginCmd.Flags().String("tls-strategy", "", "TLS strategy for the profile: tls or none (when not set, kept from the profile being renewed, otherwise detected)")

	logoutCmd.Flags().StringP("name", "n", "", "Same as the profile argument")
}

// profileArg reads the profile from the first argument, or from --name, which the profile commands use.
func profileArg(cmd *cobra.Command, args []string) string {
	name, _ := cmd.Flags().GetString("name")

	if len(args) == 0 {
		return name
	}

	if name != "" && name != args[0] {
		cli.Logger.Fatalf("got profile '%s' as an argument and '%s' from --name; pass only one", args[0], name)
	}

	return args[0]
}

// savedLogin is a profile's token as stored before login overwrites it, so it can still be revoked afterwards.
type savedLogin struct {
	name       string
	profile    *cliconfig.Profile
	recordedId string
}

// readSavedLogin returns nil, after warning, when the token cannot be read, since it then cannot be revoked.
func readSavedLogin(name string) *savedLogin {
	profile, err := cli.Profiles.GetProfile(name)
	if err != nil {
		cli.Logger.Warnf("could not read the token of profile '%s', so it was not revoked: %v", name, err)
		return nil
	}

	return &savedLogin{name: name, profile: profile, recordedId: cli.Profiles.ProfileExtra(name, loginTokenIdField)}
}

func revokeOrWarn(cmd *cobra.Command, saved *savedLogin) {
	if saved == nil {
		return
	}

	name := saved.name
	revoked, err := revokeLoginToken(cmd, saved)

	switch {
	case err != nil:
		cli.Logger.Warnf("could not revoke the token of profile '%s': %v. Revoke it from the API Tokens page of the tenant settings", name, err)
	case revoked:
		fmt.Println(styles.SuccessMessage(fmt.Sprintf("Revoked the token of profile '%s'", name)))
	default:
		fmt.Println(styles.InfoMessage(fmt.Sprintf("The token of profile '%s' was not created by 'hatchet login', so it was left valid", name)))
	}
}

// revokeLoginToken revokes the profile's token only when 'hatchet login' created it. The recorded
// id must still match the token, because 'hatchet profile update' can swap the token in and keeps the
// fields it does not know about.
func revokeLoginToken(cmd *cobra.Command, saved *savedLogin) (bool, error) {
	profile := saved.profile
	recorded := saved.recordedId
	if recorded == "" {
		return false, nil
	}

	conf, err := loaderutils.GetConfFromJWT(profile.Token)
	if err != nil || conf.TokenId != recorded {
		return false, nil
	}

	tokenId, err := uuid.Parse(recorded)
	if err != nil {
		return false, nil
	}

	nopLogger := zerolog.Nop()

	client, err := newClientFromProfileOnly(profile, &nopLogger)
	if err != nil {
		return false, err
	}

	resp, err := client.API().ApiTokenUpdateRevokeWithResponse(cmd.Context(), tokenId, cliSourceEditor(cmd))
	if err != nil {
		return false, err
	}

	switch resp.StatusCode() {
	case http.StatusNoContent:
		return true, nil
	case http.StatusForbidden:
		// authn answers 403 for a token it no longer accepts
		return false, errors.New("the server rejected the token, which may already be revoked or expired")
	case http.StatusUnauthorized:
		// servers released before tokens could revoke themselves deny the call
		return false, errors.New("this Hatchet server does not let a token revoke itself")
	default:
		return false, fmt.Errorf("unexpected %d response from the server", resp.StatusCode())
	}
}

func loginWithBrowser(ctx context.Context, host, tenant string) (string, error) {
	state, err := randomLoginState()
	if err != nil {
		return "", err
	}

	// 127.0.0.1 rather than localhost: the dashboard sends the browser to that exact origin, and the
	// callback checks the Origin header against it
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("could not listen for the login callback: %w", err)
	}

	port := listener.Addr().(*net.TCPAddr).Port

	authorizeURL, err := cliAuthorizeURL(host, port, state, tenant)
	if err != nil {
		listener.Close()
		return "", err
	}

	tokens := make(chan string, 1)
	server := &http.Server{
		Handler:           loginCallbackHandler(state, port, tokens),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() { _ = server.Serve(listener) }()

	defer func() {
		// lets the browser's callback request finish so its tab shows that the login worked
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	fmt.Printf("Redirecting you to %s to log in\n", styles.URL(authorizeURL))
	openBrowser(authorizeURL)
	fmt.Println("Waiting for approval in the browser (press Ctrl+C to cancel)...")

	select {
	case token := <-tokens:
		return token, nil
	case <-time.After(loginTimeout):
		return "", errors.New("timed out waiting for approval in the browser")
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func currentLoginHost(host string) string {
	u, err := url.Parse(strings.TrimSpace(host))
	if err != nil || !strings.EqualFold(u.Hostname(), legacyCloudHostname) {
		return host
	}

	return defaultLoginHost
}

func cliAuthorizeURL(host string, port int, state, tenant string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(host))
	if err != nil {
		return "", fmt.Errorf("invalid --host: %w", err)
	}

	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid --host %q: expected a URL such as %s", host, defaultLoginHost)
	}

	// path.Join keeps a dashboard served under a base path working
	u.Path = path.Join("/", u.Path, "cli", "authorize")
	u.RawQuery = ""
	u.Fragment = ""

	q := url.Values{}
	q.Set("name", loginTokenName())
	q.Set("port", strconv.Itoa(port))
	q.Set("state", state)

	if tenant != "" {
		q.Set("tenant", tenant)
	}

	u.RawQuery = q.Encode()

	return u.String(), nil
}

func loginTokenName() string {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		return "hatchet-cli"
	}

	return fmt.Sprintf("hatchet-cli (%s)", hostname)
}

func randomLoginState() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}

	return base64.RawURLEncoding.EncodeToString(b), nil
}

// loginCallbackHandler receives the token the dashboard approved. The dashboard puts it in the URL
// fragment, which never reaches a server or its logs; the served page reads it and posts it back to
// this same origin.
func loginCallbackHandler(state string, port int, tokens chan<- string) http.Handler {
	origin := fmt.Sprintf("http://127.0.0.1:%d", port)

	var once sync.Once

	mux := http.NewServeMux()

	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		_, _ = io.WriteString(w, loginCallbackPage)
	})

	mux.HandleFunc("POST /callback", func(w http.ResponseWriter, r *http.Request) {
		// other sites can post here too, so only the page served above is accepted
		if r.Header.Get("Origin") != origin {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		var body struct {
			State string `json:"state"`
			Token string `json:"token"`
		}

		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}

		if subtle.ConstantTimeCompare([]byte(body.State), []byte(state)) != 1 || body.Token == "" {
			http.Error(w, "invalid state", http.StatusBadRequest)
			return
		}

		delivered := false
		once.Do(func() {
			tokens <- body.Token
			delivered = true
		})

		if !delivered {
			http.Error(w, "already logged in", http.StatusConflict)
			return
		}

		w.WriteHeader(http.StatusNoContent)
	})

	return mux
}

const loginCallbackPage = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Hatchet CLI login</title>
<style>
  body { margin: 0; height: 100vh; display: flex; align-items: center; justify-content: center; font-family: system-ui, sans-serif; background: #0a0a0b; color: #e4e4e7; }
  main { max-width: 28rem; padding: 2rem; text-align: center; }
  h1 { font-size: 1.25rem; font-weight: 600; }
  p { color: #a1a1aa; line-height: 1.5; }
</style>
</head>
<body>
<main>
  <h1 id="title">Finishing login...</h1>
  <p id="detail"></p>
</main>
<script>
  const params = new URLSearchParams(location.hash.slice(1));
  history.replaceState(null, "", location.pathname);

  const show = (title, detail) => {
    document.getElementById("title").textContent = title;
    document.getElementById("detail").textContent = detail;
  };

  if (!params.get("token")) {
    show("Nothing to do here", "You can close this tab.");
  } else {
    fetch("/callback", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ state: params.get("state") || "", token: params.get("token") }),
    })
      .then((res) => res.ok
        ? show("You're logged in", "You can close this tab and return to your terminal.")
        : show("Login failed", "The CLI did not accept this login. Run hatchet login again."))
      .catch(() => show("Login failed", "Could not reach the CLI. Run hatchet login again."));
  }
</script>
</body>
</html>
`
