package apphost

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/SnapdragonPartners/maestro-agents/standalone"
)

// TokenEnv is the environment variable a launcher passes the session token
// in. The process removes it once read, so nothing it starts inherits it.
const TokenEnv = "MAESTRO_AGENTS_SESSION_TOKEN" //nolint:gosec // G101: the variable's name

// minToken is the shortest session token a launcher may set.
const minToken = 16

// Main runs the app host with the process's arguments and exits with its
// exit code. The first SIGINT or SIGTERM stops it at the next step
// boundary; a second ends the process at once.
func Main(p standalone.AppProgram) { //nolint:gocritic // hugeParam: called once, by main
	ctx, stop := standalone.SignalContext(context.Background())
	code := Run(ctx, p, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// Run runs the app host until ctx ends and returns its exit code:
// standalone.ExitComplete when it was told to stop, ExitIncomplete when it
// stopped on its own, and ExitUsage when it could not start, having
// written nothing to stdout.
func Run(ctx context.Context, p standalone.AppProgram, args []string, stdout, stderr io.Writer) int { //nolint:gocritic // hugeParam: called once
	if err := run(ctx, &p, args, stdout, stderr); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", programName(&p), err)
		var stopped *stoppedError
		if errors.As(err, &stopped) {
			return standalone.ExitIncomplete
		}
		return standalone.ExitUsage
	}
	return standalone.ExitComplete
}

func programName(p *standalone.AppProgram) string {
	if p.Name == "" {
		return "app host"
	}
	return p.Name
}

// stoppedError is a process that started and then stopped on its own.
type stoppedError struct{ reason string }

func (e *stoppedError) Error() string { return e.reason }

// run starts the process in the contract's order (ADR 0024, item 15): the
// listener is bound, then a configured workspace opened, and only then the
// ready line written.
func run(ctx context.Context, p *standalone.AppProgram, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet(programName(p), flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("workspace", "", "the workspace `folder` (required)")
	addr := fs.String("addr", "127.0.0.1:0", "the loopback `address` to serve on, host:port; port 0 picks a free one")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("arguments: %w", err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if *dir == "" {
		return errors.New("-workspace is required")
	}
	token, drawn, err := sessionToken()
	if err != nil {
		return err
	}
	ln, err := listen(ctx, *addr)
	if err != nil {
		return err
	}
	h, err := newProcess(ctx, p, *dir, token, ln, stderr)
	if err != nil {
		_ = ln.Close()
		return err
	}
	return h.serve(ctx, func() error {
		line, err := json.Marshal(readyLine{Event: "ready", URL: h.url(), Version: p.Version})
		if err != nil {
			return fmt.Errorf("the ready line: %w", err)
		}
		if _, err := stdout.Write(append(line, '\n')); err != nil {
			return fmt.Errorf("write the ready line: %w", err)
		}
		if drawn {
			_, _ = fmt.Fprintf(stderr, "open: %sauth/session?token=%s\n", h.url(), url.QueryEscape(token))
		}
		return nil
	})
}

// readyLine is the one line on stdout.
type readyLine struct {
	Event   string `json:"event"`
	URL     string `json:"url"`
	Version string `json:"version"`
}

// sessionToken is the launcher's token, or one drawn here.
func sessionToken() (token string, drawn bool, err error) {
	token, set := os.LookupEnv(TokenEnv)
	if !set {
		var b [32]byte
		_, _ = rand.Read(b[:])
		return hex.EncodeToString(b[:]), true, nil
	}
	if err := os.Unsetenv(TokenEnv); err != nil {
		return "", false, fmt.Errorf("clear %s: %w", TokenEnv, err)
	}
	if len(token) < minToken {
		return "", false, fmt.Errorf("%s must be at least %d characters", TokenEnv, minToken)
	}
	if strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", false, fmt.Errorf("%s must be printable ASCII without spaces", TokenEnv)
	}
	return token, false, nil
}

// listen binds one of the loopback addresses the ready line's contract
// allows: 127.0.0.1 or ::1. localhost is the first of them that binds,
// never a name looked up.
func listen(ctx context.Context, addr string) (net.Listener, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("-addr %q is not host:port", addr)
	}
	var hosts []string
	switch host {
	case "127.0.0.1", "::1":
		hosts = []string{host}
	case "localhost":
		hosts = []string{"127.0.0.1", "::1"}
	default:
		return nil, fmt.Errorf("-addr %q: the host must be 127.0.0.1, [::1] or localhost", addr)
	}
	errs := make([]error, 0, len(hosts))
	for _, h := range hosts {
		ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort(h, port))
		if err == nil {
			return ln, nil
		}
		errs = append(errs, err)
	}
	return nil, fmt.Errorf("cannot listen: %w", errors.Join(errs...))
}
