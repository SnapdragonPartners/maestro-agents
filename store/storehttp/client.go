package storehttp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/internal/digestio"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// DefaultMaxResponseBytes bounds a response body the client reads unless
// [ClientOptions] sets another.
const DefaultMaxResponseBytes int64 = 256 << 20

// DefaultUploadThreshold is the artifact size from which a commit uploads
// content ahead (ADR 0028) when the server accepts uploads, unless
// [ClientOptions] sets another.
const DefaultUploadThreshold int64 = 1 << 20

// maxCommitAttempts bounds a commit's attempts when the server's sweep
// removes an upload before the commit links it (ADR 0028).
const maxCommitAttempts = 3

// ClientOptions configures [NewClient].
type ClientOptions struct {
	// HTTPClient sends the requests; nil uses http.DefaultClient. The
	// host's authentication goes in its transport.
	HTTPClient *http.Client
	// Timeout, if positive, bounds each request beside the caller's
	// context.
	Timeout time.Duration
	// MaxResponseBytes bounds a response body; zero means
	// DefaultMaxResponseBytes. A larger one is an indeterminate error. A
	// streamed artifact read (OpenArtifact) is bounded by its metadata
	// instead.
	MaxResponseBytes int64
	// UploadThreshold is the artifact size from which Commit uploads the
	// content ahead of the commit, each artifact its own streamed request,
	// when the server accepts uploads (ADR 0028); smaller artifacts travel
	// in the commit. Zero means DefaultUploadThreshold; negative never
	// uploads.
	UploadThreshold int64
}

// Client is a [store.Store] over a handler [NewHandler] serves (ADR 0026),
// and a [store.Telemetry], which answers [store.ErrInvalid] when the
// server's store keeps no telemetry. Every error the server classifies
// arrives as the store returned it ([RemoteError] unwraps to it); anything
// else, a dropped connection, an unparsable body or a status without a
// class included, is indeterminate, and the host rereads before retrying
// (ADR 0003, item 14). The client never retries, with one exception
// (ADR 0028, item 6): a commit's put_artifact conflict on content it
// uploaded itself, which it uploads again and resends, three attempts in
// all. Every other error is returned unretried.
//
// It is safe for concurrent use. Close only stops the client: it returns
// [store.ErrUnusable] from every method afterwards, and leaves the server's
// store open.
type Client struct {
	hc        *http.Client
	base      string
	timeout   time.Duration
	maxResp   int64
	threshold int64
	// uploads caches whether the server accepts uploads: uploadsUnknown
	// until a healthz read answers, then uploadsYes or uploadsNo.
	uploads atomic.Int32
	closed  atomic.Bool
}

const (
	uploadsUnknown int32 = iota
	uploadsYes
	uploadsNo
)

var (
	_ store.Store          = (*Client)(nil)
	_ store.Telemetry      = (*Client)(nil)
	_ store.Uploader       = (*Client)(nil)
	_ store.ArtifactOpener = (*Client)(nil)
)

// NewClient returns a client for the handler at baseURL, an absolute http
// or https URL under which /v1/ is served.
func NewClient(baseURL string, o ClientOptions) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("storehttp: base URL %q is not an absolute http(s) URL without query or fragment", baseURL)
	}
	if o.Timeout < 0 || o.MaxResponseBytes < 0 {
		return nil, errors.New("storehttp: negative client option")
	}
	c := &Client{hc: o.HTTPClient, base: strings.TrimSuffix(u.String(), "/"), timeout: o.Timeout, maxResp: o.MaxResponseBytes, threshold: o.UploadThreshold}
	if c.threshold == 0 {
		c.threshold = DefaultUploadThreshold
	}
	if c.hc == nil {
		c.hc = http.DefaultClient
	}
	if c.maxResp == 0 {
		c.maxResp = DefaultMaxResponseBytes
	}
	return c, nil
}

// Close stops the client.
func (c *Client) Close() error {
	c.closed.Store(true)
	return nil
}

// request is one call: its method, path (already escaped), body and
// content type.
type request struct {
	body        io.Reader
	method      string
	path        string
	contentType string
	// accept is the media type a 200 must have.
	accept string
	// length is the body's length when sized is set (an upload), so a
	// streamed body is sent with its Content-Length.
	length int64
	sized  bool
}

// pathOf builds a path from literal parts and identifiers, escaping each
// identifier as one segment. An empty identifier is refused with
// store.ErrInvalid, as the store refuses one: it cannot be a segment.
func pathOf(parts ...string) (string, error) {
	var b strings.Builder
	b.WriteString("/v1")
	for i := 0; i < len(parts); i += 2 {
		b.WriteString("/")
		b.WriteString(parts[i])
		if i+1 < len(parts) {
			if parts[i+1] == "" {
				return "", fmt.Errorf("%w: empty identifier in %s", store.ErrInvalid, parts[i])
			}
			b.WriteString("/")
			b.WriteString(escape(parts[i+1]))
		}
	}
	return b.String(), nil
}

