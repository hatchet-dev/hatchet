package shardenrollment

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/auth/exchangetoken"
	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/shardmanaged"
	"github.com/hatchet-dev/hatchet/pkg/shardpair"
	"github.com/hatchet-dev/hatchet/pkg/shardstream"
)

const (
	cloudOrigin = "https://cloud.hatchet.run"
	streamURL   = "https://shards.hatchet.run" + shardstream.Path
)

var (
	errRejected     = errors.New("Cloud rejected the enrollment")
	errInvalidSetup = fmt.Errorf("%w. Verify the installation and reissue the token.", errRejected)
	errInactive     = fmt.Errorf("%w: token expired, cancelled or replaced", errRejected)
	errConflict     = errors.New("Cloud reported identity conflicts; resolve them before retrying setup")
	errUncertain    = errors.New("could not confirm Cloud enrollment")
)

type challenge struct {
	ExchangeConfig
	OrganizationID uuid.UUID `json:"organizationId"`
	ShardID        uuid.UUID `json:"shardId"`
	Challenge      string    `json:"challenge"`
	StreamURL      string    `json:"streamUrl"`
	unconsumed     bool
}

type attempt struct {
	client *http.Client
	key    ed25519.PrivateKey
	id     uuid.UUID
	token  string
}

func newAttempt(transport http.RoundTripper, key ed25519.PrivateKey, token string) attempt {
	return attempt{
		client: &http.Client{
			Timeout:       time.Minute,
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		key:   key,
		token: token,
		id:    uuid.NewHash(sha256.New(), uuid.NameSpaceURL, []byte("hatchet:enrollment:v1:"+token), 8),
	}
}

func (a attempt) post(ctx context.Context, path string, body, response any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cloudOrigin+"/api/v1/control-plane/shard-enrollment/"+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return errUncertain
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		// A gateway denial is not proof that an earlier import did not commit.
		// Cloud retains consumed approvals for authenticated recovery.
		if resp.Header.Get("X-Hatchet-Enrollment") == "inactive" {
			return errInactive
		}
		return errInvalidSetup
	case http.StatusRequestEntityTooLarge:
		return fmt.Errorf("%w. The request exceeds the server's size limit (HTTP 413).", errRejected)
	case http.StatusBadRequest, http.StatusForbidden, http.StatusConflict:
		return errInvalidSetup
	case http.StatusOK:
		if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(response); err == nil {
			if c, ok := response.(*challenge); ok {
				c.unconsumed = resp.Header.Get("X-Hatchet-Enrollment") == "unconsumed"
			}
			return nil
		}
	}
	return errUncertain
}

func (a attempt) preflight(ctx context.Context) (*challenge, error) {
	var c challenge
	err := a.post(ctx, "challenge", map[string]any{
		"publicKey": base64.RawURLEncoding.EncodeToString(a.key.Public().(ed25519.PublicKey)),
		"attemptId": a.id,
	}, &c)
	if err != nil {
		return nil, err
	}
	nonce, err := base64.RawURLEncoding.DecodeString(c.Challenge)
	if err != nil || len(nonce) != 32 || c.ShardID == uuid.Nil || c.OrganizationID == uuid.Nil ||
		(c.StreamURL != streamURL && c.StreamURL != cloudOrigin+shardstream.Path) ||
		c.Issuer != cloudOrigin || c.Audience != shardpair.Audience(cloudOrigin, c.ShardID) {
		return nil, errUncertain
	}
	// A control plane predating frontendUrl served the dashboard at the
	// pinned issuer. This also lets a pending attempt resume during rollout.
	if c.FrontendURL == "" {
		c.FrontendURL = c.Issuer
	}
	if _, err := c.Verifier(); err != nil {
		return nil, errUncertain
	}
	return &c, nil
}

// Verifier requires a verified Cloud account for this installation's audience.
func (c ExchangeConfig) Verifier() (exchangetoken.ExchangeTokenClient, error) {
	// The authenticated challenge supplies one exact browser origin, never a
	// wildcard CORS rule, a URL with credentials, or an arbitrary redirect path.
	u, err := url.Parse(c.FrontendURL)
	if err != nil || u.Hostname() == "" || c.FrontendURL != "https://"+u.Host || strings.Contains(u.Host, "*") {
		return nil, errors.New("invalid Cloud dashboard origin")
	}
	handle, err := encryption.InsecureHandleFromBytes([]byte(c.PublicKeyset))
	if err != nil {
		return nil, err
	}
	return exchangetoken.NewExchangeTokenClient(handle, &exchangetoken.ExchangeTokenOpts{
		Issuer: c.Issuer, Audience: c.Audience, RequireVerifiedEmail: true,
	})
}

type handoff struct {
	credential  string
	OwnerAccess shardmanaged.OwnerAccess `json:"ownerAccess"`
}

func (a attempt) submit(ctx context.Context, c *challenge, snapshot json.RawMessage) (*handoff, error) {
	// Derive the same high-entropy bearer after a crash. Cloud only receives
	// its digest and cannot rotate it on a lost-response retry.
	mac := hmac.New(sha256.New, a.key.Seed())
	mac.Write([]byte("hatchet:stream:v1:" + a.id.String() + ":" + c.ShardID.String()))
	credential := "hss_" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	sum := sha256.Sum256([]byte(credential))
	digest := base64.RawURLEncoding.EncodeToString(sum[:])
	message := shardpair.Message(c.OrganizationID, c.ShardID, a.id, c.Challenge, digest, snapshot)
	var result struct {
		handoff
		Status    string    `json:"status"`
		ShardID   uuid.UUID `json:"shardId"`
		Conflicts []struct {
			Kind string    `json:"kind"`
			ID   uuid.UUID `json:"id"`
		} `json:"conflicts"`
	}
	err := a.post(ctx, "import", map[string]any{
		"snapshot": snapshot, "attemptId": a.id, "challenge": c.Challenge,
		"streamDigest": digest, "signature": base64.RawURLEncoding.EncodeToString(ed25519.Sign(a.key, message)),
	}, &result)
	if err != nil {
		return nil, err
	}
	if result.ShardID != c.ShardID {
		return nil, errUncertain
	}
	switch result.Status {
	case "aborted":
		if len(result.Conflicts) > 0 {
			first := result.Conflicts[0]
			return nil, fmt.Errorf("%w (first conflict: %q, record %s)", errConflict, first.Kind, first.ID)
		}
		return nil, errConflict
	case "committed", "already_imported":
		result.credential = credential
		return &result.handoff, nil
	default:
		return nil, errUncertain
	}
}
