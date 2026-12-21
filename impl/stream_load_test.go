package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"tanktactics/internal/securestore"
)

// An unbuffered net.Pipe makes backpressure deterministic: a Write cannot
// finish until the peer reads. Use net/http's actual chunking and deadlines.
type blockedConn struct {
	net.Conn
	writing chan struct{}
}

func (c *blockedConn) Write(b []byte) (int, error) {
	select {
	case c.writing <- struct{}{}:
	default:
	}
	return c.Conn.Write(b)
}

type pipeListener struct {
	net.Listener
	first net.Conn
}

func (l *pipeListener) Accept() (net.Conn, error) {
	if l.first == nil {
		return l.Listener.Accept()
	}
	c := l.first
	l.first = nil
	return c, nil
}

func slowStream(t *testing.T, x *arena, cookie *http.Cookie) (*replica, <-chan struct{}) {
	t.Helper()
	client, peer := net.Pipe()
	writing := make(chan struct{}, 1)
	srv := httptest.NewUnstartedServer(x.app.handler())
	srv.Listener = &pipeListener{srv.Listener, &blockedConn{peer, writing}}
	srv.Start()
	t.Cleanup(srv.Close)
	t.Cleanup(func() { client.Close() })
	if err := client.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest("GET", srv.URL+"/api/events?code="+matchA, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if err := req.Write(client); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(client), req)
	if err != nil {
		t.Fatal(err)
	}
	r := &replica{stream: eventReader{bufio.NewReader(res.Body), res.Body}}
	if err := json.Unmarshal([]byte(r.stream.read(t, "snapshot")), &r.view); err != nil {
		t.Fatal(err)
	}
	// Discard the write notification for the initial snapshot.
	<-writing
	return r, writing
}

func waitForBlockedWrite(t *testing.T, writing <-chan struct{}) {
	t.Helper()
	select {
	case <-writing:
	case <-time.After(3 * time.Second):
		t.Fatal("stream never attempted its next network write")
	}
}

func TestConcurrentSlowReader(t *testing.T) {
	x := newArena(t, 32, matchA)
	for _, p := range x.app.db.Matches[matchA].Players {
		p.AP = "1"
	}
	slow, writing := slowStream(t, x, nil)
	fast := observe(t, x, matchA, x.cookies[0])
	move := func(ctx context.Context, i int) error {
		return x.order(ctx, i, Order{Code: matchA, ID: "move", Kind: "move", X: i % 8, Y: 2*(i/8) + 1}, true)
	}
	if err := move(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	waitForBlockedWrite(t, writing)
	// The peer reads nothing until every other commit AND fast delivery finish.
	burst(t, 31, func(ctx context.Context, i int) error { return move(ctx, i+1) })
	m := x.pause(t, matchA)
	fast.converge(t, m.view(m.HostID, x.app.now()))
	x.app.mu.Lock()
	queued := 0
	for ch := range x.app.streams {
		queued += len(ch)
	}
	x.app.mu.Unlock()
	if queued != 1 || len(m.PublicEvents) != 33 {
		t.Fatalf("expected exactly one pending wakeup for 32 unseen commits, got %d", queued)
	}
	slow.converge(t, m.view("", x.app.now()))
}

func TestConcurrentRevokeDuringDelivery(t *testing.T) {
	x := newArena(t, 3, matchA)
	m := x.app.db.Matches[matchA]
	m.Players[0].AP = "3"
	m.Players[1].AP = "1"
	slow, writing := slowStream(t, x, x.cookies[0])
	if err := x.order(t.Context(), 1, Order{Code: matchA, Kind: "move", ID: "public", X: 1, Y: 1}, true); err != nil {
		t.Fatal(err)
	}
	waitForBlockedWrite(t, writing)
	// Queue a private update behind the in-flight public frame, then revoke.
	if err := x.order(t.Context(), 0, Order{Code: matchA, Kind: "upgrade", ID: "secret"}, true); err != nil {
		t.Fatal(err)
	}
	if err := x.post(t.Context(), 0, "auth/logout-all", struct{}{}, 200, nil); err != nil {
		t.Fatal(err)
	}
	if err := x.post(t.Context(), 0, "action", Order{Code: matchA, Kind: "resign", ID: "late"}, 401, nil); err != nil {
		t.Fatal(err)
	}
	if frame := slow.stream.read(t, "update"); !strings.Contains(frame, "changedPlayers") || strings.Contains(frame, "appendPrivate") {
		t.Fatal("expected only the public frame already in flight")
	}
	if frame := slow.stream.read(t, "snapshot"); strings.Contains(frame, `"you"`) || !strings.Contains(frame, `"privateEvents":[]`) || strings.Contains(frame, "upgraded") {
		t.Fatal("private data queued before revocation escaped after revocation")
	}
}

func (x *arena) waitStreams(t testing.TB, want int) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	check := time.NewTicker(5 * time.Millisecond)
	defer check.Stop()
	for {
		x.app.mu.Lock()
		count := len(x.app.streams)
		x.app.mu.Unlock()
		if count == want {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("got %d active streams, expected %d", count, want)
		case <-check.C:
		}
	}
}

