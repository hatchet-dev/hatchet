package authz

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
)

const (
	// AllCapabilities is what tokens stored without capabilities resolve to, so adding capabilities never narrows them.
	AllCapabilities = "all"

	// ReadOnlyCapability is what read-only tokens stored without capabilities resolve to.
	ReadOnlyCapability = "read-only"

	RunTokenCapability = "run-token"

	WorkerCapability = "worker"

	bearerScheme = "bearerAuth"
)

// TokenCapabilities resolves what a stored token holds; nil means it predates capabilities.
func TokenCapabilities(stored []string, readOnly bool) []string {
	switch {
	case stored != nil:
		return stored
	case readOnly:
		return []string{ReadOnlyCapability}
	default:
		return []string{AllCapabilities}
	}
}

// tokenFile maps token capabilities to the REST operations and gRPC procedures they grant.
//
//	unavailable:
//	  rest: [ApiTokenCreate, ApiTokenUpdateRevoke]
//	self:
//	  rest: [ApiTokenUpdateRevoke]
//	capabilities:
//	  all:
//	    rest: ["*"]
//	    grpc: ["*"]
//	  runs:trigger:
//	    rest: [V1WorkflowRunCreate]
//	    grpc: [/v1.AdminService/TriggerWorkflowRun]
type tokenFile struct {
	Unavailable struct {
		REST []string `yaml:"rest"`
	} `yaml:"unavailable"`
	Self struct {
		REST []string `yaml:"rest"`
	} `yaml:"self"`
	Capabilities map[string]struct {
		Inherits    []string `yaml:"inherits"`
		REST        []string `yaml:"rest"`
		GRPC        []string `yaml:"grpc"`
		Bundle      bool     `yaml:"bundle"`
		Label       string   `yaml:"label"`
		Description string   `yaml:"description"`
		Group       string   `yaml:"group"`
		Extension   string   `yaml:"extension"`
	} `yaml:"capabilities"`
}

type CapabilityInfo struct {
	Name        string
	Label       string
	Description string
	Group       string
	Bundle      bool
	// the listed, non-bundle capabilities granted through inheritance; for a bundle, every one it stands for
	Includes []string
}

// TokenPermissions decides every call a tenant API token makes, over REST and gRPC, from its capabilities.
type TokenPermissions struct {
	rest        grantGraph
	grpc        grantGraph
	unavailable map[string]struct{} // lower-cased REST operation ids
	self        map[string]struct{} // lower-cased unavailable REST operation ids a token may still call on itself
	info        []CapabilityInfo    // file order, without Includes
	extension   extensionTargets
}

func LoadTokenPermissions(yamlBytes []byte, spec *openapi3.T, services ...protoreflect.ServiceDescriptor) (*TokenPermissions, error) {
	if spec == nil {
		return nil, fmt.Errorf("authz: an OpenAPI spec is required to load token permissions")
	}

	var f tokenFile
	if err := yaml.Unmarshal(yamlBytes, &f); err != nil {
		return nil, err
	}

	p := &TokenPermissions{rest: grantGraph{}, grpc: grantGraph{}, unavailable: map[string]struct{}{}, self: map[string]struct{}{}}

	extensionTags := map[string]string{}

	for name, c := range f.Capabilities {
		p.rest[name] = &grantDef{inherits: c.Inherits, grants: c.REST}
		p.grpc[name] = &grantDef{inherits: c.Inherits, grants: c.GRPC}
		extensionTags[name] = c.Extension
	}

	extension, err := newExtensionTargets("capability", extensionTags)
	if err != nil {
		return nil, err
	}

	p.extension = extension

	var order struct {
		Capabilities yaml.Node `yaml:"capabilities"`
	}
	if err := yaml.Unmarshal(yamlBytes, &order); err != nil {
		return nil, err
	}

	for _, name := range keysInFileOrder(order.Capabilities) {
		c := f.Capabilities[name]

		if c.Description == "" || (c.Bundle && c.Label == "") || (!c.Bundle && c.Group == "") {
			return nil, fmt.Errorf("capability %s needs a description, and a label if it is a bundle or a group if it is not", name)
		}

		p.info = append(p.info, CapabilityInfo{Name: name, Label: c.Label, Description: c.Description, Group: c.Group, Bundle: c.Bundle})
	}

	if err := p.rest.validate(); err != nil {
		return nil, err
	}

	for _, required := range []string{AllCapabilities, ReadOnlyCapability} {
		if !p.rest.defines(required) {
			return nil, fmt.Errorf("capability %s must be defined", required)
		}
	}

	never := func(string) bool { return false }
	if !p.rest.has(AllCapabilities, never) || !p.grpc.has(AllCapabilities, never) {
		return nil, fmt.Errorf("capability %s must grant %q for rest and grpc", AllCapabilities, AllActions)
	}

	granted := p.rest.grantedNames()
	covered := map[string]struct{}{}

	for name := range granted {
		covered[name] = struct{}{}
	}

	for _, name := range f.Unavailable.REST {
		if _, ok := granted[name]; ok {
			return nil, fmt.Errorf("operation %s is both granted and unavailable", name)
		}

		covered[name] = struct{}{}
		p.unavailable[strings.ToLower(name)] = struct{}{}
	}

	for _, name := range f.Self.REST {
		if _, ok := p.unavailable[strings.ToLower(name)]; !ok {
			return nil, fmt.Errorf("operation %s is listed under self but is not unavailable", name)
		}

		p.self[strings.ToLower(name)] = struct{}{}
	}

	scheme := bearerScheme
	if err := checkCoverage("operation", specOperations(spec, &scheme), covered); err != nil {
		return nil, err
	}

	procedures := map[string]struct{}{}
	for _, svc := range services {
		methods := svc.Methods()
		for i := 0; i < methods.Len(); i++ {
			procedures["/"+string(svc.FullName())+"/"+string(methods.Get(i).Name())] = struct{}{}
		}
	}

	if err := checkCoverage("procedure", procedures, p.grpc.grantedNames()); err != nil {
		return nil, err
	}

	return p, nil
}

