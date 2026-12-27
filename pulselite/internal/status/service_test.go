package status

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/pulsechainlite/pulselite/internal/chain"
	"github.com/pulsechainlite/pulselite/internal/exec"
	"github.com/pulsechainlite/pulselite/internal/follow"
	"github.com/pulsechainlite/pulselite/internal/metrics"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// fakeBeacon serves the two Beacon API endpoints the service polls.
type fakeBeacon struct {
	mu       sync.Mutex
	down     bool
	slot     uint64
	distance uint64
	syncing  bool
	peers    string
}

func (f *fakeBeacon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	switch r.URL.Path {
	case "/eth/v1/node/syncing":
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"head_slot": big.NewInt(int64(f.slot)).String(), "sync_distance": big.NewInt(int64(f.distance)).String(),
			"is_syncing": f.syncing, "is_optimistic": false,
		}})
	case "/eth/v1/node/peer_count":
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"connected": f.peers}})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeBeacon) set(fn func(*fakeBeacon)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

type fakeCache struct{}

func (fakeCache) LogicalBytes() uint64 { return 1 << 20 }
func (fakeCache) Cap() uint64          { return 1 << 30 }

// service returns a Service over a generated chain with the given number of
// blocks, all bodies stored except those in headerOnly.
func service(t *testing.T, blocks int, headerOnly map[int]bool, corrupt bool) (*Service, *testutil.Chain, *fakeBeacon) {
	t.Helper()
	tc := testutil.NewChain(blocks)
	ch, err := chain.Open("", tc.Config, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	ch.AddHeader(tc.Genesis.Header())
	for i, b := range tc.Blocks {
		if headerOnly[i+1] {
			ch.AddHeader(b.Header())
			continue
		}
		ch.AddBlock(b)
	}
	if _, err := ch.SetHead(tc.Blocks[len(tc.Blocks)-1].Hash()); err != nil {
		t.Fatal(err)
	}
	src := verified.NewSource(memorydb.New(), &testutil.Backend{C: tc, Corrupt: corrupt}, ch)
	fb := &fakeBeacon{slot: 100, peers: "12"}
	srv := httptest.NewServer(fb)
	t.Cleanup(srv.Close)
	return &Service{
		Version: "v-test", Mode: "p2p", ChainID: 369, Chain: ch, Exec: exec.New(tc.Config, src, ch, 40),
		Beacon: follow.NewBeaconClient(srv.URL), Cache: fakeCache{}, start: time.Now(),
	}, tc, fb
}

func TestSnapshotReportsChainAndPeers(t *testing.T) {
	svc, tc, _ := service(t, 14, map[int]bool{13: true}, false)
	svc.NetworkHead = func() uint64 { return 10 } // behind the local head: the local head wins
	svc.Peers = func() (int, int) { return 7, 3 }
	svc.GasPrice = func(context.Context) (*big.Int, error) { return big.NewInt(2_500_000_000), nil }
	svc.DiskTotalLimit = 1 << 40
	svc.Chain.SetFinalized(tc.Blocks[9].Hash())

	snap := svc.Snapshot(context.Background())
	head := tc.Blocks[13]
	if snap.Head == nil || snap.Head.Number != 14 || snap.Head.Hash != head.Hash().Hex() || snap.Head.Txs != len(head.Transactions()) {
		t.Fatalf("head = %+v", snap.Head)
	}
	if snap.NetworkHead != 14 || snap.Finalized != 10 || snap.Version != "v-test" || !snap.Validation || snap.ChainID != 369 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if len(snap.Recent) != recentCount || snap.Recent[0].Number != 14 || snap.Recent[recentCount-1].Number != 3 {
		t.Fatalf("recent = %d blocks from %d", len(snap.Recent), snap.Recent[0].Number)
	}
	if snap.Recent[1].Txs != -1 {
		t.Fatalf("header-only block txs = %d, want -1", snap.Recent[1].Txs)
	}
	if snap.Gas.GasPriceGwei != 2.5 || snap.Gas.BaseFeeGwei != gwei(head.BaseFee()) {
		t.Fatalf("gas = %+v", snap.Gas)
	}
	if snap.P2P == nil || snap.P2P.Eth != 7 || snap.P2P.Snap != 3 {
		t.Fatalf("p2p = %+v", snap.P2P)
	}
	if snap.Cache.Bytes != 1<<20 || snap.Cache.Cap != 1<<30 || snap.Disk.Limit != 1<<40 {
		t.Fatalf("cache %+v, disk %+v", snap.Cache, snap.Disk)
	}
	if snap.Window.Headers != 15 || snap.Window.LogsFrom != 0 || snap.Window.StateFrom != 0 {
		t.Fatalf("window = %+v", snap.Window)
	}

	// A failing gas price lookup leaves the price at zero.
	svc.GasPrice = func(context.Context) (*big.Int, error) { return nil, errors.New("no head") }
	if snap := svc.Snapshot(context.Background()); snap.Gas.GasPriceGwei != 0 {
		t.Fatalf("gas price = %v, want 0", snap.Gas.GasPriceGwei)
	}
}

func TestSnapshotShortChain(t *testing.T) {
	svc, _, _ := service(t, 2, nil, false)
	svc.NetworkHead = func() uint64 { return 50 }
	snap := svc.Snapshot(context.Background())
	// Genesis is included and the walk stops there.
	if len(snap.Recent) != 3 || snap.Recent[2].Number != 0 || snap.NetworkHead != 50 || snap.P2P != nil {
		t.Fatalf("recent %d, network head %d, p2p %v", len(snap.Recent), snap.NetworkHead, snap.P2P)
	}
}

func TestPollBeacon(t *testing.T) {
	svc, _, fb := service(t, 1, nil, false)
	ctx := context.Background()
	svc.pollBeacon(ctx)
	snap := svc.Snapshot(ctx)
	c := snap.Consensus
	if !c.Reachable || c.HeadSlot != 100 || c.Peers != 12 || c.DownSec != 0 || c.StalledSec != 0 || c.Error != "" {
		t.Fatalf("consensus = %+v", c)
	}

	// While syncing, the time since the head slot last moved is reported.
	fb.set(func(f *fakeBeacon) { f.syncing, f.distance = true, 40 })
	svc.mu.Lock()
	svc.lastSlotAt = time.Now().Add(-time.Minute)
	svc.mu.Unlock()
	svc.pollBeacon(ctx)
	if c := svc.Snapshot(ctx).Consensus; !c.IsSyncing || c.SyncDistance != 40 || c.StalledSec < 59 || c.StalledSec > 61 {
		t.Fatalf("stalled consensus = %+v", c)
	}
	fb.set(func(f *fakeBeacon) { f.slot = 101 })
	svc.pollBeacon(ctx)
	if c := svc.Snapshot(ctx).Consensus; c.StalledSec != 0 || c.HeadSlot != 101 {
		t.Fatalf("progressing consensus = %+v", c)
	}

	fb.set(func(f *fakeBeacon) { f.down = true })
	svc.pollBeacon(ctx)
	svc.mu.Lock()
	since := svc.downSince
	svc.downSince = since.Add(-10 * time.Second)
	svc.mu.Unlock()
	svc.pollBeacon(ctx) // still down: the first failure time is kept
	c = svc.Snapshot(ctx).Consensus
	if c.Reachable || c.Error != "invalid character 'b' looking for beginning of value" || c.DownSec != 10 {
		t.Fatalf("down consensus = %+v", c)
	}
	fb.set(func(f *fakeBeacon) { f.down = false })
	svc.pollBeacon(ctx)
	if c := svc.Snapshot(ctx).Consensus; !c.Reachable || c.DownSec != 0 {
		t.Fatalf("recovered consensus = %+v", c)
	}

	// Without a beacon client nothing is polled.
	idle := &Service{}
	idle.pollBeacon(ctx)
	if idle.beacon != nil || idle.beaconErr != nil {
		t.Fatal("polled without a beacon client")
	}
}

func TestRunProbe(t *testing.T) {
	svc, tc, _ := service(t, 2, nil, false)
	head := tc.Blocks[1].Header()
	svc.probing.Store(true)
	svc.runProbe(context.Background(), head)
	p := svc.Snapshot(context.Background()).Probe
	if !p.OK || p.Block != 2 || p.Error != "" || p.At == 0 || p.LastOK != p.At || svc.probing.Load() {
		t.Fatalf("probe = %+v, probing %v", p, svc.probing.Load())
	}

	bad, tc2, _ := service(t, 2, nil, true)
	bad.probe.LastOK = 12345
	bad.runProbe(context.Background(), tc2.Blocks[1].Header())
	p = bad.Snapshot(context.Background()).Probe
	if p.OK || p.Block != 2 || p.LastOK != 12345 || !strings.Contains(p.Error, "rejected") {
		t.Fatalf("failed probe = %+v", p)
	}
}

func TestRunProbesNewHead(t *testing.T) {
	svc, _, _ := service(t, 2, nil, false)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		svc.Run(ctx)
		close(done)
	}()
	deadline := time.Now().Add(20 * time.Second)
	for {
		svc.mu.Lock()
		p := svc.probe
		svc.mu.Unlock()
		if p.OK && p.Block == 2 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("head not probed: %+v", p)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
	if snap := svc.Snapshot(context.Background()); !snap.Consensus.Reachable {
		t.Fatalf("consensus not polled: %+v", snap.Consensus)
	}
}

func TestEvaluateDetails(t *testing.T) {
	svc := &Service{}
	now := time.Now()
	cases := []struct {
		name    string
		mutate  func(*Snapshot)
		check   string
		detail  string
		summary string
	}{
		{"ready", func(*Snapshot) {}, "state", "read at #999 verified in 120 ms",
			"Ready: serving verified state and accepting transactions."},
		{"consensus synced", func(s *Snapshot) { s.Consensus.HeadSlot = 77; s.Consensus.Peers = 9 }, "consensus", "head slot 77, 9 peers",
			"Ready: serving verified state and accepting transactions."},
		{"head behind", func(s *Snapshot) { s.NetworkHead = 1002 }, "head", "block #1000, 5s old, 2 behind network",
			"Ready: serving verified state and accepting transactions."},
		{"head lagging", func(s *Snapshot) { s.NetworkHead = 1010 }, "head", "catching up: block #1000, 5s old, 10 behind network",
			"Syncing: catching up with the chain head."},
		{"head stalled", func(s *Snapshot) { s.Head.AgeSec = 600 }, "head", "no new blocks: block #1000, 10m0s old",
			"Not working: no new blocks from the consensus client."},
		{"consensus down", func(s *Snapshot) {
			s.Consensus.Reachable = false
			s.Consensus.DownSec = 600
			s.Consensus.Error = "refused"
		},
			"consensus", "not reachable for 10m0s: refused", "Not working: consensus client not running, unreachable or stalled."},
		{"consensus stalled", func(s *Snapshot) {
			s.Consensus.IsSyncing, s.Consensus.SyncDistance, s.Consensus.StalledSec, s.Consensus.HeadSlot = true, 500, 600, 42
		}, "consensus", "sync stalled at slot 42 for 10m0s (500 slots behind)", "Not working: consensus client not running, unreachable or stalled."},
		{"consensus syncing", func(s *Snapshot) { s.Consensus.IsSyncing, s.Consensus.SyncDistance, s.Consensus.HeadSlot = true, 5, 42 },
			"consensus", "syncing: 5 slots behind (head slot 42)", "Syncing: catching up with the chain head."},
		{"consensus starting", func(s *Snapshot) { justStarted(s); s.Consensus.Reachable = false }, "consensus",
			"consensus client starting (fresh checkpoint sync)", "Starting: waiting for the consensus client."},
		{"no head", func(s *Snapshot) { justStarted(s); s.Head = nil }, "head", "waiting for the first block from the consensus client",
			"Starting: waiting for the consensus client."},
		{"peers connecting", func(s *Snapshot) { justStarted(s); s.P2P.Snap = 0 }, "peers", "connecting: 10 peers, 0 serving state (snap)",
			"Almost ready: connecting to PulseChain peers."},
		{"no snap peers", func(s *Snapshot) { s.P2P.Snap = 0 }, "peers", "10 peers, 0 serving state (snap)",
			"Not working: no PulseChain peers serving state."},
		{"first read", func(s *Snapshot) { justStarted(s); s.Probe = Probe{} }, "state", "first state read in progress",
			"Almost ready: waiting for a verified state read."},
		{"read failed", func(s *Snapshot) { s.Probe.OK = false; s.Probe.Error = "timeout"; s.Probe.LastOK = now.Unix() - 30 }, "state",
			"retrying: read at #999 failed: timeout", "Almost ready: waiting for a verified state read."},
		{"reads failing", func(s *Snapshot) { s.Probe.OK = false; s.Probe.Error = "timeout"; s.Probe.LastOK = now.Unix() - 600 }, "state",
			"retrying: read at #999 failed: timeout", "Not working: verified state reads failing."},
		{"old read", func(s *Snapshot) { s.Probe.Block = 900 }, "state", "waiting for a read at the new head (last verified at #900)",
			"Almost ready: waiting for a verified state read."},
		{"two failures", func(s *Snapshot) { s.P2P.Snap = 0; s.Head.AgeSec = 600 }, "peers", "10 peers, 0 serving state (snap)",
			"Not working: no new blocks from the consensus client, no PulseChain peers serving state."},
	}
	for _, c := range cases {
		s := readySnapshot(now)
		c.mutate(s)
		svc.evaluate(s, now)
		if s.Summary != c.summary {
			t.Errorf("%s: summary %q, want %q", c.name, s.Summary, c.summary)
		}
		found := false
		for _, ch := range s.Checks {
			if ch.ID == c.check {
				found = true
				if ch.Detail != c.detail || ch.OK != (ch.State == CheckOK) {
					t.Errorf("%s: %s detail %q (ok=%v state=%s), want %q", c.name, ch.ID, ch.Detail, ch.OK, ch.State, c.detail)
				}
			}
		}
		if !found {
			t.Errorf("%s: no %s check", c.name, c.check)
		}
	}
}

func TestServeReadyAndStatus(t *testing.T) {
	svc, _, _ := service(t, 1, nil, false)
	rpc := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("rpc")) })
	h := svc.Wrap(rpc)
	get := func(method, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec
	}

	rec := get(http.MethodGet, "/ready")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Content-Type") != "application/json" ||
		rec.Header().Get("Access-Control-Allow-Origin") != "*" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("/ready: %d %v", rec.Code, rec.Header())
	}
	var ready struct {
		Ready   bool    `json:"ready"`
		State   string  `json:"state"`
		Summary string  `json:"summary"`
		Checks  []Check `json:"checks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ready); err != nil {
		t.Fatal(err)
	}
	if ready.Ready || ready.State != "starting" || ready.Summary != "Starting: waiting for the consensus client." || len(ready.Checks) != 3 {
		t.Fatalf("/ready body = %+v", ready)
	}
	if svc.Ready(context.Background()) {
		t.Fatal("Ready before the consensus client answered")
	}

	// Once the consensus client answers and a read succeeds, those checks
	// pass. The generated blocks are old: the head check is pending right after
	// the start, and fails once the startup grace is over.
	svc.pollBeacon(context.Background())
	svc.runProbe(context.Background(), svc.Chain.Latest())
	started := svc.start
	for head, start := range map[string]time.Time{CheckPending: started, CheckFail: started.Add(-startupGrace)} {
		svc.start = start
		for _, ch := range svc.Snapshot(context.Background()).Checks {
			if want := map[string]string{"consensus": CheckOK, "state": CheckOK, "head": head}[ch.ID]; ch.State != want {
				t.Fatalf("check %s = %s (%s), want %s", ch.ID, ch.State, ch.Detail, want)
			}
		}
	}
	svc.start = started

	rec = get(http.MethodGet, "/api/status")
	var snap Snapshot
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &snap) != nil || snap.Head == nil || snap.Head.Number != 1 {
		t.Fatalf("/api/status: %d %s", rec.Code, rec.Body.String())
	}
	if rec := get(http.MethodHead, "/dashboard"); rec.Header().Get("Content-Type") != "text/html; charset=utf-8" ||
		rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("/dashboard headers = %v", rec.Header())
	}
	if rec := get(http.MethodGet, "/dashboard"); !strings.Contains(rec.Body.String(), "<title>StakeScreener Lite RPC</title>") {
		t.Fatal("/dashboard did not serve the page")
	}
	if rec := get(http.MethodGet, "/other"); rec.Body.String() != "rpc" {
		t.Fatalf("GET /other = %q, want the RPC handler", rec.Body.String())
	}

	before := metrics.RPCRequests.Value()
	if rec := get(http.MethodPost, "/ready"); rec.Body.String() != "rpc" {
		t.Fatalf("POST /ready = %q, want the RPC handler", rec.Body.String())
	}
	if got := metrics.RPCRequests.Value(); got != before+1 {
		t.Fatalf("rpc requests %d, want %d", got, before+1)
	}
	if get(http.MethodGet, "/").Body.String() != "rpc" || metrics.RPCRequests.Value() != before+1 {
		t.Fatal("GET requests were counted as RPC calls")
	}
}

// A consensus client that cannot run on this CPU is reported at once, and only
// while it is unreachable.
func TestUnsupportedCPU(t *testing.T) {
	svc, _, _ := service(t, 1, nil, false)
	bad := true
	svc.UnsupportedCPU = func() bool { return bad }
	if s := svc.Snapshot(context.Background()); s.State != "degraded" || !strings.Contains(s.Summary, "processor") || s.Checks[0].State != CheckFail {
		t.Fatalf("state %s, summary %q, checks %+v", s.State, s.Summary, s.Checks)
	}
	bad = false
	if s := svc.Snapshot(context.Background()); s.State != "starting" {
		t.Fatalf("state %s without the problem, want starting", s.State)
	}
	bad = true
	svc.pollBeacon(context.Background())
	if s := svc.Snapshot(context.Background()); s.Checks[0].State != CheckOK {
		t.Fatalf("consensus check %+v although the client answers", s.Checks[0])
	}
}

// A wrong clock is named as the cause while the consensus client is not synced.
func TestWrongClock(t *testing.T) {
	svc, _, _ := service(t, 1, nil, false)
	off := -time.Hour
	svc.ClockOffset = func() time.Duration { return off }
	if s := svc.Snapshot(context.Background()); s.State != "degraded" || !strings.Contains(s.Summary, "clock is 1h0m0s behind") || s.Checks[0].State != CheckFail {
		t.Fatalf("state %s, summary %q, checks %+v", s.State, s.Summary, s.Checks)
	}
	off = 90 * time.Second
	if s := svc.Snapshot(context.Background()); !strings.Contains(s.Summary, "clock is 1m30s ahead") {
		t.Fatalf("summary %q", s.Summary)
	}
	off = 0
	if s := svc.Snapshot(context.Background()); s.State != "starting" {
		t.Fatalf("state %s with the right time, want starting", s.State)
	}
	off = -time.Hour
	svc.pollBeacon(context.Background())
	if s := svc.Snapshot(context.Background()); s.Checks[0].State != CheckOK {
		t.Fatalf("consensus check %+v although the client is synced", s.Checks[0])
	}
}

func TestGwei(t *testing.T) {
	if gwei(nil) != 0 || gwei(big.NewInt(1_500_000_000)) != 1.5 {
		t.Fatalf("gwei = %v, %v", gwei(nil), gwei(big.NewInt(1_500_000_000)))
	}
}
