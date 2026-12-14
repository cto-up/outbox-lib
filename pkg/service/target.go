package service

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cto-up/core-lib/pkg/shared/egress"
	"github.com/cto-up/core-lib/pkg/shared/inputlimit"
	"github.com/cto-up/outbox-lib/pkg/db/repository"
)

const deliveryTimeout = 15 * time.Second

// Option configures a Service.
type Option func(*targets)

// AllowTargets names the addresses of our own a message may go to: they need
// not be https nor public, as "http://scribe:8080" or "care://invocations" for
// a message the host handles itself. Each is a scheme and a host, with its
// port; every path under it is allowed.
func AllowTargets(origins ...string) Option {
	return func(t *targets) {
		for _, o := range origins {
			u, err := url.Parse(o)
			if err != nil || u.Scheme == "" || u.Host == "" {
				panic(fmt.Sprintf("outbox: AllowTargets: %q is not a scheme and a host, such as http://scribe:8080", o))
			}
			t.allowed[origin(u)] = true
		}
	}
}

// targets decides where a message may go, and sends it there.
type targets struct {
	allowed map[string]bool
	public  http.RoundTripper
	private http.RoundTripper
}

func newTargets(opts []Option) *targets {
	t := &targets{allowed: map[string]bool{}, public: transport(false), private: transport(true)}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

// transport uses no proxy: the dialer must see the address of the target, not
// that of a proxy.
func transport(allowPrivate bool) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = egress.Dialer(allowPrivate).DialContext
	return t
}

func origin(u *url.URL) string { return strings.ToLower(u.Scheme + "://" + u.Host) }

func (t *targets) check(u *url.URL) error {
	refused := func(why string) error {
		return inputlimit.InvalidFormatError{Field: "target_url", Rule: fmt.Sprintf(
			"is %s, %s; it must be https:// on a public host, or registered in code with AllowTargets", origin(u), why)}
	}
	if u.User != nil {
		return refused("with a user name")
	}
	if t.allowed[origin(u)] {
		return nil
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return refused("which is not https")
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		if err := egress.Dialer(false).Control("tcp", net.JoinHostPort(host, "443"), nil); err != nil {
			return refused("which is a private address")
		}
	} else if !strings.Contains(host, ".") {
		return refused("which is not a public name")
	}
	return nil
}

// RoundTrip runs for the target and for each redirect, so both follow the rule.
// A public name that leads to a private address is refused by the dialer.
func (t *targets) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.check(req.URL); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	if t.allowed[origin(req.URL)] {
		return t.private.RoundTrip(req)
	}
	return t.public.RoundTrip(req)
}

// Deliver posts a stored message to its target. The host's dispatcher calls it
// and records the outcome.
func (s *Service) Deliver(ctx context.Context, msg repository.OutbOutboxMessage) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, msg.TargetUrl, bytes.NewReader(msg.Payload))
	if err != nil {
		return fmt.Errorf("outbox.Deliver: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: deliveryTimeout, Transport: s.targets}).Do(req)
	if err != nil {
		return fmt.Errorf("outbox.Deliver: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