// do sends a request and returns the response's body and headers for a
// 200, or the error.
func (c *Client) do(ctx context.Context, r request) ([]byte, http.Header, error) {
	resp, done, err := c.send(ctx, r) //nolint:bodyclose // done closes it
	if err != nil {
		return nil, nil, err
	}
	defer done()
	data, err := io.ReadAll(io.LimitReader(resp.Body, c.maxResp+1))
	if err != nil {
		return nil, nil, fmt.Errorf("storehttp: %s %s: reading the response: %w", r.method, r.path, err)
	}
	if int64(len(data)) > c.maxResp {
		return nil, nil, fmt.Errorf("storehttp: %s %s: response over %d bytes", r.method, r.path, c.maxResp)
	}
	return data, resp.Header, nil
}

// send sends a request and returns a 200 response, its body unread, and a
// func that closes it and releases the request's timeout; or the error,
// with any error response read and classified.
func (c *Client) send(ctx context.Context, r request) (*http.Response, func(), error) {
	if c.closed.Load() {
		return nil, nil, fmt.Errorf("storehttp: client closed: %w", store.ErrUnusable)
	}
	cancel := context.CancelFunc(func() {})
	if c.timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, c.base+r.path, r.body)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("storehttp: building the request: %w", err)
	}
	if r.sized {
		req.ContentLength = r.length
		if r.length == 0 {
			req.Body = http.NoBody
		}
	}
	if r.contentType != "" {
		req.Header.Set("Content-Type", r.contentType)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("storehttp: %s %s: %w", r.method, r.path, err)
	}
	done := func() {
		_ = resp.Body.Close()
		cancel()
	}
	if resp.StatusCode == http.StatusOK {
		// Only the handler's answer is believed: a 200 from a proxy or an
		// authentication layer in between carries no request ID, and is
		// indeterminate, never success (ADR 0026, item 5).
		if resp.Header.Get(headerRequestID) == "" {
			done()
			return nil, nil, fmt.Errorf("storehttp: %s %s: a 200 response without the handler's request ID", r.method, r.path)
		}
		if mt, _, perr := mime.ParseMediaType(resp.Header.Get("Content-Type")); perr != nil || mt != r.accept {
			done()
			return nil, nil, fmt.Errorf("storehttp: %s %s: a 200 response of type %q, want %s", r.method, r.path, resp.Header.Get("Content-Type"), r.accept)
		}
		return resp, done, nil
	}
	defer done()
	return nil, nil, c.errorResponse(r, resp)
}

// errorResponse reads and classifies a response that is not a 200.
func (c *Client) errorResponse(r request, resp *http.Response) error {
	data, err := io.ReadAll(io.LimitReader(resp.Body, c.maxResp+1))
	if err != nil {
		return fmt.Errorf("storehttp: %s %s: reading the response: %w", r.method, r.path, err)
	}
	if int64(len(data)) > c.maxResp {
		return fmt.Errorf("storehttp: %s %s: response over %d bytes", r.method, r.path, c.maxResp)
	}
	var eb errorBody
	if json.Unmarshal(data, &eb) == nil {
		if s := sentinel(eb); s != nil {
			return &RemoteError{err: s, Class: eb.Class, RequestID: eb.RequestID, StatusCode: resp.StatusCode}
		}
	}
	return fmt.Errorf("storehttp: %s %s: unclassified HTTP %d response", r.method, r.path, resp.StatusCode)
}

// call sends a JSON request (in, if not nil) and decodes a JSON response
// into out (if not nil).
func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	r := request{method: method, path: path, accept: contentJSON}
	if in != nil {
		if err := checkStrings(reflect.ValueOf(in)); err != nil {
			return err
		}
		body, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("%w: encoding the request: %w", store.ErrInvalid, err)
		}
		r.body, r.contentType = bytes.NewReader(body), contentJSON
	}
	data, _, err := c.do(ctx, r)
	if err != nil {
		return err
	}
	if out == nil {
		return acknowledged(method, path, data)
	}
	if err = json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("storehttp: %s %s: decoding the response: %w", method, path, err)
	}
	return nil
}

// acknowledged accepts a call that returns nothing only on the handler's
// explicit acknowledgement; anything else is indeterminate.
func acknowledged(method, path string, data []byte) error {
	var a ack
	if err := json.Unmarshal(data, &a); err != nil || !a.Applied {
		return fmt.Errorf("storehttp: %s %s: the response is not an acknowledgement", method, path)
	}
	return nil
}

