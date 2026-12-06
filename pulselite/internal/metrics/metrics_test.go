package metrics

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestValues(t *testing.T) {
	c := NewCounter("test_values_total", "help")
	before := c.Value()
	c.Inc()
	c.Add(4)
	if c.Value() != before+5 {
		t.Fatalf("counter = %d, want %d", c.Value(), before+5)
	}
	if again := NewCounter("test_values_total", "other help"); again != c {
		t.Fatal("same name and labels gave another counter")
	}
	if other := NewCounter("test_values_total", "help", "k", "v"); other == c {
		t.Fatal("labelled counter shares the unlabelled one")
	}
	g := NewGauge("test_values_gauge", "help")
	g.Set(-2.5)
	if g.Value() != -2.5 {
		t.Fatalf("gauge = %v", g.Value())
	}
	s := NewSummary("test_values_seconds", "help")
	sum0, n0 := s.Values()
	s.Observe(1.5)
	s.ObserveSince(time.Now().Add(-time.Second))
	sum, n := s.Values()
	if n != n0+2 || sum-sum0 < 2.5 || sum-sum0 > 3 {
		t.Fatalf("summary = %v / %d", sum, n)
	}
}

func TestOddLabelsPanic(t *testing.T) {
	defer func() {
		if r := recover(); r != "metrics: odd label list" {
			t.Fatalf("recovered %v", r)
		}
	}()
	NewCounter("test_odd_total", "help", "k")
}

func TestWriteExposition(t *testing.T) {
	ok, fail := NewCounter("test_write_total", "Requests", "result", "ok"), NewCounter("test_write_total", "Requests", "result", "fail")
	ok.Add(3)
	fail.Inc()
	NewGauge("test_write_gauge", "A gauge").Set(0.25)
	s := NewSummary("test_write_seconds", "Latency", "kind", "a\"b")
	s.Observe(2)
	s.Observe(0.5)
	sum, n := s.Values()
	var buf bytes.Buffer
	Write(&buf)
	out := buf.String()
	want := strings.Join([]string{
		"# HELP test_write_gauge A gauge",
		"# TYPE test_write_gauge gauge",
		"test_write_gauge 0.25",
		"# HELP test_write_seconds Latency",
		"# TYPE test_write_seconds summary",
		fmt.Sprintf(`test_write_seconds_sum{kind="a\"b"} %g`, sum),
		fmt.Sprintf(`test_write_seconds_count{kind="a\"b"} %d`, n),
		"# HELP test_write_total Requests",
		"# TYPE test_write_total counter",
		fmt.Sprintf(`test_write_total{result="fail"} %d`, fail.Value()),
		fmt.Sprintf(`test_write_total{result="ok"} %d`, ok.Value()),
	}, "\n") + "\n"
	if !strings.Contains(out, want) {
		t.Fatalf("exposition missing the test metrics in order:\n%s", out)
	}
	if strings.Count(out, "# HELP pulselite_disk_bytes ") != 1 {
		t.Fatal("HELP repeated for a labelled metric")
	}
}

func TestHandler(t *testing.T) {
	PayloadStatus("TEST").Inc()
	Upstream("test-endpoint", "ok").Inc()
	P2PKind("test", "ok").Inc()
	P2PLatency("test").Observe(1)
	P2PRequests("test").Inc()
	_, latency := P2PLatency("test").Values()
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; version=0.0.4" {
		t.Fatalf("content type %q", ct)
	}
	body := rec.Body.String()
	for _, line := range []string{
		fmt.Sprintf(`pulselite_newpayload_total{status="TEST"} %d`, PayloadStatus("TEST").Value()),
		fmt.Sprintf(`pulselite_upstream_requests_total{endpoint="test-endpoint",result="ok"} %d`, Upstream("test-endpoint", "ok").Value()),
		fmt.Sprintf(`pulselite_p2p_requests_by_kind_total{kind="test",result="ok"} %d`, P2PKind("test", "ok").Value()),
		fmt.Sprintf(`pulselite_p2p_request_seconds_count{kind="test"} %d`, latency),
		fmt.Sprintf(`pulselite_p2p_requests_total{result="test"} %d`, P2PRequests("test").Value()),
	} {
		if !strings.Contains(body, line+"\n") {
			t.Errorf("missing %s", line)
		}
	}
}
