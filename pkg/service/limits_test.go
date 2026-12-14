package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// enqueue reports whether a message was let through: the store is nil here, so
// reaching the database panics.
func enqueue(s *Service, msg Message) (err error, accepted bool) {
	defer func() { accepted = recover() != nil }()
	return s.EnqueueTx(context.Background(), nil, msg), false
}

// office#870
func TestAMessageIsCheckedBeforeTheDatabase(t *testing.T) {
	const url = "https://partner.example.com/hook"
	x := func(n int) string { return strings.Repeat("é", n) }
	body := func(n int) json.RawMessage { return json.RawMessage(`"` + strings.Repeat("a", n-2) + `"`) }
	for _, tc := range []struct {
		name string
		msg  Message
		want string // empty: accepted
	}{
		{"an ordinary message", Message{EventType: "order.created", TargetURL: url, Payload: map[string]int{"a": 1}}, ""},
		{"another port", Message{EventType: "e", TargetURL: "https://partner.example.com:8443/hook"}, ""},
		{"a public address", Message{EventType: "e", TargetURL: "https://1.1.1.1/"}, ""},
		{"everything at its limit", Message{EventType: x(128), TargetURL: "https://e.fr/" + strings.Repeat("a", 1987), Payload: body(256 * 1024), MaxAttempts: 20, TenantID: x(64), CreatedBy: x(128)}, ""},
		{"an escaped backslash", Message{EventType: "e", TargetURL: url, Payload: map[string]string{"a": `\u0000`}}, ""},

		{"the metadata service", Message{EventType: "e", TargetURL: "http://169.254.169.254/"}, "target_url"},
		{"the metadata service in https", Message{EventType: "e", TargetURL: "https://169.254.169.254/"}, "target_url"},
		{"a private address", Message{EventType: "e", TargetURL: "https://10.0.0.5/"}, "target_url"},
		{"our own machine", Message{EventType: "e", TargetURL: "https://[::1]:5432/"}, "target_url"},
		{"localhost", Message{EventType: "e", TargetURL: "https://localhost/"}, "target_url"},
		{"a name of our network", Message{EventType: "e", TargetURL: "https://postgres:5432/"}, "target_url"},
		{"http", Message{EventType: "e", TargetURL: "http://partner.example.com/"}, "target_url"},
		{"another scheme", Message{EventType: "e", TargetURL: "file:///etc/passwd"}, "target_url"},
		{"a user name", Message{EventType: "e", TargetURL: "https://a:b@partner.example.com/"}, "target_url"},
		{"no address", Message{EventType: "e"}, "target_url"},
		{"a long address", Message{EventType: "e", TargetURL: "https://e.fr/" + strings.Repeat("a", 1988)}, "target_url is 2,001 characters; the limit is 2,000"},
		{"a long event type", Message{EventType: x(129), TargetURL: url}, "event_type is 129 characters; the limit is 128"},
		{"a body over 256 KB", Message{EventType: "e", TargetURL: url, Payload: body(256*1024 + 1)}, "payload is 262,145 bytes; the limit is 262,144"},
		{"a body that is not JSON", Message{EventType: "e", TargetURL: url, Payload: []byte("a=b")}, "payload must be JSON"},
		{"an empty body", Message{EventType: "e", TargetURL: url, Payload: []byte{}}, "payload must be JSON"},
		{"a hidden character", Message{EventType: "e", TargetURL: url, Payload: map[string]string{"a": "\x00"}}, "hidden character"},
		{"21 attempts", Message{EventType: "e", TargetURL: url, MaxAttempts: 21}, "max_attempts is 21; the limit is 20"},
		{"a long organization", Message{EventType: "e", TargetURL: url, TenantID: x(65)}, "tenant_id is 65 characters"},
		{"a long author", Message{EventType: "e", TargetURL: url, CreatedBy: x(129)}, "created_by is 129 characters"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err, accepted := enqueue(NewService(nil), tc.msg)
			if tc.want == "" {
				if !accepted {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if accepted || err == nil || !strings.Contains(fmt.Sprint(err), tc.want) {
				t.Fatalf("accepted %v, error %v; want %q", accepted, err, tc.want)
			}
		})
	}
}