// get is a JSON GET of path with query q.
func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	return c.call(ctx, http.MethodGet, path, nil, out)
}

// Commit sends the operations, as one multipart/mixed request when they
// carry artifact content: the JSON operations without content, then one
// part per artifact in operation order (ADR 0026, item 3). When the
// server accepts uploads, an artifact at or above the upload threshold is
// uploaded first, streamed in its own request, and travels in the commit
// as uploaded (ADR 0028); if the server's sweep removed that upload before
// the commit linked it, Commit uploads again and retries, at most three
// attempts in all. An operation the caller marked uploaded is sent as is.
func (c *Client) Commit(ctx context.Context, f store.Fence, ops []store.Op) error {
	path, err := pathOf("instances", f.Instance, "commit")
	if err != nil {
		return err
	}
	ahead := c.uploadAhead(ctx, ops)
	for attempt := 1; ; attempt++ {
		for _, i := range ahead {
			a := ops[i].PutArtifact
			if err = c.Upload(ctx, f, a.Digest, int64(len(a.Content)), bytes.NewReader(a.Content)); err != nil {
				return err
			}
		}
		err = c.commitOnce(ctx, path, f, ops, ahead)
		if attempt < maxCommitAttempts && uploadedConflict(err, ops, ahead) {
			continue
		}
		return err
	}
}

// uploadAhead returns the indexes of the artifacts Commit uploads first:
// those at or above the threshold, when the server accepts uploads, each
// digest once.
func (c *Client) uploadAhead(ctx context.Context, ops []store.Op) []int {
	if c.threshold < 0 {
		return nil
	}
	var ahead []int
	seen := map[string]bool{}
	for i, op := range ops {
		a := op.PutArtifact
		if a == nil || a.Uploaded || int64(len(a.Content)) < c.threshold || !contentMatches(a) {
			continue
		}
		if len(ahead) == 0 && !c.serverUploads(ctx) {
			return nil
		}
		if !seen[a.Digest] {
			seen[a.Digest] = true
			ahead = append(ahead, i)
		}
	}
	return ahead
}

// uploadedConflict reports a put_artifact conflict on a digest Commit
// uploaded, which it can upload again.
func uploadedConflict(err error, ops []store.Op, ahead []int) bool {
	var ce *store.ConflictError
	if !errors.As(err, &ce) || ce.Kind != store.OpPutArtifact || ce.Op < 0 || ce.Op >= len(ops) || ops[ce.Op].PutArtifact == nil {
		return false
	}
	for _, i := range ahead {
		if ops[i].PutArtifact.Digest == ops[ce.Op].PutArtifact.Digest {
			return true
		}
	}
	return false
}

// commitOnce sends one commit, the artifacts whose digests were uploaded
// ahead marked uploaded.
func (c *Client) commitOnce(ctx context.Context, path string, f store.Fence, ops []store.Op, ahead []int) error {
	wire, contents, digests := wireOps(ops, ahead)
	req := commitRequest{Fence: f, Ops: wire}
	if err := checkStrings(reflect.ValueOf(req)); err != nil {
		return err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("%w: encoding the commit: %w", store.ErrInvalid, err)
	}
	r := request{method: http.MethodPost, path: path, body: bytes.NewReader(body), contentType: contentJSON, accept: contentJSON}
	if len(contents) > 0 {
		if r.body, r.contentType, err = multipartCommit(body, contents, digests); err != nil {
			return err
		}
	}
	data, _, err := c.do(ctx, r)
	if err != nil {
		return err
	}
	return acknowledged(http.MethodPost, path, data)
}

// wireOps returns the operations as they travel: every artifact without
// its content, those whose digest was uploaded ahead, and whose own
// content matches it, marked uploaded, and the contents and digests of the
// others, which travel in parts, in operation order. The client never
// judges content for the server: an operation whose content does not match
// its digest travels with it, so the store refuses it in operation order
// as it would in process, and one the caller marked uploaded keeps any
// content it carries, which the handler refuses.
func wireOps(ops []store.Op, ahead []int) (wire []store.Op, contents [][]byte, digests []string) {
	uploaded := map[string]bool{}
	for _, i := range ahead {
		uploaded[ops[i].PutArtifact.Digest] = true
	}
	wire = make([]store.Op, len(ops))
	for i, op := range ops {
		wire[i] = op
		if a := op.PutArtifact; a != nil {
			stripped := *a
			switch {
			case a.Uploaded:
				// Sent as the caller made it.
			case uploaded[a.Digest] && contentMatches(a):
				stripped.Content, stripped.Uploaded = nil, true
			default:
				stripped.Content = nil
				contents = append(contents, a.Content)
				digests = append(digests, a.Digest)
			}
			wire[i].PutArtifact = &stripped
		}
	}
	return wire, contents, digests
}

