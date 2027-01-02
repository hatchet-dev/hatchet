package sandboxoperator

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/hatchet-dev/hatchet/pkg/auth/authz"
	"github.com/hatchet-dev/hatchet/pkg/repository"
)

const TaskName = repository.SandboxWorkflowName

const (
	CreateFn  = "$create"
	ConnectFn = "$connect"
	ListFn    = "$list"
	CommandFn = "$command"
	DestroyFn = "$destroy"
	DeleteFn  = "$delete"
	FsPrefix  = "$fs."
)

type TurnInput struct {
	SandboxID       string            `json:"sandboxId,omitempty"`
	Image           string            `json:"image,omitempty"`
	Fn              string            `json:"fn"`
	Input           json.RawMessage   `json:"input"`
	SnapshotID      string            `json:"snapshotId,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
	IdleTTLMs       int64             `json:"idleTtlMs,omitempty"`
	InheritMetadata bool              `json:"inheritMetadata,omitempty"`
	Resources       *Resources        `json:"resources,omitempty"`
	Egress          *Egress           `json:"egress,omitempty"`
	Grant           *Grant            `json:"grant,omitempty"`
}

type Grant struct {
	Session   GrantSession `json:"session"`
	Workflows []string     `json:"workflows"`
	MaxRuns   int32        `json:"maxRuns,omitempty"`
}

type GrantSession struct {
	ID       string            `json:"id"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

func (o *Grant) validate() error {
	if o.Session.ID == "" {
		return errors.New("grant.session.id is required")
	}
	if len(o.Workflows) == 0 {
		return errors.New("grant.workflows needs at least one workflow name")
	}
	if o.MaxRuns < 0 {
		return errors.New("grant.maxRuns cannot be negative")
	}
	return nil
}

func (o *Grant) runContext() authz.RunContext {
	return authz.RunContext{SessionID: o.Session.ID, SessionMetadata: o.Session.Metadata, Workflows: o.Workflows, MaxRuns: o.MaxRuns}
}

func EnvError(provider string, err error) error {
	return fmt.Errorf("could not set environment variables on %s: %w", provider, err)
}

// Egress is the outbound network policy of a sandbox. Exactly one list is
// non-nil. A non-nil Allow denies everything but its entries, so an empty
// Allow is deny-all. A non-nil Deny allows everything but its entries, so an
// empty Deny is allow-all. The lists are never omitted on marshal so that
// the mode survives a round trip through JSONB.
type Egress struct {
	Allow []string `json:"allow"`
	Deny  []string `json:"deny"`
}

var domainPattern = regexp.MustCompile(`^(\*\.)?([a-z0-9-]+\.)+[a-z0-9-]+$`)

func (e *Egress) validate() error {
	if (e.Allow == nil) == (e.Deny == nil) {
		return errors.New("egress: set exactly one of allow, deny")
	}
	entries := e.entries()
	for i, entry := range entries {
		entry = strings.ToLower(strings.TrimSpace(entry))
		entries[i] = entry
		if _, err := netip.ParseAddr(entry); err == nil {
			continue
		}
		if _, err := netip.ParsePrefix(entry); err == nil {
			continue
		}
		if domainPattern.MatchString(entry) {
			continue
		}
		return fmt.Errorf("egress: %q is not a domain, an IP address or a CIDR", entry)
	}
	return nil
}

func (e *Egress) entries() []string {
	if e.Allow != nil {
		return e.Allow
	}
	return e.Deny
}

func (e *Egress) DenyAll() bool  { return e.Allow != nil && len(e.Allow) == 0 }
func (e *Egress) AllowAll() bool { return e.Deny != nil && len(e.Deny) == 0 }

// Split sorts the policy's entries into canonical CIDRs and domains. A bare
// IP becomes a single-address CIDR. Both slices are non-nil.
func (e *Egress) Split() (cidrs, domains []string) {
	cidrs, domains = []string{}, []string{}
	for _, entry := range e.entries() {
		if addr, err := netip.ParseAddr(entry); err == nil {
			cidrs = append(cidrs, netip.PrefixFrom(addr, addr.BitLen()).String())
		} else if p, err := netip.ParsePrefix(entry); err == nil {
			cidrs = append(cidrs, p.Masked().String())
		} else {
			domains = append(domains, entry)
		}
	}
	return cidrs, domains
}

// withHost returns the policy with the host of addr added to its allow list.
// A policy with no allow list already reaches the host or denies it on purpose.
func (e *Egress) withHost(addr string) *Egress {
	if e == nil || e.Allow == nil {
		return e
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.ToLower(host)
	if host == "" || slices.Contains(e.Allow, host) {
		return e
	}
	return &Egress{Allow: append(slices.Clone(e.Allow), host)}
}

func (e *Egress) String() string {
	switch {
	case e.DenyAll():
		return "deny-all"
	case e.AllowAll():
		return "allow-all"
	case e.Allow != nil:
		return "allow " + strings.Join(e.Allow, ", ")
	default:
		return "deny " + strings.Join(e.Deny, ", ")
	}
}

func EgressError(provider string, e *Egress, err error) error {
	return fmt.Errorf("could not apply egress (%s) on %s: %w", e, provider, err)
}

type Resources struct {
	Vcpu      int   `json:"vcpu,omitempty"`
	MemoryMib int64 `json:"memoryMib,omitempty"`
	DiskMib   int64 `json:"diskMib,omitempty"`
}

func (r *Resources) validate() error {
	if r.Vcpu < 0 || r.MemoryMib < 0 || r.DiskMib < 0 {
		return errors.New("resources: vcpu, memoryMib and diskMib must be positive")
	}
	if r.Vcpu == 0 && r.MemoryMib == 0 && r.DiskMib == 0 {
		return errors.New("resources: set at least one of vcpu, memoryMib, diskMib")
	}
	return nil
}

func (r *Resources) String() string {
	var parts []string
	if r.Vcpu > 0 {
		parts = append(parts, fmt.Sprintf("%d vCPU", r.Vcpu))
	}
	if r.MemoryMib > 0 {
		parts = append(parts, mibString(r.MemoryMib)+" memory")
	}
	if r.DiskMib > 0 {
		parts = append(parts, mibString(r.DiskMib)+" disk")
	}
	return strings.Join(parts, ", ")
}

func mibString(mib int64) string {
	if mib%1024 == 0 {
		return fmt.Sprintf("%d GiB", mib/1024)
	}
	return fmt.Sprintf("%d MiB", mib)
}

func ResourcesError(provider string, r *Resources, err error) error {
	return fmt.Errorf("could not apply resources (%s) on %s: %w", r, provider, err)
}

func CeilGiB(mib int64) int {
	return int((mib + 1023) / 1024)
}

type TurnResult struct {
	Output     json.RawMessage  `json:"output"`
	SandboxID  string           `json:"sandboxId"`
	SnapshotID string           `json:"snapshotId,omitempty"`
	Timings    map[string]int64 `json:"timings,omitempty"`
}

type ListInput struct {
	SandboxID string            `json:"sandboxId,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

type SandboxInfo struct {
	SandboxID      string            `json:"sandboxId"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	Live           bool              `json:"live"`
	LatestSnapshot string            `json:"latestSnapshot,omitempty"`
	CreatedAt      time.Time         `json:"createdAt"`
	LastUsed       *time.Time        `json:"lastUsed,omitempty"`
}

type CommandInput struct {
	Cmd       string `json:"cmd"`
	TimeoutMs int64  `json:"timeoutMs,omitempty"`
}
