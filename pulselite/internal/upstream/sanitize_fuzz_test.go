package upstream

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/rpc"
)

// FuzzSanitize: an error from an upstream never shows the endpoint's secret
// in any letter case, in its message or its data, and a JSON-RPC error keeps
// its code.
func FuzzSanitize(f *testing.F) {
	for _, s := range redactSeeds {
		f.Add(s.secret, s.where, s.form, s.reply, s.reply)
	}
	// Only the error data echoes the password, in its escaped URL form.
	f.Add("ab%cd1234", uint8(1), uint8(1), "invalid params", "denied for %s")
	f.Fuzz(func(t *testing.T, secret string, where, form uint8, msg, data string) {
		raw, ok := secretURL(secret, where)
		if !ok || strings.Contains("upstream rpc.example.org: request failed", strings.ToLower(secret)) || joinsPrefix(secret) {
			return // the host and the generic message are shown by design
		}
		e := echo(raw, secret, form)
		in := &fuzzRPCError{msg: strings.ReplaceAll(msg, "%s", e), code: -32000 - int(form), data: strings.ReplaceAll(data, "%s", strings.ToUpper(e))}
		for _, err := range []error{in, fmt.Errorf("call: %w", in), errors.New(in.msg)} {
			out := sanitize(raw, "rpc.example.org", err)
			texts := []string{out.Error()}
			var de rpc.DataError
			if errors.As(out, &de) {
				texts = append(texts, fmt.Sprint(de.ErrorData()))
			}
			for _, text := range texts {
				if shows(text, secret, true) {
					t.Fatalf("error %q for %s shows the secret %q", text, raw, secret)
				}
			}
			var re rpc.Error
			if errors.As(err, &re) && (!errors.As(out, &re) || re.ErrorCode() != in.code) {
				t.Fatalf("error %q lost its code %d", out, in.code)
			}
		}
	})
}

// joinsPrefix reports whether secret can start inside the "upstream <host>: "
// prefix that sanitize adds, so that the prefix and the reply form it.
func joinsPrefix(secret string) bool {
	const p = "upstream rpc.example.org: "
	for k := 1; k <= len(secret) && k <= len(p); k++ {
		if strings.HasSuffix(p, strings.ToLower(secret[:k])) {
			return true
		}
	}
	return false
}
