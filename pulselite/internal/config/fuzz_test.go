package config

import (
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// FuzzParseSize: a size is an error, or a byte count that reads back the
// same and is what the number and unit say.
func FuzzParseSize(f *testing.F) {
	for _, s := range []string{"1GiB", "4GiB", "500MB", "8GB", "1073741824", "1.5KB", " 2 TiB ", "1gib",
		"18446744073709551615", "16EiB", "1e30GB", "NaN GB", "Inf TB", "-0B", "0x10MB", "1_000B", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		v, err := ParseSize(s)
		if err != nil {
			if err.Error() != fmt.Sprintf("invalid size %q", strings.TrimSpace(s)) {
				t.Fatalf("ParseSize(%q): unclear error %v", s, err)
			}
			return
		}
		if back, err := ParseSize(strconv.FormatUint(v, 10)); err != nil || back != v {
			t.Fatalf("ParseSize(%q) = %d does not read back: %d, %v", s, v, back, err)
		}
		// With a unit, the value is the number times the unit, rounded down.
		in := strings.ToUpper(strings.TrimSpace(s))
		for _, u := range []struct {
			suffix string
			mult   float64
		}{{"TIB", 1 << 40}, {"GIB", 1 << 30}, {"MIB", 1 << 20}, {"KIB", 1 << 10}, {"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3}, {"B", 1}} {
			if strings.HasSuffix(in, u.suffix) {
				num, _ := strconv.ParseFloat(strings.TrimSpace(in[:len(in)-len(u.suffix)]), 64)
				want := num * u.mult
				if !(want >= 0 && want < math.Exp2(64)) || math.Abs(float64(v)-math.Floor(want)) > want*1e-15+1 {
					t.Fatalf("ParseSize(%q) = %d, want %v bytes or an error", s, v, want)
				}
				return
			}
		}
	})
}

// FuzzParse: flag and environment values give a clean error or a setting
// that reads back the same. Environment values that do not parse fall back
// to the default (DevJuyoung's TestParseEnvironment).
func FuzzParse(f *testing.F) {
	f.Add("https://a.example, https://b.example/key,,", "true", "30s", "1GiB", "false", "1m30s")
	f.Add("", "0", "0", "", "", "")
	f.Add(" , ", "TRUE", "-1s", "16MiB", "yes", "30")
	f.Add("wss://x", "f", "1h2m3.5s", "17179869184", "1", "1e3s")
	f.Fuzz(func(t *testing.T, upstreams, hybrid, timeout, cache, envHybrid, envTimeout string) {
		if strings.ContainsRune(envHybrid+envTimeout+cache, 0) {
			return // the environment cannot hold a NUL byte
		}
		t.Setenv("PULSELITE_RPC_UPSTREAM_HYBRID_MODE", envHybrid)
		t.Setenv("PULSELITE_UPSTREAM_TIMEOUT", envTimeout)
		t.Setenv("PULSELITE_CACHE_MAX_BYTES", cache)
		cfg, err := Parse([]string{"--upstream=" + upstreams, "--upstream.hybrid=" + hybrid, "--disk.limit=1TiB"})
		if err == nil {
			for _, u := range cfg.Upstreams {
				if u == "" || u != strings.TrimSpace(u) || strings.Contains(u, ",") {
					t.Fatalf("upstream %q from %q", u, upstreams)
				}
			}
			again, err := Parse([]string{"--upstream=" + strings.Join(cfg.Upstreams, ","), "--disk.limit=1TiB"})
			if err != nil || !reflect.DeepEqual(again.Upstreams, cfg.Upstreams) {
				t.Fatalf("upstreams %q read back as %v, %v", cfg.Upstreams, again, err)
			}
			if b, err := strconv.ParseBool(hybrid); err != nil || b != cfg.UpstreamHybrid {
				t.Fatalf("--upstream.hybrid=%q gave %v", hybrid, cfg.UpstreamHybrid)
			}
			wantT := time.Duration(0)
			if d, err := time.ParseDuration(envTimeout); err == nil {
				wantT = d
			}
			if cfg.UpstreamTimeout != wantT {
				t.Fatalf("PULSELITE_UPSTREAM_TIMEOUT=%q gave %v, want %v", envTimeout, cfg.UpstreamTimeout, wantT)
			}
			if d, err := time.ParseDuration(cfg.UpstreamTimeout.String()); err != nil || d != cfg.UpstreamTimeout {
				t.Fatalf("timeout %v reads back as %v", cfg.UpstreamTimeout, d)
			}
			wantC, err := ParseSize(cache)
			if cache == "" {
				wantC, err = 1<<30, nil
			}
			if err != nil || cfg.CacheMaxBytes != wantC {
				t.Fatalf("PULSELITE_CACHE_MAX_BYTES=%q gave %d, want %d (%v)", cache, cfg.CacheMaxBytes, wantC, err)
			}
		}
		// The flag form of the timeout: an error or the duration.
		cfg, err = Parse([]string{"--upstream.timeout=" + timeout, "--disk.limit=1TiB", "--cache.max-bytes=1GiB"})
		d, derr := time.ParseDuration(timeout)
		switch {
		case derr != nil && err == nil:
			t.Fatalf("--upstream.timeout=%q accepted as %v", timeout, cfg.UpstreamTimeout)
		case derr == nil && d >= 0 && (err != nil || cfg.UpstreamTimeout != d):
			t.Fatalf("--upstream.timeout=%q gave %v, %v; want %v", timeout, cfg, err, d)
		case derr == nil && d < 0 && err == nil:
			t.Fatalf("negative --upstream.timeout=%q accepted", timeout)
		}
	})
}