// contentMatches reports whether an artifact's content hashes to its
// digest.
func contentMatches(a *store.Artifact) bool {
	sum := sha256.Sum256(a.Content)
	return hex.EncodeToString(sum[:]) == a.Digest
}

// multipartCommit encodes a commit with artifact parts (ADR 0026, item 3):
// the JSON first, then one part per artifact naming its digest.
func multipartCommit(body []byte, contents [][]byte, digests []string) (io.Reader, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	pw, err := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {contentJSON}})
	if err == nil {
		_, err = pw.Write(body)
	}
	for i := 0; err == nil && i < len(contents); i++ {
		pw, err = mw.CreatePart(textproto.MIMEHeader{
			"Content-Type":       {"application/octet-stream"},
			headerArtifactDigest: {digests[i]},
		})
		if err == nil {
			_, err = pw.Write(contents[i])
		}
	}
	if err == nil {
		err = mw.Close()
	}
	if err != nil {
		return nil, "", fmt.Errorf("%w: encoding the commit: %w", store.ErrInvalid, err)
	}
	return &buf, "multipart/mixed; boundary=" + mw.Boundary(), nil
}

// serverUploads reports whether the server accepts uploads, for a
// commit's content in hand: a failed healthz read answers false, so the
// content travels in the commit, and the next commit asks again.
func (c *Client) serverUploads(ctx context.Context) bool {
	up, _ := c.ProbeUploads(ctx)
	return up
}

// ProbeUploads implements [UploadsProber]: whether the server accepts
// uploads, read from healthz once and cached. Only a healthy server's
// answer counts: a failed read, or a server reporting its store
// unavailable (a proxy whose own upstream did not answer, say), is
// returned as an error, never cached.
func (c *Client) ProbeUploads(ctx context.Context) (bool, error) {
	switch c.uploads.Load() {
	case uploadsYes:
		return true, nil
	case uploadsNo:
		return false, nil
	}
	h, err := c.Health(ctx)
	if err != nil {
		return false, err
	}
	if h.Store != "ok" {
		return false, fmt.Errorf("storehttp: healthz: store %q", h.Store)
	}
	if h.ArtifactUpload {
		c.uploads.Store(uploadsYes)
		return true, nil
	}
	c.uploads.Store(uploadsNo)
	return false, nil
}

// uploadsProbeTimeout bounds the healthz read Uploads makes, which has no
// caller's context.
const uploadsProbeTimeout = 10 * time.Second

// Uploads implements store.Uploader: whether the server accepts uploads,
// from its healthz (ADR 0028), read once and cached. A healthz read that
// fails answers true, uncached: a caller that then uploads sees the
// server's failure, rather than holding content in memory that a server
// with uploads would have taken (ADR 0029, item 1). Only a server's
// answer that it accepts none is false.
func (c *Client) Uploads() bool {
	ctx, cancel := context.WithTimeout(context.Background(), uploadsProbeTimeout)
	defer cancel()
	up, err := c.ProbeUploads(ctx)
	return up || err != nil
}

// Upload implements store.Uploader: it streams size bytes of r to the
// server's upload route (ADR 0028), fenced on f. A reader holding more or
// fewer than size bytes is ErrInvalid, as the store answers: the client
// holds back the last byte until it has seen that r has no more, and cuts
// the request short otherwise, so the server records nothing.
//
// It sends nothing until healthz has said the server accepts uploads
// ([Client.ProbeUploads], cached): a server that has said it accepts none
// is ErrInvalid, and one whose healthz does not answer is [ErrUnavailable],
// indeterminate. So an ErrInvalid from the server itself always refuses
// this upload (over its limit, say), never uploads as such, and a caller
// may treat it as final (ADR 0029).
func (c *Client) Upload(ctx context.Context, f store.Fence, digest string, size int64, r io.Reader) error {
	path, err := pathOf("instances", f.Instance, "artifacts", digest)
	if err != nil {
		return err
	}
	if size < 0 {
		return fmt.Errorf("%w: negative artifact size %d", store.ErrInvalid, size)
	}
	if err = checkStrings(reflect.ValueOf(f)); err != nil {
		return err
	}
	up, err := c.ProbeUploads(ctx)
	if err != nil {
		return fmt.Errorf("%w: upload of %s: whether the server accepts uploads is unknown: %w", ErrUnavailable, digest, err)
	}
	if !up {
		return fmt.Errorf("%w: upload of %s: the server accepts no uploads", store.ErrInvalid, digest)
	}
	body := &exactReader{r: r, remaining: size}
	if size == 0 {
		more, perr := body.probe()
		if perr != nil {
			return fmt.Errorf("storehttp: upload of %s: reading the content: %w", digest, perr)
		}
		if more {
			return fmt.Errorf("%w: upload of %s: the content is longer than its size 0", store.ErrInvalid, digest)
		}
	}
	q := url.Values{"owner": {f.Owner}, "epoch": {strconv.FormatUint(f.Epoch, 10)}}
	data, _, err := c.do(ctx, request{
		method: http.MethodPut, path: path + "?" + q.Encode(), body: body,
		contentType: "application/octet-stream", accept: contentJSON, length: size, sized: true,
	})
	if wrong := body.wrongSize(); wrong != "" {
		return fmt.Errorf("%w: upload of %s: the content is %s than its size %d", store.ErrInvalid, digest, wrong, size)
	}
	if serr := body.sourceErr(); serr != nil {
		return fmt.Errorf("storehttp: upload of %s: reading the content: %w", digest, serr)
	}
	if err != nil {
		return err
	}
	return acknowledged(http.MethodPut, path, data)
}

