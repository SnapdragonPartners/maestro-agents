// Package bundle is what an agent module exports for a multi-agent host
// (ADR 0032, items 1 to 3; ADR 0024, item 14): a Bundle names the
// module's agent types a host may configure as agents, with an optional
// display title and default configuration for each, and the submitted
// types that act on responses (handlers) and, optionally, the module's own
// pages. It imports the agent and store packages and the standard library
// only, so a module's agent packages never link a host.
package bundle

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-agents/agent"
)

// ErrInvalid is wrapped by every error Check and Register return for a
// malformed bundle.
var ErrInvalid = errors.New("bundle: invalid bundle")

// MaxNameBytes is the longest bundle name.
const MaxNameBytes = 32

// MaxFolderNameBytes is the longest folder name ValidFolderName accepts.
const MaxFolderNameBytes = 100

// A Bundle is an agent module's exported value.
type Bundle struct {
	// Renderer is optional: it builds the bundle's own pages, which a host
	// that has pages serves under /agents/<Name>/ behind its sign-in and
	// request checks (ADR 0032, items 2 and 16). Every request can also be
	// answered on the host's generic pages. The handler must return when
	// its request's context ends, or it holds up the host's stop.
	Renderer func(RendererEnv) http.Handler
	// Name is the module's short name: 1 to MaxNameBytes bytes of
	// [a-z0-9-], starting with a letter. A host mounts the bundle's
	// pages under it and logs it.
	Name string
	// Version is the module's version, for display; required.
	Version string
	// Agents are the types a host may configure as agents; at least one.
	Agents []Agent
	// Handlers are the submitted types that act on responses to the
	// agents' requests (ADR 0030); a host runs them on the requesting
	// run's instance.
	Handlers []agent.Definition
}

// An Agent is one agent type a host may configure.
type Agent struct {
	Type agent.Definition
	// Title is optional: the display name a host gives the agent's
	// folder and pages when its configuration names none. Given, it
	// must pass ValidFolderName.
	Title string
	// Config is optional: the instance configuration a host uses when
	// its configuration gives none. Given, it must be JSON; whether it
	// fits the type's schema is the host's check, which has the
	// registry.
	Config json.RawMessage
}

// Check reports every problem with the bundle, joined, each wrapping
// ErrInvalid: a malformed name, an empty version, no agents, a nil
// type (a nil pointer in the interface included), a type listed twice
// within the bundle (as agents, handlers or both), a configuration that is not JSON and a title that is not a
// folder name.
func (b *Bundle) Check() error {
	var errs []error
	bad := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...)))
	}
	if err := checkName(b.Name); err != nil {
		bad("name %q: %v", b.Name, err)
	}
	label := b.Name
	if label == "" {
		label = "(unnamed)"
	}
	if b.Version == "" {
		bad("bundle %s: version is empty", label)
	}
	if len(b.Agents) == 0 {
		bad("bundle %s: no agents", label)
	}
	seen := map[string]bool{}
	see := func(where string, d agent.Definition) {
		if isNil(d) {
			bad("bundle %s: %s: nil agent type", label, where)
			return
		}
		name := d.TypeName()
		if seen[name] {
			bad("bundle %s: %s: agent type %q is listed twice", label, where, name)
		}
		seen[name] = true
	}
	for i, a := range b.Agents {
		where := fmt.Sprintf("agents[%d]", i)
		see(where, a.Type)
		if a.Title != "" {
			if err := ValidFolderName(a.Title); err != nil {
				bad("bundle %s: %s: title: %v", label, where, err)
			}
		}
		if a.Config != nil && !json.Valid(a.Config) {
			bad("bundle %s: %s: config is not JSON", label, where)
		}
	}
	for i, h := range b.Handlers {
		see(fmt.Sprintf("handlers[%d]", i), h)
	}
	return errors.Join(errs...) //nolint:wrapcheck // each joined error wraps ErrInvalid
}

// Register checks each bundle and registers every agent and handler type
// of every bundle in reg, refusing a bundle name or a type name that two
// bundles share. It registers nothing unless every check passes; an
// error from reg.Register (a malformed type) is returned wrapped with the
// bundle's name, does not wrap ErrInvalid, and may leave earlier types
// registered.
func Register(reg *agent.Registry, bundles ...Bundle) error {
	var errs []error
	names := map[string]bool{}
	types := map[string]string{}
	for i := range bundles {
		b := &bundles[i]
		if err := b.Check(); err != nil {
			errs = append(errs, err)
			continue
		}
		if names[b.Name] {
			errs = append(errs, fmt.Errorf("%w: bundle name %q is used by two bundles", ErrInvalid, b.Name))
		}
		names[b.Name] = true
		for _, d := range definitions(b) {
			if other, ok := types[d.TypeName()]; ok && other != b.Name {
				errs = append(errs, fmt.Errorf("%w: agent type %q is in bundles %s and %s", ErrInvalid, d.TypeName(), other, b.Name))
			}
			types[d.TypeName()] = b.Name
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err //nolint:wrapcheck // each joined error wraps ErrInvalid
	}
	for i := range bundles {
		for _, d := range definitions(&bundles[i]) {
			if err := reg.Register(d); err != nil {
				return fmt.Errorf("bundle %s: %w", bundles[i].Name, err)
			}
		}
	}
	return nil
}

// definitions lists a checked bundle's agent types, then its handlers.
func definitions(b *Bundle) []agent.Definition {
	out := make([]agent.Definition, 0, len(b.Agents)+len(b.Handlers))
	for _, a := range b.Agents {
		out = append(out, a.Type)
	}
	return append(out, b.Handlers...)
}

// isNil reports a nil Definition, a typed nil pointer included, whose
// TypeName would panic.
func isNil(d agent.Definition) bool {
	if d == nil {
		return true
	}
	v := reflect.ValueOf(d)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

func checkName(name string) error {
	switch {
	case name == "":
		return errors.New("empty")
	case len(name) > MaxNameBytes:
		return fmt.Errorf("longer than %d bytes", MaxNameBytes)
	case name[0] < 'a' || name[0] > 'z':
		return errors.New("must start with a lowercase letter")
	}
	for i := range len(name) {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return fmt.Errorf("byte %q is not [a-z0-9-]", c)
		}
	}
	return nil
}

// forbidden are the characters a folder name may not hold on macOS,
// Linux or Windows.
const forbidden = `/\:*?"<>|`

// ValidFolderName reports whether name may be a visible folder's name on
// macOS, Linux and Windows alike (ADR 0032, item 7): 1 to
// MaxFolderNameBytes bytes of UTF-8, no control character and none of
// / \ : * ? " < > |, not starting with "." or a space and not ending with
// "." or a space. A bundle's Agent.Title and a host's display names are
// checked with it.
func ValidFolderName(name string) error {
	switch {
	case name == "":
		return errors.New("empty")
	case len(name) > MaxFolderNameBytes:
		return fmt.Errorf("longer than %d bytes", MaxFolderNameBytes)
	case !utf8.ValidString(name):
		return errors.New("not UTF-8")
	case name[0] == '.' || name[0] == ' ':
		return errors.New(`starts with "." or a space`)
	case name[len(name)-1] == '.' || name[len(name)-1] == ' ':
		return errors.New(`ends with "." or a space`)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return fmt.Errorf("holds control character %U", r)
		}
		if strings.ContainsRune(forbidden, r) {
			return fmt.Errorf("holds %q", r)
		}
	}
	return nil
}
