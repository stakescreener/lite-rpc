// Package clock compares the computer's clock with a public time server. A
// wrong clock keeps the consensus client from starting and peers from
// answering, and nothing else in the node can tell why.
package clock

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/log"
)

const (
	// Server is the pool go-pulse's own clock check uses as well.
	Server = "pool.ntp.org:123"
	// Limit is the offset from which the clock counts as wrong.
	Limit = 30 * time.Second

	okInterval  = time.Hour
	badInterval = 70 * time.Second
	ntpEpoch    = 2208988800 // seconds from 1900 to 1970
)

// Monitor keeps the last measured offset.
type Monitor struct {
	offset atomic.Int64 // nanoseconds, local minus real time; 0 = right or unknown
}

// Offset returns how far the clock is ahead (positive) or behind (negative), or
// 0 when it is right or has not been measured.
func (m *Monitor) Offset() time.Duration { return time.Duration(m.offset.Load()) }

// Run measures the offset until ctx ends: hourly, more often while it is wrong
// or the time server does not answer.
func (m *Monitor) Run(ctx context.Context) {
	for {
		wait := badInterval
		off, err := Query(ctx, Server)
		switch {
		case err != nil:
			log.Debug("Clock check failed", "err", err)
		case off > -Limit && off < Limit:
			m.offset.Store(0)
			wait = okInterval
		default:
			if m.offset.Swap(int64(off)) == 0 {
				log.Warn("The computer's clock is wrong; the node cannot follow the chain until it is corrected", "offset", off.Round(time.Second))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Query asks an NTP server once and returns local minus real time.
func Query(ctx context.Context, server string) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := new(net.Dialer).DialContext(ctx, "udp", server)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	req := make([]byte, 48)
	req[0] = 4<<3 | 3 // version 4, client
	rand.Read(req[40:48])
	sent := time.Now()
	if _, err := conn.Write(req); err != nil {
		return 0, err
	}
	res := make([]byte, 48)
	n, err := conn.Read(res)
	if err != nil {
		return 0, err
	}
	rtt := time.Since(sent)
	sec := binary.BigEndian.Uint32(res[40:44])
	// The server repeats the request's (random) transmit time as origin time.
	if n < 48 || res[0]&7 != 4 || res[1] == 0 || res[1] > 15 || sec == 0 || string(res[24:32]) != string(req[40:48]) {
		return 0, errors.New("invalid answer from the time server")
	}
	unix := int64(sec) - ntpEpoch
	if sec < 1<<31 {
		unix += 1 << 32 // NTP era 1, from 2036
	}
	frac := int64(uint64(binary.BigEndian.Uint32(res[44:48])) * 1e9 >> 32)
	// Round removes the monotonic reading, so that wall clocks are compared.
	return sent.Round(0).Add(rtt / 2).Sub(time.Unix(unix, frac)), nil
}