// errWrongSize cuts an upload's request short.
var errWrongSize = errors.New("storehttp: upload content does not match its size")

// exactReader yields exactly remaining bytes of r, holding back the last
// one until it has seen that r ends cleanly; a reader that is longer or
// shorter fails instead, recording which (wrongSize), and so does one
// whose read fails, recording its error (sourceErr), as the store's own
// check does. The transport reads it on its own goroutine, so the records
// are atomic.
type exactReader struct {
	r         io.Reader
	srcErr    atomic.Pointer[error]
	remaining int64
	wrong     atomic.Int32
}

// sourceErr returns the reader's own error, if a read of it failed.
func (e *exactReader) sourceErr() error {
	if p := e.srcErr.Load(); p != nil {
		return *p
	}
	return nil
}

// fail records the reader's error and returns it to the transport.
func (e *exactReader) fail(err error) (int, error) {
	e.srcErr.CompareAndSwap(nil, &err)
	return 0, err
}

const (
	sizeLonger int32 = iota + 1
	sizeShorter
)

// wrongSize returns "longer" or "shorter" for a reader that was, else "".
func (e *exactReader) wrongSize() string {
	switch e.wrong.Load() {
	case sizeLonger:
		return "longer"
	case sizeShorter:
		return "shorter"
	}
	return ""
}

func (e *exactReader) Read(p []byte) (int, error) {
	if e.wrong.Load() != 0 {
		return 0, errWrongSize
	}
	if e.remaining == 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > e.remaining {
		p = p[:e.remaining]
	}
	n, err := e.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return e.fail(err)
	}
	e.remaining -= int64(n)
	if e.remaining == 0 && n > 0 {
		more, perr := e.probe()
		if perr != nil {
			return e.fail(perr)
		}
		if more {
			e.wrong.Store(sizeLonger)
			return 0, errWrongSize
		}
	}
	if errors.Is(err, io.EOF) && e.remaining > 0 {
		e.wrong.Store(sizeShorter)
		return 0, errWrongSize
	}
	return n, nil
}

// probe reports whether r holds another byte, or the error that ends it,
// io.EOF being a clean end.
func (e *exactReader) probe() (bool, error) {
	var b [1]byte
	for {
		n, err := e.r.Read(b[:])
		if n > 0 {
			return true, nil
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err //nolint:wrapcheck // the caller's reader's own error, wrapped by Upload
		}
	}
}

// Claim takes ownership of an instance.
func (c *Client) Claim(ctx context.Context, instance, owner string, lease time.Duration) (store.Ownership, error) {
	path, err := pathOf("instances", instance, "claim")
	if err != nil {
		return store.Ownership{}, err
	}
	var own store.Ownership
	err = c.call(ctx, http.MethodPost, path, claimRequest{Owner: owner, Lease: int64(lease)}, &own)
	return own, err
}

// Heartbeat extends the fenced owner's lease.
func (c *Client) Heartbeat(ctx context.Context, f store.Fence, lease time.Duration) (store.Ownership, *store.CancelRequest, error) {
	path, err := pathOf("instances", f.Instance, "heartbeat")
	if err != nil {
		return store.Ownership{}, nil, err
	}
	var out heartbeatResponse
	if err = c.call(ctx, http.MethodPost, path, heartbeatRequest{Fence: f, Lease: int64(lease)}, &out); err != nil {
		return store.Ownership{}, nil, err
	}
	return out.Ownership, out.CancelRequest, nil
}