func (p *TokenPermissions) Handles(req Request) bool {
	t, ok := req.Principal.(TokenPrincipal)
	return ok && (t.Kind == TenantAPIToken || t.Kind == RunToken)
}

func (p *TokenPermissions) Decide(_ context.Context, req Request) (Decision, error) {
	t, ok := req.Principal.(TokenPrincipal)
	if !ok {
		return Decision{}, fmt.Errorf("authz: token permissions cannot decide for %T", req.Principal)
	}

	switch a := req.Action.(type) {
	case RESTAction:
		if _, ok := p.unavailable[strings.ToLower(a.OperationID)]; ok {
			_, selfOp := p.self[strings.ToLower(a.OperationID)]
			sameTenant := a.TenantID != nil && t.TenantID != nil && *a.TenantID == *t.TenantID

			// no capability is needed to act on itself, since revoking only itself can only lose access
			if selfOp && sameTenant && a.APITokenID != nil && *a.APITokenID == t.TokenID {
				return Allow(), nil
			}

			return Deny(TokenRestricted), nil
		}

		if a.TenantID == nil || t.TenantID == nil || *a.TenantID != *t.TenantID {
			return Deny(NotMember), nil
		}
	case GRPCAction:
		// Read-only tokens predate capabilities and were never allowed on gRPC, even for reads.
		if t.ReadOnly {
			return Deny(TokenRestricted), nil
		}
	default:
		return Decision{}, fmt.Errorf("authz: token permissions cannot decide %s actions", req.Action.Type())
	}

	if !p.allows(t.Capabilities, req.Action) {
		return Deny(MissingCapability), nil
	}

	return Allow(), nil
}

func (p *TokenPermissions) allows(capabilities []string, a Action) bool {
	graph, matches := p.grpc, func(grant string) bool { return grant == a.Name() }
	if a.Type() == RESTEndpoint {
		graph, matches = p.rest, func(grant string) bool { return strings.EqualFold(grant, a.Name()) }
	}

	for _, c := range capabilities {
		if graph.has(c, matches) {
			return true
		}
	}

	return false
}

func (p *TokenPermissions) Defines(capability string) bool {
	return p.rest.defines(capability)
}

func (p *TokenPermissions) Capabilities() []CapabilityInfo {
	// capabilities this deployment leaves empty, such as infra:* without the cloud extension, are never offered
	listed := enumerables.ToMap(p.info,
		func(c CapabilityInfo) string { return c.Name },
		func(c CapabilityInfo) bool { return p.rest.grantsAnything(c.Name) || p.grpc.grantsAnything(c.Name) },
	)

	selectable := enumerables.Map(
		enumerables.Filter(p.info, func(c CapabilityInfo) bool { return listed[c.Name] && !c.Bundle }),
		func(c CapabilityInfo) string { return c.Name },
	)

	offered := enumerables.Filter(p.info, func(c CapabilityInfo) bool { return listed[c.Name] })

	return enumerables.Map(offered, func(c CapabilityInfo) CapabilityInfo {
		if p.rest.has(c.Name, func(string) bool { return false }) {
			c.Includes = slices.Clone(selectable)
		} else {
			c.Includes = enumerables.Filter(p.rest.inherited(c.Name), func(name string) bool {
				return listed[name] && !p.isBundle(name)
			})
		}

		return c
	})
}

func (p *TokenPermissions) isBundle(name string) bool {
	for _, c := range p.info {
		if c.Name == name {
			return c.Bundle
		}
	}

	return false
}

// GrantExtension grants REST only: extensions serve no gRPC procedures.
func (p *TokenPermissions) GrantExtension(ops ExtensionOperations) error {
	return p.extension.grant(p.rest, ops)
}
