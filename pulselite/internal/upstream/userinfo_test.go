package upstream

import (
	"errors"
	"testing"
)

// The user name and password in an endpoint URL never reach an error message.
func TestSanitizeHidesUserinfo(t *testing.T) {
	const raw, host = "https://alice42:fake%40pass@node.example/", "node.example"
	for _, c := range []struct{ name, text, want string }{
		{"as sent", "login alice42 with fake@pass refused", "upstream node.example: login <redacted> with <redacted> refused"},
		{"user name only", "no account alice42", "upstream node.example: no account <redacted>"},
		// A form that scrubbing does not know drops the whole message.
		{"escaped password", "login with fake%40pass refused", "upstream node.example: request failed"},
		{"other letter case", "no account ALICE42", "upstream node.example: request failed"},
	} {
		if err := sanitize(raw, host, errors.New(c.text)); err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v, want %s", c.name, err, c.want)
		}
	}
}