// Release clears the fenced owner.
func (c *Client) Release(ctx context.Context, f store.Fence) error {
	path, err := pathOf("instances", f.Instance, "release")
	if err != nil {
		return err
	}
	return c.call(ctx, http.MethodPost, path, releaseRequest{Fence: f}, nil)
}

// EnqueueTrigger queues a trigger.
func (c *Client) EnqueueTrigger(ctx context.Context, t store.Trigger) (store.Trigger, error) {
	path, err := pathOf("instances", t.Instance, "triggers")
	if err != nil {
		return store.Trigger{}, err
	}
	var out store.Trigger
	err = c.call(ctx, http.MethodPost, path, t, &out)
	return out, err
}

// RemoveTrigger removes a queued trigger.
func (c *Client) RemoveTrigger(ctx context.Context, instance, id string) error {
	path, err := pathOf("instances", instance, "triggers", id)
	if err != nil {
		return err
	}
	return c.call(ctx, http.MethodDelete, path, nil, nil)
}

// CreateRun creates a run record.
func (c *Client) CreateRun(ctx context.Context, r store.Run) (store.Run, bool, error) {
	path, err := pathOf("instances", r.Instance, "runs")
	if err != nil {
		return store.Run{}, false, err
	}
	var out createRunResponse
	if err = c.call(ctx, http.MethodPost, path, r, &out); err != nil {
		return store.Run{}, false, err
	}
	return out.Run, out.Created, nil
}

// RequestCancel records a cancel request for a run.
func (c *Client) RequestCancel(ctx context.Context, run string, cause store.CancelCause) (store.CancelRequest, bool, error) {
	path, err := pathOf("runs", run, "cancel")
	if err != nil {
		return store.CancelRequest{}, false, err
	}
	var out requestCancelResponse
	if err = c.call(ctx, http.MethodPost, path, cancelRequestBody{Cause: cause}, &out); err != nil {
		return store.CancelRequest{}, false, err
	}
	return out.Request, out.Recorded, nil
}

// Ownership returns an instance's ownership record.
func (c *Client) Ownership(ctx context.Context, instance string) (store.Ownership, error) {
	path, err := pathOf("instances", instance, "ownership")
	if err != nil {
		return store.Ownership{}, err
	}
	var out store.Ownership
	err = c.get(ctx, path, nil, &out)
	return out, err
}

// Claimable returns the ready runs.
func (c *Client) Claimable(ctx context.Context) ([]store.Claimable, error) {
	var out []store.Claimable
	err := c.get(ctx, "/v1/claimable", nil, &out)
	return out, err
}

// Run returns a run record.
func (c *Client) Run(ctx context.Context, id string) (store.Run, error) {
	path, err := pathOf("runs", id)
	if err != nil {
		return store.Run{}, err
	}
	var out store.Run
	err = c.get(ctx, path, nil, &out)
	return out, err
}

// CancelRequest returns a run's cancel request, if it has one.
func (c *Client) CancelRequest(ctx context.Context, run string) (store.CancelRequest, bool, error) {
	path, err := pathOf("runs", run, "cancel")
	if err != nil {
		return store.CancelRequest{}, false, err
	}
	var out cancelReadResponse
	if err = c.get(ctx, path, nil, &out); err != nil || out.Request == nil {
		return store.CancelRequest{}, false, err
	}
	return *out.Request, true, nil
}

// ActiveRun returns an instance's non-terminal run, if it has one.
func (c *Client) ActiveRun(ctx context.Context, instance string) (store.Run, bool, error) {
	path, err := pathOf("instances", instance, "active-run")
	if err != nil {
		return store.Run{}, false, err
	}
	var out activeRunResponse
	if err = c.get(ctx, path, nil, &out); err != nil || out.Run == nil {
		return store.Run{}, false, err
	}
	return *out.Run, true, nil
}

// RunByTrigger returns the run made for an instance's trigger, if one
// exists.
func (c *Client) RunByTrigger(ctx context.Context, instance, triggerID string) (store.Run, bool, error) {
	path, err := pathOf("instances", instance, "run-by-trigger", triggerID)
	if err != nil {
		return store.Run{}, false, err
	}
	var out activeRunResponse
	if err = c.get(ctx, path, nil, &out); err != nil || out.Run == nil {
		return store.Run{}, false, err
	}
	return *out.Run, true, nil
}

// Runs returns a page of an instance's runs.
func (c *Client) Runs(ctx context.Context, instance string, q store.RunQuery) ([]store.Run, bool, error) {
	path, err := pathOf("instances", instance, "runs")
	if err != nil {
		return nil, false, err
	}
	v := url.Values{}
	if q.After != "" {
		v.Set("after", q.After)
	}
	for _, s := range q.Status {
		v.Add("status", string(s))
	}
	if q.Limit != 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	if q.Newest {
		v.Set("newest", "true")
	}
	var out runsResponse
	if err = c.get(ctx, path, v, &out); err != nil {
		return nil, false, err
	}
	return out.Runs, out.More, nil
}

