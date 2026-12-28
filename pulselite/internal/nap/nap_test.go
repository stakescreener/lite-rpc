package nap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestMain runs the test binary as the supervised node when asked to.
func TestMain(m *testing.M) {
	if os.Getenv("NAP_TEST_NODE") != "" {
		os.Exit(fakeNode())
	}
	os.Exit(m.Run())
}

// fakeNode answers POSTs with its process ID and sleeps after 700 ms.
func fakeNode() int {
	_, woken := Child()
	tr := NewTracker()
	if woken {
		up := make(chan struct{})
		time.AfterFunc(300*time.Millisecond, func() { close(up) })
		tr.Hold, tr.HoldMax = up, 5*time.Second
	}
	srv := &http.Server{Handler: tr.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/exit" {
			os.Exit(3)
		}
		b, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, `{"pid":%d,"woken":%t,"body":%q}`, os.Getpid(), woken, b)
	}))}
	status := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"node":true}`) })}
	for i, s := range []*http.Server{srv, status} {
		ln, err := Listener(i)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 4
		}
		go s.Serve(ln)
	}
	idle := make(chan bool, 1)
	go func() { idle <- tr.WaitIdle(context.Background(), 700*time.Millisecond) }()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM)
	select {
	case <-idle:
		srv.Shutdown(context.Background())
		return ExitAsleep
	case <-sigs:
		return 7
	}
}

func freeAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

type answer struct {
	PID   int
	Woken bool
	Body  string
}

func startSupervisor(t *testing.T) (rpc, status string, sigs chan os.Signal, exit chan int) {
	rpc, status = freeAddr(t), freeAddr(t)
	sigs, exit = make(chan os.Signal, 1), make(chan int, 1)
	s := &Supervisor{
		RPCAddr: rpc, MetricsAddr: status,
		Static: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "static") }),
		Command: func() *exec.Cmd {
			c := exec.Command(os.Args[0])
			c.Env = append(os.Environ(), "NAP_TEST_NODE=1")
			c.Stderr = os.Stderr
			return c
		},
	}
	go func() {
		code, err := s.Run(sigs)
		if err != nil {
			t.Error(err)
		}
		exit <- code
	}()
	for _, addr := range []string{rpc, status} {
		for i := 0; ; i++ {
			c, err := net.Dial("tcp", addr)
			if err == nil {
				c.Close()
				break
			}
			if i > 200 {
				t.Fatal(err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return
}

func post(t *testing.T, addr, body string) (string, error) {
	c := http.Client{Timeout: 10 * time.Second}
	res, err := c.Post("http://"+addr+"/", "application/json", strings.NewReader(body))
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return string(b), err
}

func use(t *testing.T, addr, body string) answer {
	t.Helper()
	s, err := post(t, addr, body)
	if err != nil {
		t.Fatal(err)
	}
	var a answer
	if json.Unmarshal([]byte(s), &a) != nil || a.PID == 0 || a.Body != body {
		t.Fatalf("answer %q", s)
	}
	return a
}

func get(t *testing.T, url, accept string) (int, string) {
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Accept", accept)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func waitAsleep(t *testing.T, status string) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if _, b := get(t, "http://"+status+"/health", ""); strings.Contains(b, `"asleep":true`) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("not asleep")
}

const block = `{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`
const chainID = `{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`

func TestSleepAndWake(t *testing.T) {
	rpc, status, sigs, exit := startSupervisor(t)
	a := use(t, rpc, block)
	if a.Woken {
		t.Fatal("first start counted as a wake-up")
	}
	waitAsleep(t, status)
	if err := syscall.Kill(a.PID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("node process still there: %v", err)
	}
	// None of these wakes it.
	if s, err := post(t, rpc, chainID); s != "static" || err != nil {
		t.Fatal(s, err)
	}
	if code, b := get(t, "http://"+rpc+"/ready", ""); code != 503 || !strings.Contains(b, "asleep") {
		t.Fatal(code, b)
	}
	if code, b := get(t, "http://"+rpc+"/", "text/html"); code != 200 || !strings.Contains(b, "The node is asleep") {
		t.Fatal(code, b)
	}
	if code, b := get(t, "http://"+rpc+"/", "*/*"); code != 200 || b != "static" {
		t.Fatal(code, b)
	}
	time.Sleep(200 * time.Millisecond)
	waitAsleep(t, status)

	// Many requests at once start one node, and all are answered by it.
	var wg sync.WaitGroup
	pids := make(chan int, 40)
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := fmt.Sprintf(`{"id":%d,"method":"eth_call"}`, i)
			s, err := post(t, rpc, body)
			var a answer
			if err != nil || json.Unmarshal([]byte(s), &a) != nil || !a.Woken || a.Body != body {
				t.Errorf("answer %q %v", s, err)
			}
			pids <- a.PID
		}()
	}
	wg.Wait()
	first := <-pids
	for range 39 {
		if p := <-pids; p != first {
			t.Fatal("more than one node process")
		}
	}
	if _, b := get(t, "http://"+status+"/health", ""); b != `{"node":true}` {
		t.Fatal(b)
	}
	sigs <- syscall.SIGTERM
	if code := <-exit; code != 7 {
		t.Fatalf("exit code %d, want the node's", code)
	}
}

// Requests that arrive just while the node goes to sleep must not get lost.
func TestNoRequestLostAroundSleep(t *testing.T) {
	rpc, status, sigs, exit := startSupervisor(t)
	for i := range 12 {
		use(t, rpc, block)
		time.Sleep(time.Duration(670+i*8) * time.Millisecond)
	}
	use(t, rpc, block)
	waitAsleep(t, status)
	sigs <- syscall.SIGTERM
	if code := <-exit; code != 0 {
		t.Fatalf("exit code %d while asleep", code)
	}
}

func TestWakeButtonAndCrash(t *testing.T) {
	rpc, status, _, exit := startSupervisor(t)
	waitAsleep(t, status)
	req, _ := http.NewRequest("POST", "http://"+rpc+"/wake", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 403 {
		t.Fatal(res, err)
	}
	waitAsleep(t, status)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 204 {
		t.Fatal(res, err)
	}
	// A node that fails ends the supervisor with the same code, so Docker
	// restarts the container as before.
	http.Get("http://" + rpc + "/exit")
	select {
	case code := <-exit:
		if code != 3 {
			t.Fatal(code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still running")
	}
}

func TestStatic(t *testing.T) {
	for body, want := range map[string]bool{
		chainID: true, block: false, "[" + chainID + "," + chainID + "]": true,
		"[" + chainID + "," + block + "]": false, "[]": false, "": false, "x": false, "{}": false, " \n" + chainID: true,
	} {
		if static([]byte(body)) != want {
			t.Errorf("static(%q) != %v", body, want)
		}
	}
	// A large request is a use, and still arrives whole.
	big := `{"method":"eth_chainId","params":["` + strings.Repeat("a", 3*maxPeek) + `"]}`
	r, _ := http.NewRequest("POST", "/", strings.NewReader(big))
	if !Use(r) {
		t.Error("large request not counted")
	}
	if b, _ := io.ReadAll(r.Body); string(b) != big {
		t.Error("body changed")
	}
}