func TestConcurrentReconnectUnderLoad(t *testing.T) {
	x := newArena(t, 32, matchA)
	for _, p := range x.app.db.Matches[matchA].Players {
		p.AP = "1"
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	clients := make([]replica, 32)
	for i := range clients {
		clients[i] = *observe(t, x, matchA, x.cookies[i])
	}
	burst(t, 64, func(worker context.Context, i int) error {
		if i >= 32 {
			i -= 32
			return x.order(worker, i, Order{Code: matchA, ID: "rush", Kind: "move", X: i % 8, Y: 2*(i/8) + 1}, true)
		}
		for range 3 {
			clients[i].stream.body.Close()
			s, err := openStream(ctx, x.server, matchA, x.cookies[i])
			if err != nil {
				return err
			}
			clients[i] = replica{stream: s}
			frame, err := s.frame("snapshot")
			if err != nil {
				return err
			}
			v := &clients[i].view
			if err := json.Unmarshal([]byte(frame), v); err != nil {
				return err
			}
			// The snapshot must be atomic even if a move commits during registration.
			if v.You == nil || v.You.ID != v.Players[i].ID || v.You.PublicTank != v.Players[i] || v.You.AP != fmt.Sprint(1-len(v.PrivateEvents)) {
				return fmt.Errorf("torn reconnect snapshot for %d", i)
			}
			moved := 0
			for _, p := range v.Players {
				moved += p.Y % 2
			}
			if moved != len(v.PublicEvents) {
				return fmt.Errorf("snapshot roster/history mismatch for %d", i)
			}
		}
		return nil
	})
	final := x.pause(t, matchA)
	for i, r := range clients {
		r.converge(t, final.view(final.Players[i].ID, x.app.now()))
		r.stream.body.Close()
	}
	x.waitStreams(t, 0)
}

func heapSample() (int, int64) {
	runtime.GC()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	return runtime.NumGoroutine(), int64(mem.HeapAlloc)
}

func TestConcurrentSpectatorChurn(t *testing.T) {
	if testing.Short() {
		t.Skip("large connection churn workload")
	}
	const watchers, waves = 200, 5
	x := newArena(t, 2, matchA)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var initialG, finalG int
	var initialHeap, finalHeap int64
	for wave := range waves {
		clients := make([]eventReader, watchers)
		burst(t, watchers, func(_ context.Context, i int) error {
			s, err := openStream(ctx, x.server, matchA, nil)
			if err != nil {
				return err
			}
			clients[i] = s
			frame, err := s.frame("snapshot")
			if err != nil {
				return err
			}
			if strings.Contains(frame, `"you"`) || !strings.Contains(frame, `"privateEvents":[]`) {
				return fmt.Errorf("spectator %d received private state", i)
			}
			return nil
		})
		x.waitStreams(t, watchers)
		kind, status := "pause", "paused"
		if wave%2 == 1 {
			kind, status = "resume", "active"
		}
		if err := x.manage(ctx, 0, matchA, kind); err != nil {
			t.Fatal(err)
		}
		burst(t, watchers, func(_ context.Context, i int) error {
			defer clients[i].body.Close()
			frame, err := clients[i].frame("update")
			if err != nil {
				return err
			}
			if !strings.Contains(frame, `"status":"`+status+`"`) || strings.Contains(frame, "appendPrivate") {
				return fmt.Errorf("wrong spectator update for %d", i)
			}
			return nil
		})
		x.waitStreams(t, 0)
		x.server.Client().CloseIdleConnections()
		finalG, finalHeap = heapSample()
		if wave == 0 {
			initialG, initialHeap = finalG, finalHeap
		}
		t.Logf("wave %d: %d delivered, 0 subscribers retained, %d goroutines, %d KiB live heap", wave+1, watchers, finalG, finalHeap/1024)
	}
	// Allow runtime/transport caches and transient cleanup. These are coarse
	// leak alarms, not a claim that a finite workload can prove zero leaks.
	if finalG-initialG > 32 || finalHeap-initialHeap > 16<<20 {
		t.Fatalf("growth after warmup: %+d goroutines, %+d bytes", finalG-initialG, finalHeap-initialHeap)
	}
}

// Benchmark a complete round: 14 concurrent moves, encrypted disk commits,
// and all 14 clients reading their public and private updates to convergence.
func BenchmarkLiveRound(b *testing.B) {
	const n = 14
	x := newArena(b, n, matchA)
	dir := b.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		b.Fatal(err)
	}
	wrapper, err := securestore.NewLocalKeyWrapper(filepath.Join(dir, "master.key"))
	if err != nil {
		b.Fatal(err)
	}
	store, err := openSQLite(dir, wrapper)
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Load(b.Context()); err != nil {
		b.Fatal(err)
	}
	for _, p := range x.app.db.Matches[matchA].Players {
		p.AP = "1000000000"
	}
	if err := store.Save(b.Context(), emptyDatabase(), x.app.db); err != nil {
		b.Fatal(err)
	}
	x.app.store = store
	ctx, cancel := context.WithCancel(b.Context())
	defer cancel()
	streams := make([]eventReader, n)
	for i := range n {
		s, err := openStream(ctx, x.server, matchA, x.cookies[i])
		if err != nil {
			b.Fatal(err)
		}
		streams[i] = s
		if _, err := s.frame("snapshot"); err != nil {
			b.Fatal(err)
		}
	}
	var round int
	var sizes [n]int
	b.ReportAllocs()
	for b.Loop() {
		round++
		burst(b, n, func(ctx context.Context, i int) error {
			return x.order(ctx, i, Order{Code: matchA, ID: fmt.Sprint(round), Kind: "move", X: i % 8, Y: 2*(i/8) + round%2}, true)
		})
		var reads sync.WaitGroup
		for i, s := range streams {
			reads.Go(func() {
				public, private := 0, 0
				for public < n {
					data, err := s.frame("update")
					if err != nil {
						b.Error(err)
						return
					}
					var patch struct{ AppendPublic, AppendPrivate []Event }
					if err := json.Unmarshal([]byte(data), &patch); err != nil {
						b.Error(err)
						return
					}
					public += len(patch.AppendPublic)
					private += len(patch.AppendPrivate)
					sizes[i] += len(data)
				}
				if public != n || private != 1 {
					b.Errorf("player %d: public=%d private=%d", i, public, private)
				}
			})
		}
		reads.Wait()
	}
	bytes := 0
	for _, size := range sizes {
		bytes += size
	}
	b.ReportMetric(float64(n*round)/b.Elapsed().Seconds(), "moves/s")
	b.ReportMetric(float64(bytes)/float64(n*round), "JSON-B/player-round")
}