// Triggers returns an instance's queued triggers.
func (c *Client) Triggers(ctx context.Context, instance string) ([]store.Trigger, error) {
	path, err := pathOf("instances", instance, "triggers")
	if err != nil {
		return nil, err
	}
	var out []store.Trigger
	err = c.get(ctx, path, nil, &out)
	return out, err
}

// LatestCheckpoint returns an instance's latest checkpoint, if it has
// any.
func (c *Client) LatestCheckpoint(ctx context.Context, instance string) (store.Checkpoint, bool, error) {
	path, err := pathOf("instances", instance, "checkpoints")
	if err != nil {
		return store.Checkpoint{}, false, err
	}
	var out checkpointResponse
	if err = c.get(ctx, path+"/latest", nil, &out); err != nil || out.Checkpoint == nil {
		return store.Checkpoint{}, false, err
	}
	return *out.Checkpoint, true, nil
}

// Checkpoint returns one checkpoint.
func (c *Client) Checkpoint(ctx context.Context, instance string, seq uint64) (store.Checkpoint, error) {
	path, err := pathOf("instances", instance, "checkpoints")
	if err != nil {
		return store.Checkpoint{}, err
	}
	var out store.Checkpoint
	err = c.get(ctx, path+"/"+strconv.FormatUint(seq, 10), nil, &out)
	return out, err
}

// Entries returns a run's entries after a sequence number.
func (c *Client) Entries(ctx context.Context, run string, after uint64) ([]store.Entry, error) {
	path, err := pathOf("runs", run, "entries")
	if err != nil {
		return nil, err
	}
	var out []store.Entry
	err = c.get(ctx, path, afterQuery(after), &out)
	return out, err
}

// afterQuery is the query of a read after a sequence number.
func afterQuery(after uint64) url.Values {
	if after == 0 {
		return nil
	}
	return url.Values{"after": {strconv.FormatUint(after, 10)}}
}

// Artifact returns an artifact linked to the instance. The content's
// digest and size are checked against the metadata; a mismatch is an
// indeterminate error. It holds the whole artifact; OpenArtifact streams
// it.
func (c *Client) Artifact(ctx context.Context, instance, digest string) (store.ArtifactMeta, []byte, error) {
	path, err := pathOf("instances", instance, "artifacts", digest)
	if err != nil {
		return store.ArtifactMeta{}, nil, err
	}
	content, h, err := c.do(ctx, request{method: http.MethodGet, path: path, accept: "application/octet-stream"})
	if err != nil {
		return store.ArtifactMeta{}, nil, err
	}
	meta, err := artifactMeta(h, digest)
	if err != nil {
		return store.ArtifactMeta{}, nil, err
	}
	sum := sha256.Sum256(content)
	if hex.EncodeToString(sum[:]) != meta.Digest || int64(len(content)) != meta.Size {
		return store.ArtifactMeta{}, nil, fmt.Errorf("storehttp: artifact %s: content does not match its metadata", digest)
	}
	return meta, content, nil
}

// OpenArtifact implements store.ArtifactOpener: the artifact's content
// streamed from the response, checked against its metadata as it is read;
// a mismatch or a broken response is an error from Read, never io.EOF.
// The caller closes the reader.
func (c *Client) OpenArtifact(ctx context.Context, instance, digest string) (store.ArtifactMeta, io.ReadCloser, error) {
	path, err := pathOf("instances", instance, "artifacts", digest)
	if err != nil {
		return store.ArtifactMeta{}, nil, err
	}
	resp, done, err := c.send(ctx, request{method: http.MethodGet, path: path, accept: "application/octet-stream"}) //nolint:bodyclose // the returned reader's Close closes it
	if err != nil {
		return store.ArtifactMeta{}, nil, err
	}
	meta, err := artifactMeta(resp.Header, digest)
	if err != nil {
		done()
		return store.ArtifactMeta{}, nil, err
	}
	return meta, digestio.NewReadCloser(closerFunc{Reader: resp.Body, close: done}, meta.Digest, meta.Size), nil
}

// artifactMeta decodes an artifact response's metadata header, which must
// name the digest asked for.
func artifactMeta(h http.Header, digest string) (store.ArtifactMeta, error) {
	var meta store.ArtifactMeta
	raw, err := base64.StdEncoding.DecodeString(h.Get(headerArtifactMeta))
	if err == nil {
		err = json.Unmarshal(raw, &meta)
	}
	if err != nil {
		return store.ArtifactMeta{}, fmt.Errorf("storehttp: artifact %s: metadata header: %w", digest, err)
	}
	if meta.Digest != digest || meta.Size < 0 {
		return store.ArtifactMeta{}, fmt.Errorf("storehttp: artifact %s: content does not match its metadata", digest)
	}
	return meta, nil
}

