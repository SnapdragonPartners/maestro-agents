package apphost

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
)

// cookiePrefix begins the session cookie's name, which ends with the
// server's port (ADR 0032, item 18): browsers scope cookies by host, not
// port, so two servers on one computer must not share a name.
const cookiePrefix = "maestro_agents_session_"

// maxSessions bounds the sign-ins kept: each use of the link opens one,
// and past this the oldest is dropped and signs in again.
const maxSessions = 64

// session is one browser's sign-in.
type session struct {
	// csrf is what every unsafe request under the session must carry.
	csrf string
	// operator is the name the person typed with their last answer, which
	// the sessions' mutex guards.
	operator string
}

// sessions are the process's sign-ins, in memory: they end with it.
type sessions struct {
	m      map[string]*session
	cookie string
	// order is the sessions' IDs, oldest first.
	order []string
	mu    sync.Mutex
}

// operator is the name a session last answered under, or none.
func (ss *sessions) operator(sess *session) string {
	if sess == nil {
		return ""
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return sess.operator
}

func (ss *sessions) setOperator(sess *session, name string) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	sess.operator = name
}

func randomHex() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// open starts a session and returns its cookie. It is not Secure:
// loopback is served over plain HTTP.
func (ss *sessions) open() *http.Cookie {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	id := randomHex()
	for len(ss.order) >= maxSessions {
		delete(ss.m, ss.order[0])
		ss.order = ss.order[1:]
	}
	ss.m[id] = &session{csrf: randomHex()}
	ss.order = append(ss.order, id)
	return &http.Cookie{Name: ss.cookie, Value: id, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode} //nolint:gosec // G124: loopback, plain HTTP
}

// of returns the request's session, nil without exactly one cookie of the
// app's name that names one. Occurrences are counted as sent:
// CookiesNamed leaves out those it cannot parse.
func (ss *sessions) of(r *http.Request) *session {
	sent := 0
	for _, line := range r.Header["Cookie"] {
		for part := range strings.SplitSeq(line, ";") {
			if name, _, _ := strings.Cut(part, "="); strings.TrimSpace(name) == ss.cookie {
				sent++
			}
		}
	}
	c := r.CookiesNamed(ss.cookie)
	if sent != 1 || len(c) != 1 {
		return nil
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.m[c[0].Value]
}

// same compares two secrets in constant time; an empty one matches
// nothing.
func same(got, want string) bool {
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}
