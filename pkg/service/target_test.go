package service

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cto-up/core-lib/pkg/shared/egress"
	"github.com/cto-up/outbox-lib/pkg/db/repository"
)

// office#870
func TestAMessageIsSentToPublicHostsAndRegisteredOnes(t *testing.T) {
	var got string
	var secretCalls atomic.Int32
	secret := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { secretCalls.Add(1) }))
	defer secret.Close()
	ours := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, secret.URL, http.StatusTemporaryRedirect)
		case "/home":
			http.Redirect(w, r, "/hook", http.StatusTemporaryRedirect)
		case "/broken":
			w.WriteHeader(http.StatusBadGateway)
		default:
			b, _ := io.ReadAll(r.Body)
			got = r.Method + " " + r.Header.Get("Content-Type") + " " + string(b)
		}
	}))
	defer ours.Close()
	s := NewService(nil, AllowTargets(ours.URL, "care://invocations"))
	send := func(url string) error {
		return s.Deliver(t.Context(), repository.OutbOutboxMessage{TargetUrl: url, Payload: []byte(`{"a":1}`)})
	}

	for _, path := range []string{"/hook", "/home"} {
		got = ""
		if err := send(ours.URL + path); err != nil || got != `POST application/json {"a":1}` {
			t.Errorf("%s: %v, received %q", path, err, got)
		}
	}
	if err := send(ours.URL + "/broken"); err == nil || err.Error() != "HTTP 502" {
		t.Errorf("a failing target: %v", err)
	}

	// "localhost." passes as a name and leads to 127.0.0.1 once resolved.
	port := secret.URL[strings.LastIndex(secret.URL, ":"):]
	if err := send("https://localhost." + port); !errors.Is(err, egress.ErrRefused) {
		t.Errorf("a name that leads to a private address: %v", err)
	}
	for name, url := range map[string]string{
		"a redirect to a private address":  ours.URL + "/away",
		"a private address":                secret.URL,
		"a message stored before the rule": "http://169.254.169.254/",
	} {
		if err := send(url); err == nil || !strings.Contains(err.Error(), "target_url is") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := secretCalls.Load(); n != 0 {
		t.Errorf("the private server was called %d times", n)
	}

	if err, accepted := enqueue(s, Message{EventType: "e", TargetURL: "care://invocations/1"}); !accepted {
		t.Errorf("a registered target: %v", err)
	}
	if _, accepted := enqueue(s, Message{EventType: "e", TargetURL: ours.URL + "1/"}); accepted {
		t.Error("a target that starts like a registered one was accepted")
	}
}