// closerFunc is a reader closed by a func.
type closerFunc struct {
	io.Reader
	close func()
}

func (c closerFunc) Close() error {
	c.close()
	return nil
}

// Object returns an object.
func (c *Client) Object(ctx context.Context, namespace, key string) (store.Object, bool, error) {
	path, err := pathOf("namespaces", namespace, "object")
	if err != nil {
		return store.Object{}, false, err
	}
	var out objectResponse
	if err = c.get(ctx, path, url.Values{"key": {key}}, &out); err != nil {
		return store.Object{}, false, err
	}
	return out.Object, out.OK, nil
}

// ListObjects returns the keys in a namespace that start with prefix.
func (c *Client) ListObjects(ctx context.Context, namespace, prefix string) ([]store.ObjectInfo, error) {
	path, err := pathOf("namespaces", namespace, "objects")
	if err != nil {
		return nil, err
	}
	var q url.Values
	if prefix != "" {
		q = url.Values{"prefix": {prefix}}
	}
	var out []store.ObjectInfo
	err = c.get(ctx, path, q, &out)
	return out, err
}

// AppendEvents stores telemetry events.
func (c *Client) AppendEvents(ctx context.Context, events []store.Event) error {
	return c.call(ctx, http.MethodPost, "/v1/events", eventsRequest{Events: events}, nil)
}

// Events returns a run's telemetry events after a sequence number.
func (c *Client) Events(ctx context.Context, run string, after uint64) ([]store.Event, error) {
	path, err := pathOf("runs", run, "events")
	if err != nil {
		return nil, err
	}
	var out []store.Event
	err = c.get(ctx, path, afterQuery(after), &out)
	return out, err
}

// Status returns a run's derived status ([agent.Status]) from the server
// in one call, rather than the several reads agent.Status makes through
// the client.
func (c *Client) Status(ctx context.Context, run string) (agent.RunStatus, error) {
	path, err := pathOf("runs", run, "status")
	if err != nil {
		return agent.RunStatus{}, err
	}
	var out agent.RunStatus
	err = c.get(ctx, path, nil, &out)
	return out, err
}

// InstanceStatus returns an instance's derived status
// ([agent.InstanceStatus]) from the server in one call.
func (c *Client) InstanceStatus(ctx context.Context, instance string) (agent.InstanceReport, error) {
	path, err := pathOf("instances", instance, "status")
	if err != nil {
		return agent.InstanceReport{}, err
	}
	var out agent.InstanceReport
	err = c.get(ctx, path, nil, &out)
	return out, err
}

// Health returns the server's health. A server whose store does not
// answer replies 503 with the same body, which Health returns with no
// error.
func (c *Client) Health(ctx context.Context) (Health, error) {
	if c.closed.Load() {
		return Health{}, fmt.Errorf("storehttp: client closed: %w", store.ErrUnusable)
	}
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/v1/healthz", http.NoBody)
	if err != nil {
		return Health{}, fmt.Errorf("storehttp: building the request: %w", err)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return Health{}, fmt.Errorf("storehttp: healthz: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusServiceUnavailable {
		return Health{}, fmt.Errorf("storehttp: healthz: HTTP %d", resp.StatusCode)
	}
	var h Health
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err == nil {
		err = json.Unmarshal(data, &h)
	}
	if err != nil {
		return Health{}, fmt.Errorf("storehttp: healthz: HTTP %d: %w", resp.StatusCode, err)
	}
	return h, nil
}

// checkStrings refuses a request holding a string that is not valid UTF-8
// with store.ErrInvalid, as the store refuses it: encoding/json would
// replace the invalid bytes with U+FFFD, so the server would see, and the
// store keep, another string than the caller's. Raw JSON values travel
// byte for byte and the handler refuses invalid UTF-8 in them; identifiers
// in a path or query are percent-encoded byte for byte and the store
// refuses them.
func checkStrings(v reflect.Value) error {
	switch v.Kind() {
	case reflect.String:
		if !utf8.ValidString(v.String()) {
			return fmt.Errorf("%w: a string in the request is not valid UTF-8", store.ErrInvalid)
		}
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			return checkStrings(v.Elem())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				if err := checkStrings(v.Field(i)); err != nil {
					return err
				}
			}
		}
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return nil
		}
		for i := range v.Len() {
			if err := checkStrings(v.Index(i)); err != nil {
				return err
			}
		}
	}
	return nil
}
