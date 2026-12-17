package apphost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/bundle"
	"github.com/SnapdragonPartners/maestro-agents/standalone"
)

// echoType publishes its input in upper case; an input of "block" holds
// its run until it is stopped, having said so on blocked.
func echoType(blocked chan<- struct{}) *agent.Type[struct{}] {
	return &agent.Type[struct{}]{
		Name: "echo", Version: "1", Triggers: []string{agent.TriggerFolder}, Initial: "read",
		States: []agent.State[struct{}]{
			{Name: "read", Next: []string{"done"}, Code: func(ctx context.Context, env *agent.Env, d struct{}) (agent.Transition[struct{}], error) {
				rc, _, err := env.OpenInput(ctx)
				if err != nil {
					return agent.Transition[struct{}]{}, err
				}
				defer func() { _ = rc.Close() }()
				data, err := io.ReadAll(rc)
				if err != nil {
					return agent.Transition[struct{}]{}, err
				}
				if string(data) == "block" {
					blocked <- struct{}{}
					<-ctx.Done()
					return agent.Transition[struct{}]{}, ctx.Err()
				}
				p, err := agent.PublishBytes("out.txt", "text/plain", bytes.ToUpper(data))
				if err != nil {
					return agent.Transition[struct{}]{}, err
				}
				t := agent.Goto("done", d)
				t.Publish = []agent.Publication{p}
				return t, nil
			}},
			{Name: "done", End: agent.EndChanged},
		},
	}
}

func testProgram() standalone.AppProgram { return programOf(nil) }

func programOf(blocked chan<- struct{}) standalone.AppProgram {
	return standalone.AppProgram{Name: "testhost", Version: "v1.2.3", Bundles: []bundle.Bundle{
		{Name: "echoes", Version: "1", Agents: []bundle.Agent{{Type: echoType(blocked), Title: "Echo Agent"}}},
	}}
}

// syncBuffer is a buffer goroutines may share.
type syncBuffer struct {
	b  bytes.Buffer
	mu sync.Mutex
}

func (s *syncBuffer) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(b)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// host is a running app host.
type host struct {
	stdout, stderr *syncBuffer
	cancel         context.CancelFunc
	done           chan int
	url            string
}

// userFolders gives the process a user configuration folder of its own.
func userFolders(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the app host does not run on windows")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
}

// start runs the app host and waits for its ready line.
func start(t *testing.T, args ...string) *host {
	t.Helper()
	return startProgram(t, testProgram(), args...)
}

func startProgram(t *testing.T, p standalone.AppProgram, args ...string) *host { //nolint:gocritic // hugeParam: a test
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h := &host{stdout: &syncBuffer{}, stderr: &syncBuffer{}, cancel: cancel, done: make(chan int, 1)}
	go func() { h.done <- Run(ctx, p, args, h.stdout, h.stderr) }()
	t.Cleanup(cancel)
	eventually(t, "the ready line", func() bool {
		select {
		case code := <-h.done:
			t.Fatalf("exit %d: %s", code, h.stderr)
		default:
		}
		return strings.Contains(h.stdout.String(), "\n")
	})
	var ready struct{ Event, URL, Version string }
	if err := json.Unmarshal([]byte(h.stdout.String()), &ready); err != nil || ready.Event != "ready" || ready.Version != "v1.2.3" {
		t.Fatalf("stdout = %q (%v)", h.stdout, err)
	}
	h.url = ready.URL
	return h
}

// stop stops the host and returns its exit code and how long it took.
func (h *host) stop(t *testing.T) (int, time.Duration) {
	t.Helper()
	began := time.Now()
	h.cancel()
	select {
	case code := <-h.done:
		return code, time.Since(began)
	case <-time.After(20 * time.Second):
		t.Fatal("the host did not stop")
		return 0, 0
	}
}

// eventually allows for the watch's default poll interval, which setup's
// configuration keeps.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(40 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func fileIs(path, want string) func() bool {
	return func() bool {
		data, err := os.ReadFile(path)
		return err == nil && string(data) == want
	}
}

