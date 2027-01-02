// Package iamtest is an in-process stand-in for SeaweedFS's embedded IAM API, for tests
// that need something a real server can't do on demand: hang partway through a mint, or
// fail one particular call. It speaks the real wire protocol, so the production AWS SDK
// client is what gets exercised. Ordinary behavior is still tested against the real
// server (see requireSeaweedFS in internal/backend/s3).
//
// It copies three behaviors of SeaweedFS 4.48 that the cleanup code depends on:
//   - ListUsers reports no creation date.
//   - DeleteUser removes the user and its keys but NOT its inline policy.
//   - DeleteUserPolicy is refused once the user is gone.
package iamtest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"testing"
)

// Server is the fake. Create one with New.
type Server struct {
	URL string

	mu       sync.Mutex
	users    map[string]bool
	policies map[string]bool // keyed by user; outlives the user, as on the real server
	hang     map[string]bool
	fail     map[string]bool
	calls    map[string]int
	release  chan struct{}
}

// New starts a fake that is shut down when the test ends.
func New(t *testing.T) *Server {
	t.Helper()
	s := &Server{
		users: map[string]bool{}, policies: map[string]bool{},
		hang: map[string]bool{}, fail: map[string]bool{}, calls: map[string]int{},
		release: make(chan struct{}),
	}
	srv := httptest.NewServer(s)
	s.URL = srv.URL
	t.Cleanup(func() {
		close(s.release)
		srv.Close()
	})
	return s
}

// Hang makes every later call to action take effect but never answer: what a caller sees
// when a slow server outlasts its deadline.
func (s *Server) Hang(action string) { s.set(s.hang, action, true) }

// Fail makes every later call to action be refused without taking effect.
func (s *Server) Fail(action string) { s.set(s.fail, action, true) }

// Recover undoes Hang and Fail for action.
func (s *Server) Recover(action string) {
	s.set(s.hang, action, false)
	s.set(s.fail, action, false)
}

func (s *Server) set(m map[string]bool, action string, v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m[action] = v
}

// AddUser creates a user with an inline policy, as an earlier mint would have.
func (s *Server) AddUser(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users[name], s.policies[name] = true, true
}

// Users returns the existing user names, sorted.
func (s *Server) Users() []string { return s.names(s.users) }

// Policies returns the users that have a stored inline policy, sorted, including users
// that no longer exist.
func (s *Server) Policies() []string { return s.names(s.policies) }

// Calls returns how many times action has been received.
func (s *Server) Calls(action string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[action]
}

func (s *Server) names(m map[string]bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for n := range m {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	action, user := r.Form.Get("Action"), r.Form.Get("UserName")

	s.mu.Lock()
	s.calls[action]++
	hang := s.hang[action]
	status, body := http.StatusForbidden, errorBody("AccessDenied")
	if !s.fail[action] {
		status, body = s.apply(action, user)
	}
	s.mu.Unlock()

	if hang {
		select {
		case <-r.Context().Done():
		case <-s.release:
		}
		return
	}
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// apply runs with s.mu held.
func (s *Server) apply(action, user string) (int, string) {
	noSuchUser := func() (int, string) { return http.StatusNotFound, errorBody("NoSuchEntity") }
	result := ""
	switch action {
	case "CreateUser":
		if s.users[user] {
			return http.StatusConflict, errorBody("EntityAlreadyExists")
		}
		s.users[user] = true
		result = "<User><UserName>" + user + "</UserName></User>"
	case "PutUserPolicy":
		if !s.users[user] {
			return noSuchUser()
		}
		s.policies[user] = true
	case "CreateAccessKey":
		if !s.users[user] {
			return noSuchUser()
		}
		result = "<AccessKey><UserName>" + user + "</UserName><AccessKeyId>fake-key-id</AccessKeyId>" +
			"<SecretAccessKey>not-a-real-secret</SecretAccessKey><Status>Active</Status></AccessKey>"
	case "DeleteAccessKey":
		// SeaweedFS answers success whether or not the user or key exists.
	case "DeleteUserPolicy":
		if !s.users[user] {
			return noSuchUser()
		}
		delete(s.policies, user)
	case "DeleteUser":
		if !s.users[user] {
			return noSuchUser()
		}
		delete(s.users, user)
	case "ListUsers":
		names := make([]string, 0, len(s.users))
		for n := range s.users {
			names = append(names, n)
		}
		sort.Strings(names)
		result = "<Users>"
		for _, n := range names {
			result += "<member><UserName>" + n + "</UserName></member>"
		}
		result += "</Users>"
	default:
		return http.StatusNotImplemented, errorBody("NotImplemented")
	}
	return http.StatusOK, fmt.Sprintf("<%[1]sResponse><%[1]sResult>%[2]s</%[1]sResult></%[1]sResponse>", action, result)
}

func errorBody(code string) string {
	return "<ErrorResponse><Error><Type>Sender</Type><Code>" + code + "</Code><Message>" + code +
		"</Message></Error><RequestId>fake</RequestId></ErrorResponse>"
}
