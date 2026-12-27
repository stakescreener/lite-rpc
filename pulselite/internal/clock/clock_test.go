package clock

import (
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

// server answers NTP requests with the current time plus shift.
func server(t *testing.T, shift time.Duration, change func([]byte)) string {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	go func() {
		buf := make([]byte, 100)
		for {
			_, from, err := c.ReadFrom(buf)
			if err != nil {
				return
			}
			res := make([]byte, 48)
			res[0], res[1] = 4<<3|4, 2
			copy(res[24:32], buf[40:48])
			now := time.Now().Add(shift)
			binary.BigEndian.PutUint32(res[40:], uint32(now.Unix()+ntpEpoch))
			binary.BigEndian.PutUint32(res[44:], uint32(uint64(now.Nanosecond())<<32/1e9))
			if change != nil {
				change(res)
			}
			c.WriteTo(res, from)
		}
	}()
	return c.LocalAddr().String()
}

func TestQuery(t *testing.T) {
	for _, shift := range []time.Duration{0, time.Hour, -time.Hour, 90 * time.Second} {
		got, err := Query(context.Background(), server(t, shift, nil))
		if err != nil {
			t.Fatal(err)
		}
		// Real time ahead of the clock means the clock is behind.
		if d := got + shift; d < -time.Second || d > time.Second {
			t.Fatalf("shift %s measured as %s", shift, got)
		}
	}
	for name, change := range map[string]func([]byte){
		"origin":  func(b []byte) { b[24]++ },
		"stratum": func(b []byte) { b[1] = 0 },
		"mode":    func(b []byte) { b[0] = 4<<3 | 3 },
		"no time": func(b []byte) { copy(b[40:44], make([]byte, 4)) },
	} {
		if _, err := Query(context.Background(), server(t, time.Hour, change)); err == nil {
			t.Fatalf("answer with wrong %s accepted", name)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Query(ctx, server(t, 0, nil)); err == nil {
		t.Fatal("cancelled query succeeded")
	}
}
