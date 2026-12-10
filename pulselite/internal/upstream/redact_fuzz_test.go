package upstream

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
)

// fuzzRPCError is a JSON-RPC error with data, as the rpc client returns it.
type fuzzRPCError struct {
	msg  string
	code int
	data any
}

func (e *fuzzRPCError) Error() string  { return e.msg }
func (e *fuzzRPCError) ErrorCode() int { return e.code }
func (e *fuzzRPCError) ErrorData() any { return e.data }

// secretURL puts secret in the userinfo, the path or the query of an
// endpoint URL. ok is false for secrets the redaction does not promise to
// hide: path and query parts shorter than minSecretLen are route names.
func secretURL(secret string, where uint8) (raw string, ok bool) {
	if len(secret) < minSecretLen || strings.ContainsAny(secret, "<>") || !isPrint(secret) {
		return "", false // < and > could join a secret across a "<redacted>" mark
	}
	u := url.URL{Scheme: "https", Host: "rpc.example.org"}
	switch where % 4 {
	case 0:
		u.User = url.User(secret)
	case 1:
		u.User = url.UserPassword("rpcuser", secret)
	case 2:
		if strings.Contains(secret, "/") {
			return "", false // a path segment holds no slash
		}
		u.Path = "/v2/" + secret
	case 3:
		u.Path = "/rpc"
		u.RawQuery = "apikey=" + url.QueryEscape(secret)
	}
	return u.String(), true
}

func isPrint(s string) bool {
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			return false
		}
	}
	return true
}

// echo returns a piece of raw (the secret itself, the whole URL, its path,
// query or userinfo) in the form an upstream could write it: as it is,
// percent-encoded (also with lower case hex), JSON-escaped, or in base64.
func echo(raw, secret string, form uint8) string {
	u, _ := url.Parse(raw)
	pieces := []string{secret, raw, u.EscapedPath(), u.Path, u.RawQuery, u.User.String()}
	p := pieces[int(form>>3)%len(pieces)]
	switch form % 8 {
	case 1:
		return url.PathEscape(p)
	case 2:
		return url.QueryEscape(p)
	case 3:
		return lowerHex(url.QueryEscape(p))
	case 4:
		b, _ := json.Marshal(p) // Go escapes <, > and & as < ...
		return strings.Trim(string(b), `"`)
	case 5:
		b, _ := json.Marshal(p) // some encoders also escape the slash
		return strings.ReplaceAll(strings.Trim(string(b), `"`), "/", `\/`)
	case 6: // an Authorization header
		if u.User == nil {
			return p
		}
		pw, _ := u.User.Password()
		return base64.StdEncoding.EncodeToString([]byte(u.User.Username() + ":" + pw))
	}
	return p
}

// lowerHex writes the hex digits of %XX escapes in lower case.
func lowerHex(s string) string {
	b := []byte(s)
	for i := 0; i+2 < len(b); i++ {
		if b[i] == '%' {
			b[i+1], b[i+2] = strings.ToLower(string(b[i+1]))[0], strings.ToLower(string(b[i+2]))[0]
		}
	}
	return string(b)
}

// shows reports whether a reader of text can see secret in it: as it is, or
// after JSON, percent or base64 decoding, and with fold in any letter case.
func shows(text, secret string, fold bool) bool {
	texts := []string{text}
	var v any
	if json.Unmarshal([]byte(text), &v) == nil {
		texts = append(texts, jsonStrings(v)...)
	}
	for _, t := range texts {
		forms := []string{t}
		if d, err := url.PathUnescape(t); err == nil {
			forms = append(forms, d)
		}
		if d, err := url.QueryUnescape(t); err == nil {
			forms = append(forms, d)
		}
		for _, w := range strings.FieldsFunc(t, func(r rune) bool { return strings.ContainsRune(` "':,;`, r) }) {
			if d, err := base64.StdEncoding.DecodeString(w); err == nil {
				forms = append(forms, string(d))
			}
		}
		for _, f := range forms {
			if strings.Contains(f, secret) || fold && strings.Contains(strings.ToLower(f), strings.ToLower(secret)) {
				return true
			}
		}
	}
	return false
}

func jsonStrings(v any) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, x := range v {
			out = append(out, jsonStrings(x)...)
		}
		return out
	case map[string]any:
		var out []string
		for k, x := range v {
			out = append(out, k)
			out = append(out, jsonStrings(x)...)
		}
		return out
	}
	return nil
}

var redactSeeds = []struct {
	secret      string
	where, form uint8
	reply       string
}{
	{"9aa3d95b3bc440fa88ea12eaa4456161", 2, 0, "invalid project id %s"},
	{"9aa3d95b3bc440fa88ea12eaa4456161", 2, 8, "bad request to %s"},
	{"aBcD_123-xyzKEY", 3, 32, "unknown query %s"},
	{"MIX:KEY0123456789", 2, 3, "bad key %s"},
	{"MIX:KEY0123456789", 2, 19, "bad path %s"},
	{"p&ssw0rd&more", 1, 4, "auth failed for %s"},
	{"s3cret/pass+word", 1, 5, "denied: %s"},
	{"s3cret/pass+word", 1, 46, "denied: %s"},
	{"rpcuser-long", 0, 6, "Basic %s rejected"},
	{"%41%42%43key", 2, 1, "no route %s"},
}