// browser is a client with cookies, signed in.
func (h *host) browser(t *testing.T, token string) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, Timeout: 20 * time.Second}
	if status, _ := get(t, c, h.url+"auth/session?token="+url.QueryEscape(token)); status != http.StatusOK {
		t.Fatalf("sign-in = %d", status)
	}
	return c
}

func get(t *testing.T, c *http.Client, u string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

var csrfField = regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`)

func (h *host) setUp(t *testing.T, c *http.Client) (int, string) {
	t.Helper()
	_, page := get(t, c, h.url+"setup")
	m := csrfField.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no setup form: %s", page)
	}
	form := url.Values{"csrf": {m[1]}, "provider": {"anthropic"}, "model": {"a-model"}, "key": {"sk-the-key"}, "agent": {"echo"}}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, h.url+"setup", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// A first run from an empty folder: the ready line, the sign-in link, the
// setup in a browser, a file processed, a stop; then a run of the
// configured workspace with the launcher's token.
func TestFirstRun(t *testing.T) {
	userFolders(t)
	dir := t.TempDir()
	h := start(t, "-workspace", dir)
	if !strings.HasPrefix(h.url, "http://127.0.0.1:") || !strings.HasSuffix(h.url, "/") {
		t.Fatalf("url = %q", h.url)
	}
	_, link, ok := strings.Cut(h.stderr.String(), "open: "+h.url+"auth/session?token=")
	if !ok {
		eventually(t, "the sign-in link", func() bool {
			_, link, ok = strings.Cut(h.stderr.String(), "open: "+h.url+"auth/session?token=")
			return ok && strings.Contains(link, "\n")
		})
	}
	token, _, _ := strings.Cut(link, "\n")
	if _, body := get(t, http.DefaultClient, h.url+"healthz"); !strings.Contains(body, `"store":"unconfigured"`) {
		t.Fatalf("healthz = %s", body)
	}
	c := h.browser(t, token)
	status, page := h.setUp(t, c)
	inbox := filepath.Join(dir, "Echo Agent", "Inbox")
	if status != http.StatusOK || !strings.Contains(page, inbox) {
		t.Fatalf("setup = %d: %s", status, page)
	}
	if _, body := get(t, http.DefaultClient, h.url+"healthz"); !strings.Contains(body, `"store":"ok"`) {
		t.Fatalf("healthz = %s", body)
	}
	if _, body := get(t, c, h.url+"setup"); !strings.Contains(body, inbox) {
		t.Fatal("setup is still offered")
	}
	if err := os.WriteFile(filepath.Join(inbox, "a.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the output", fileIs(filepath.Join(dir, "Echo Agent", "Outputs", "out.txt"), "HELLO"))
	if code, _ := h.stop(t); code != standalone.ExitComplete {
		t.Fatalf("exit %d: %s", code, h.stderr)
	}
	if strings.Count(h.stdout.String(), "\n") != 1 {
		t.Fatalf("stdout = %q", h.stdout)
	}
	if strings.Contains(h.stderr.String(), "sk-the-key") {
		t.Fatal("the key was logged")
	}

	t.Setenv(TokenEnv, testToken)
	h = start(t, "-workspace", dir, "-addr", "localhost:0")
	if _, set := os.LookupEnv(TokenEnv); set {
		t.Error("the token stayed in the environment")
	}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, h.url+"api/agents", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Agents []struct {
			Name, Inbox string
			DisplayName string `json:"display_name"`
		}
	}
	err = json.NewDecoder(resp.Body).Decode(&got)
	_ = resp.Body.Close()
	if err != nil || len(got.Agents) != 1 || got.Agents[0].Name != "echo" || got.Agents[0].DisplayName != "Echo Agent" || got.Agents[0].Inbox != inbox {
		t.Fatalf("agents = %+v, %v", got, err)
	}
	if code, _ := h.stop(t); code != standalone.ExitComplete {
		t.Fatalf("exit %d", code)
	}
	if strings.Contains(h.stderr.String(), testToken) {
		t.Fatal("the launcher's token was printed")
	}
}

// What cannot start exits 2 with its reason on stderr and nothing on
// stdout.
func TestCannotStart(t *testing.T) {
	userFolders(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	broken := t.TempDir()
	if err := os.Mkdir(filepath.Join(broken, ".maestro-agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, ".maestro-agents", "config.json"), []byte(`{"agents":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ok := t.TempDir()
	for name, tc := range map[string]struct {
		token any
		args  []string
	}{
		"no workspace":         {nil, nil},
		"a missing folder":     {nil, []string{"-workspace", filepath.Join(ok, "none")}},
		"a broken workspace":   {nil, []string{"-workspace", broken}},
		"an extra argument":    {nil, []string{"-workspace", ok, "x"}},
		"an unknown flag":      {nil, []string{"-workspace", ok, "-x"}},
		"a public address":     {nil, []string{"-workspace", ok, "-addr", "0.0.0.0:0"}},
		"no host":              {nil, []string{"-workspace", ok, "-addr", ":0"}},
		"another loopback":     {nil, []string{"-workspace", ok, "-addr", "127.0.0.2:0"}},
		"a name":               {nil, []string{"-workspace", ok, "-addr", "example.com:0"}},
		"no port":              {nil, []string{"-workspace", ok, "-addr", "127.0.0.1"}},
		"a port in use":        {nil, []string{"-workspace", ok, "-addr", busy.Addr().String()}},
		"a short token":        {"short", []string{"-workspace", ok}},
		"an empty token":       {"", []string{"-workspace", ok}},
		"a token with a space": {"a token with a space", []string{"-workspace", ok}},
	} {
		t.Run(name, func(t *testing.T) {
			if v, set := tc.token.(string); set {
				t.Setenv(TokenEnv, v)
			}
			var stdout, stderr syncBuffer
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if code := Run(ctx, testProgram(), tc.args, &stdout, &stderr); code != standalone.ExitUsage || stdout.String() != "" || stderr.String() == "" {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, &stdout, &stderr)
			}
		})
	}
	failing := writerFunc(func([]byte) (int, error) { return 0, errors.New("closed") })
	if code := Run(context.Background(), testProgram(), []string{"-workspace", ok}, failing, io.Discard); code != standalone.ExitUsage {
		t.Fatalf("a ready line that cannot be written: exit %d", code)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

// An IPv6 address is served, and its ready line is a URL of it.
func TestIPv6(t *testing.T) {
	userFolders(t)
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback")
	}
	_ = ln.Close()
	h := start(t, "-workspace", t.TempDir(), "-addr", "[::1]:0")
	if !strings.HasPrefix(h.url, "http://[::1]:") {
		t.Fatalf("url = %q", h.url)
	}
	if status, _ := get(t, http.DefaultClient, h.url+"healthz"); status != http.StatusOK {
		t.Fatalf("healthz = %d", status)
	}
	h.stop(t)
}

// "OPTIONS *" and absolute request lines reach the server's own checks.
func TestRawRequests(t *testing.T) {
	userFolders(t)
	h := start(t, "-workspace", t.TempDir())
	addr := strings.TrimSuffix(strings.TrimPrefix(h.url, "http://"), "/")
	for text, want := range map[string]int{
		"OPTIONS * HTTP/1.1\r\nHost: " + addr + "\r\n\r\n":                                                  http.StatusNotFound,
		"OPTIONS * HTTP/1.1\r\nHost: evil.example\r\n\r\n":                                                  http.StatusMisdirectedRequest,
		"GET http://evil.example/healthz HTTP/1.1\r\nHost: " + addr + "\r\n\r\n":                            http.StatusMisdirectedRequest,
		"GET http://" + addr + "/healthz HTTP/1.1\r\nHost: " + addr + "\r\n\r\n":                            http.StatusNotFound,
		"GET /healthz HTTP/1.0\r\n\r\n":                                                                     http.StatusMisdirectedRequest,
		"GET /healthz HTTP/1.1\r\nHost: " + addr + "\r\nHost: evil.example\r\n\r\n":                         http.StatusBadRequest,
		"GET /healthz HTTP/1.1\r\nHost: " + addr + "\r\nConnection: close\r\n\r\n":                          http.StatusOK,
		"CONNECT evil.example:80 HTTP/1.1\r\nHost: " + addr + "\r\n\r\n":                                    http.StatusMisdirectedRequest,
		"GET /healthz HTTP/1.1\r\nHost: " + strings.Replace(addr, "127.0.0.1", "localhost", 1) + "\r\n\r\n": http.StatusOK,
	} {
		if got := rawRequest(t, addr, text); got != want {
			t.Errorf("%q = %d, want %d", text, got, want)
		}
	}
	h.stop(t)
}

// A stop is done within the launcher's 5 seconds whatever clients do: one
// that stops sending its form, and a run in progress.
func TestStopIsPrompt(t *testing.T) {
	userFolders(t)
	t.Setenv(TokenEnv, testToken)
	dir := t.TempDir()
	ws, err := standalone.SetupWorkspace(context.Background(), testProgram(), dir, standalone.SetupInput{Provider: "openai", Model: "m", Key: "sk-k", Agents: []string{"echo"}}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	_ = ws.Close()
	config := filepath.Join(dir, ".maestro-agents", "config.json")
	data, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	fast := bytes.Replace(data, []byte(`"kind": "folder"`), []byte(`"kind": "folder", "poll_interval": "100ms"`), 1)
	if err = os.WriteFile(config, fast, 0o600); err != nil {
		t.Fatal(err)
	}
	blocked := make(chan struct{}, 2)
	h := startProgram(t, programOf(blocked), "-workspace", dir)
	c := h.browser(t, testToken)
	u, _ := url.Parse(h.url)
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = fmt.Fprintf(conn, "POST /setup HTTP/1.1\r\nHost: %s\r\nCookie: %s\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 100\r\n\r\ncsrf=", u.Host, c.Jar.Cookies(u)[0])
	if err = os.WriteFile(filepath.Join(dir, "Echo Agent", "Inbox", "b.txt"), []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	<-blocked
	code, took := h.stop(t)
	if code != standalone.ExitComplete || took > 5*time.Second {
		t.Fatalf("exit %d after %s", code, took)
	}
	// The store was released: the workspace opens again.
	t.Setenv(TokenEnv, testToken)
	startProgram(t, programOf(blocked), "-workspace", dir).stop(t)
}

// serveBig serves a route that writes without end.
func serveBig(t *testing.T, writeTimeout time.Duration) (addr string, left chan struct{}, stop func() time.Duration) {
	t.Helper()
	userFolders(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := testProgram()
	ctx, cancel := context.WithCancel(context.Background())
	h, err := newProcess(ctx, &p, t.TempDir(), testToken, ln, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	h.writeTimeout = writeTimeout
	entered := make(chan struct{})
	left = make(chan struct{})
	h.srv.routes["/big"] = route{policy: policyPublic, get: func(w http.ResponseWriter, _ *request) {
		close(entered)
		defer close(left)
		for {
			if _, werr := w.Write(make([]byte, 1<<20)); werr != nil {
				return
			}
		}
	}}
	done := make(chan error, 1)
	go func() { done <- h.serve(ctx, func() error { return nil }) }()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = conn.Close() })
	_, _ = fmt.Fprintf(conn, "GET /big HTTP/1.1\r\nHost: %s\r\n\r\n", ln.Addr())
	<-entered
	return ln.Addr().String(), left, func() time.Duration {
		began := time.Now()
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		return time.Since(began)
	}
}

// A client that stops reading is cut off at a stop, and, with no stop, at
// the write timeout.
func TestStalledReader(t *testing.T) {
	_, left, stop := serveBig(t, time.Hour)
	if took := stop(); took > 5*time.Second {
		t.Fatalf("stopped after %s", took)
	}
	<-left
	addr, left, stop := serveBig(t, 500*time.Millisecond)
	select {
	case <-left:
	case <-time.After(10 * time.Second):
		t.Fatal("the write has no limit")
	}
	if got := rawRequest(t, addr, "GET /healthz HTTP/1.1\r\nHost: "+addr+"\r\n\r\n"); got != http.StatusOK {
		t.Fatalf("healthz = %d", got)
	}
	stop()
}

// A setup that finishes as the process stops is not started: it stays
// configured, its store released for the next start.
func TestSetupMeetsAStop(t *testing.T) {
	userFolders(t)
	s := newTestServer(t)
	s.h.state = stateStopping
	c, csrf := signedIn(s)
	form := url.Values{"csrf": {csrf}, "provider": {"openai"}, "model": {"m"}, "key": {"sk-k"}, "agent": {"echo"}}
	if w := ask(s, "POST", "/setup", form.Encode(), cookie(c)); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("setup = %d: %s", w.Code, w.Body)
	}
	if s.h.ws.Load() != nil {
		t.Fatal("a workspace was installed in a stopping process")
	}
	ws, err := standalone.OpenWorkspace(context.Background(), testProgram(), s.h.dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	_ = ws.Close()
	// And one told to stop meanwhile leaves nothing.
	s = newTestServer(t)
	s.h.stopRun()
	c, csrf = signedIn(s)
	form.Set("csrf", csrf)
	if w := ask(s, "POST", "/setup", form.Encode(), cookie(c)); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a setup after the stop = %d", w.Code)
	}
	if _, err = standalone.OpenWorkspace(context.Background(), testProgram(), s.h.dir, io.Discard); !errors.Is(err, standalone.ErrNotConfigured) {
		t.Fatalf("after it: %v", err)
	}
	// One configured by another process meanwhile says so.
	s = newTestServer(t)
	other, err := standalone.SetupWorkspace(context.Background(), testProgram(), s.h.dir, standalone.SetupInput{Provider: "openai", Model: "m", Key: "sk-k", Agents: []string{"echo"}}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	_ = other.Close()
	c, csrf = signedIn(s)
	form.Set("csrf", csrf)
	if w := ask(s, "POST", "/setup", form.Encode(), cookie(c)); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "another copy") {
		t.Fatalf("a setup that lost = %d: %s", w.Code, w.Body)
	}
}

// A workspace named through a link and ".." is set up where it is opened.
func TestWorkspaceNamedThroughALink(t *testing.T) {
	userFolders(t)
	t.Setenv(TokenEnv, testToken)
	a, b := t.TempDir(), t.TempDir()
	for _, d := range []string{filepath.Join(a, "ws"), filepath.Join(b, "ws"), filepath.Join(b, "deep")} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(b, "deep"), filepath.Join(a, "link")); err != nil {
		t.Fatal(err)
	}
	h := start(t, "-workspace", a+"/link/../ws") // b/ws, not a/ws
	if status, page := h.setUp(t, h.browser(t, testToken)); status != http.StatusOK {
		t.Fatalf("setup = %d: %s", status, page)
	}
	h.stop(t)
	if _, err := os.Stat(filepath.Join(b, "ws", ".maestro-agents", "config.json")); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(filepath.Join(a, "ws")); len(left) != 0 {
		t.Fatalf("the other folder was set up: %v", left)
	}
}

// Agents setup could not name apart do not stop a workspace that is
// already configured from opening.
func TestConfiguredWorkspaceNeedsNoSetupOptions(t *testing.T) {
	userFolders(t)
	dir := t.TempDir()
	ws, err := standalone.SetupWorkspace(context.Background(), testProgram(), dir, standalone.SetupInput{Provider: "openai", Model: "m", Key: "sk-k", Agents: []string{"echo"}}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	_ = ws.Close()
	p := testProgram()
	// A type named as setup would name another.
	other := echoType(nil)
	other.Name = "Other_Type"
	o, err := (&standalone.AppProgram{Bundles: []bundle.Bundle{{Name: "b", Version: "1", Agents: []bundle.Agent{{Type: other}}}}}).Setup()
	if err != nil {
		t.Fatal(err)
	}
	clash := echoType(nil)
	clash.Name = o.Agents[0].Name
	p.Bundles = append(p.Bundles, bundle.Bundle{Name: "more", Version: "1", Agents: []bundle.Agent{{Type: other}, {Type: clash}}})
	if _, err := p.Setup(); err == nil {
		t.Fatal("the two types are told apart: the test needs others")
	}
	startProgram(t, p, "-workspace", dir).stop(t)
}
