package apphost

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/standalone"
)

// The setup form's fields.
const (
	fieldProvider = "provider"
	fieldModel    = "model"
	fieldKey      = "key"
	fieldAgent    = "agent"
)

// setupGate lets one setup run at a time.
type setupGate struct{ mu sync.Mutex }

// setupView is the setup page's data: what may be chosen, and what was.
// It never holds the key.
type setupView struct {
	Model     string
	Errors    string
	Providers []choice
	Agents    []choice
}

type choice struct {
	Value, Label, Note string
	Chosen             bool
}

func (s *server) setupView(provider, model string, agents []string) *setupView {
	v := &setupView{Model: model}
	for _, p := range s.options.Providers {
		c := choice{Value: p.ID, Label: providerLabel(p.ID), Chosen: p.ID == provider}
		if !p.NeedsKey {
			c.Note = "key optional"
		}
		v.Providers = append(v.Providers, c)
	}
	for _, a := range s.options.Agents {
		v.Agents = append(v.Agents, choice{Value: a.Type, Label: a.DisplayName, Note: a.Bundle, Chosen: slices.Contains(agents, a.Type)})
	}
	return v
}

func providerLabel(id string) string {
	switch id {
	case "anthropic":
		return "Anthropic"
	case "openai":
		return "OpenAI"
	}
	return id
}

// setupPage offers every linked agent, chosen. It names no default model:
// one written here would be out of date before the program is.
func (s *server) setupPage(w http.ResponseWriter, r *request) {
	if s.h.ws.Load() != nil {
		redirect(w, "/")
		return
	}
	all := make([]string, 0, len(s.options.Agents))
	for _, a := range s.options.Agents {
		all = append(all, a.Type)
	}
	first := ""
	if len(s.options.Providers) > 0 {
		first = s.options.Providers[0].ID
	}
	s.render(w, http.StatusOK, "setup", &view{Title: "Set up", CSRF: r.sess.csrf, Data: s.setupView(first, "", all)})
}

// setupSubmit configures the workspace and starts it (ADR 0032, item 15).
// The setup runs on the process's context, not the request's: a browser
// that goes away does not undo it, and a stop does.
func (s *server) setupSubmit(w http.ResponseWriter, r *request) {
	in := standalone.SetupInput{
		Provider: r.form.Get(fieldProvider), Model: strings.TrimSpace(r.form.Get(fieldModel)),
		Key: strings.TrimSpace(r.form.Get(fieldKey)), Agents: r.form[fieldAgent],
	}
	again := func(status int, msg string) {
		model := in.Model
		if in.ModelHoldsKey() {
			model = ""
		}
		v := s.setupView(in.Provider, model, in.Agents)
		v.Errors = msg
		s.render(w, status, "setup", &view{Title: "Set up", CSRF: r.sess.csrf, Data: v})
	}
	if !s.setup.mu.TryLock() {
		again(http.StatusConflict, "Setup is already running. Reload the page in a moment.")
		return
	}
	defer s.setup.mu.Unlock()
	if s.h.ws.Load() != nil {
		redirect(w, "/")
		return
	}
	ws, err := standalone.SetupWorkspace(s.h.runCtx, *s.h.program, s.h.dir, in, s.h.stderr)
	// The open can outlast the server's write timeout, which began with
	// the request.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(writeTimeout))
	switch {
	case errors.Is(err, standalone.ErrConfigured):
		again(http.StatusConflict, "This workspace has been configured by another copy of the app. Quit and open the app again to use it.")
	case err != nil:
		s.h.logger.Warn("apphost: setup failed", "error", err)
		again(http.StatusUnprocessableEntity, err.Error())
	case !s.h.install(ws):
		_ = ws.Close()
		again(http.StatusServiceUnavailable, "The workspace is configured, but the app is closing. Open it again.")
	default:
		redirect(w, "/")
	}
}
