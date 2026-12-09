package ibclientportal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// writeTickleAuthed responds to /v1/api/tickle with an authenticated session,
// matching the shape (*Client).DialStream checks.
func writeTickleAuthed(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"session": "sess",
		"iserver": map[string]any{
			"authStatus": map[string]any{"authenticated": true},
		},
	})
}

// stsFrame is the session-established frame the gateway emits on connect,
// before it will honor subscriptions.
const stsFrame = `{"topic":"sts","args":{"authenticated":true,"connected":true}}`

func TestWSURL(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"https://localhost:5000": "wss://localhost:5000/v1/api/ws",
		"http://127.0.0.1:8080":  "ws://127.0.0.1:8080/v1/api/ws",
	}
	for host, want := range cases {
		c := &Client{host: host}
		if got := c.wsURL(); got != want {
			t.Errorf("wsURL(%q) = %q, want %q", host, got, want)
		}
	}
}

func TestMarketDataUpdateAccessors(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"topic":"smd+265598","conid":265598,"31":"420.50","84":420.49,"55":"AAPL","86":"C419.00"}`)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	u := MarketDataUpdate{Conid: 265598, Fields: fields}

	if got, ok := u.String(FieldSymbol); !ok || got != "AAPL" {
		t.Errorf("String(symbol) = %q, %v; want AAPL, true", got, ok)
	}
	// JSON-string encoded number.
	if got, ok := u.Float(FieldLastPrice); !ok || got != 420.50 {
		t.Errorf("Float(last) = %v, %v; want 420.50, true", got, ok)
	}
	// JSON-number encoded value.
	if got, ok := u.Float(FieldBidPrice); !ok || got != 420.49 {
		t.Errorf("Float(bid) = %v, %v; want 420.49, true", got, ok)
	}
	// Value with a leading marker character ('C' = previous close).
	if got, ok := u.Float(FieldAskPrice); !ok || got != 419.00 {
		t.Errorf("Float(ask) = %v, %v; want 419.00, true", got, ok)
	}
	// Missing field.
	if _, ok := u.Float("99999"); ok {
		t.Error("Float(missing) reported present")
	}
}

// TestStreamRoundTrip spins up a fake gateway that speaks the tickle + websocket
// protocol and verifies the full DialStream -> Subscribe -> Updates path,
// including the session-confirmation handshake and the smd subscribe framing.
func TestStreamRoundTrip(t *testing.T) {
	t.Parallel()

	const conid = 265598

	gotSubscribe := make(chan string, 1)

	var upgrader websocket.Upgrader
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/api/tickle", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("tickle: method = %s, want POST", r.Method)
		}
		writeTickleAuthed(w)
	})
	mux.HandleFunc("/v1/api/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		// Gateway emits a session-status frame once the stream is established.
		conn.WriteMessage(websocket.TextMessage, []byte(stsFrame))
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			msg := string(data)
			switch {
			case strings.HasPrefix(msg, "smd+"):
				gotSubscribe <- msg
				// Reply with a market-data frame.
				conn.WriteMessage(websocket.TextMessage,
					[]byte(`{"topic":"smd+265598","conid":265598,"server_id":"q0","31":"420.50","84":"420.49"}`))
			case msg == "tic":
				// keep-alive; ignore
			default:
				t.Errorf("gateway received unexpected frame: %q", msg)
			}
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := New(srv.URL)
	// The fake gateway answers the subscribe at once; the clock puts that
	// frame past the settle window. TestStreamWithholdsAfterSubscribe covers
	// the window itself.
	stream, err := client.dialStream(ctx, pastSettleClock())
	if err != nil {
		t.Fatalf("DialStream: %v", err)
	}
	defer stream.Close()

	if err := stream.SubscribeMarketData(conid, FieldLastPrice, FieldBidPrice); err != nil {
		t.Fatalf("SubscribeMarketData: %v", err)
	}
	select {
	case sub := <-gotSubscribe:
		want := `smd+265598+{"fields":["31","84"]}`
		if sub != want {
			t.Errorf("subscribe frame = %q, want %q", sub, want)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for subscribe frame")
	}

	select {
	case u := <-stream.Updates():
		if u.Conid != conid {
			t.Errorf("update conid = %d, want %d", u.Conid, conid)
		}
		if got, ok := u.Float(FieldLastPrice); !ok || got != 420.50 {
			t.Errorf("update last price = %v, %v; want 420.50, true", got, ok)
		}
		// Bookkeeping keys must be stripped from Fields.
		if _, ok := u.Fields["server_id"]; ok {
			t.Error("server_id leaked into Fields")
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for market-data update")
	}
}

// pastSettleClock returns a clock that moves an hour on every reading, so a
// frame is always read long after the subscribe that preceded it.
func pastSettleClock() func() time.Time {
	var calls atomic.Int64
	start := time.Now()
	return func() time.Time {
		return start.Add(time.Duration(calls.Add(1)) * time.Hour)
	}
}

// settleClock is a clock a test moves by hand.
type settleClock struct {
	start  time.Time
	offset atomic.Int64 // nanoseconds
}

func newSettleClock() *settleClock { return &settleClock{start: time.Now()} }

func (c *settleClock) now() time.Time { return c.start.Add(time.Duration(c.offset.Load())) }

func (c *settleClock) advance(d time.Duration) { c.offset.Add(int64(d)) }

// scriptedGateway is a fake gateway whose market-data frames the test sends by
// hand: every "smd" conid it receives is reported on subscribes, and every
// string put on frames is written to the client.
type scriptedGateway struct {
	subscribes chan int
	frames     chan string
}

func newScriptedGateway(t *testing.T) (*scriptedGateway, *httptest.Server) {
	t.Helper()
	g := &scriptedGateway{subscribes: make(chan int, 16), frames: make(chan string)}
	var upgrader websocket.Upgrader
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/api/tickle", func(w http.ResponseWriter, r *http.Request) {
		writeTickleAuthed(w)
	})
	mux.HandleFunc("/v1/api/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		conn.WriteMessage(websocket.TextMessage, []byte(stsFrame))
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			for {
				_, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				rest, ok := strings.CutPrefix(string(data), "smd+")
				if !ok {
					continue // keep-alives and unsubscribes
				}
				before, _, _ := strings.Cut(rest, "+")
				conid, err := strconv.Atoi(before)
				if err != nil {
					t.Errorf("bad conid in %q: %v", data, err)
					continue
				}
				g.subscribes <- conid
			}
		}()
		for {
			select {
			case frame := <-g.frames:
				if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
					return
				}
			case <-closed:
				return
			}
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return g, srv
}

// send writes one frame to the client.
func (g *scriptedGateway) send(t *testing.T, ctx context.Context, frame string) {
	t.Helper()
	select {
	case g.frames <- frame:
	case <-ctx.Done():
		t.Fatalf("timed out sending frame %s", frame)
	}
}

// awaitSubscribe waits for the gateway to receive a subscribe for conid.
func (g *scriptedGateway) awaitSubscribe(t *testing.T, ctx context.Context, conid int) {
	t.Helper()
	select {
	case got := <-g.subscribes:
		if got != conid {
			t.Fatalf("gateway received a subscribe for %d, want %d", got, conid)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for the subscribe for %d", conid)
	}
}

// awaitWithheld waits for the stream's dropped-frame count to reach want. The
// count is how a test knows a frame it sent has been read and dropped, since a
// dropped frame is otherwise invisible.
func awaitWithheld(t *testing.T, ctx context.Context, stream *Stream, want uint64) {
	t.Helper()
	for stream.Withheld() != want {
		select {
		case <-ctx.Done():
			t.Fatalf("Withheld() = %d, want %d", stream.Withheld(), want)
		case <-time.After(time.Millisecond):
		}
	}
}

// awaitLast reads the next update and checks its conid and last price.
func awaitLast(t *testing.T, ctx context.Context, stream *Stream, conid int, last float64) MarketDataUpdate {
	t.Helper()
	select {
	case u := <-stream.Updates():
		got, ok := u.Float(FieldLastPrice)
		if u.Conid != conid || !ok || got != last {
			t.Fatalf("update = conid %d last %v (present %v), want conid %d last %v", u.Conid, got, ok, conid, last)
		}
		return u
	case <-ctx.Done():
		t.Fatalf("timed out waiting for conid %d last %v", conid, last)
	}
	panic("unreachable")
}

// TestStreamWithholdsAfterSubscribe replays the gateway behaviour the settle
// window exists for. On 2026-11-17 a gateway answered the renewal of an index
// subscription (conid 235623097, level about 7,200) with a frame reading
// 10.10130 under that index's own topic, 163 ms after the renewal: another
// contract's price. The frame must not reach the caller, whether it follows
// the first subscribe or a renewal, and frames after the window must.
func TestStreamWithholdsAfterSubscribe(t *testing.T) {
	t.Parallel()

	const index, other = 235623097, 416904
	const wrong = `{"topic":"smd+235623097","conid":235623097,"server_id":"q10","_updated":1,"31":"10.10130","84":"10.09935"}`
	const right = `{"topic":"smd+235623097","conid":235623097,"server_id":"q10","_updated":2,"31":"7215.31"}`

	gateway, srv := newScriptedGateway(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	clock := newSettleClock()
	stream, err := New(srv.URL).dialStream(ctx, clock.now)
	if err != nil {
		t.Fatalf("dialStream: %v", err)
	}
	defer stream.Close()

	// A second contract, subscribed long before, keeps flowing throughout: the
	// window belongs to one conid.
	if err := stream.SubscribeMarketData(other, FieldLastPrice); err != nil {
		t.Fatal(err)
	}
	gateway.awaitSubscribe(t, ctx, other)
	clock.advance(time.Hour)

	if err := stream.SubscribeMarketData(index, FieldLastPrice, FieldBidPrice); err != nil {
		t.Fatal(err)
	}
	gateway.awaitSubscribe(t, ctx, index)

	// Inside the window: dropped, at its start and just before its end.
	gateway.send(t, ctx, wrong)
	awaitWithheld(t, ctx, stream, 1)
	clock.advance(subscribeSettle - time.Nanosecond)
	gateway.send(t, ctx, wrong)
	awaitWithheld(t, ctx, stream, 2)
	gateway.send(t, ctx, `{"topic":"smd+416904","conid":416904,"31":"7223.85"}`)
	awaitLast(t, ctx, stream, other, 7223.85)

	// At the window's end: delivered.
	clock.advance(time.Nanosecond)
	gateway.send(t, ctx, right)
	if u := awaitLast(t, ctx, stream, index, 7215.31); u.Unsettled {
		t.Error("a frame after the window is marked Unsettled")
	}

	// A renewal opens the window again.
	clock.advance(9 * time.Minute)
	stream.resubscribeAll()
	for range 2 {
		select {
		case <-gateway.subscribes:
		case <-ctx.Done():
			t.Fatal("timed out waiting for the renewal's subscribes")
		}
	}
	gateway.send(t, ctx, wrong)
	awaitWithheld(t, ctx, stream, 3)
	clock.advance(subscribeSettle)
	gateway.send(t, ctx, right)
	awaitLast(t, ctx, stream, index, 7215.31)

	if got := stream.Withheld(); got != 3 {
		t.Errorf("Withheld() = %d, want 3", got)
	}
}

// TestStreamResubscribesAfterAccountSwitch replays what a gateway shared with
// a second program does. On 2026-12-08 at 20:08:10.303Z that program selected
// an account (POST /iserver/account). The last market-data frame on this
// library's socket had arrived 211 ms earlier, and none followed until the
// next renewal minutes later, though the socket stayed open. The gateway
// announces each selection with an "act" frame, and the selections come in
// pairs: select, read, restore. The stream must answer a pair with one round
// of subscribes, sent only after the wait, and must still withhold the first
// frames the gateway sends in reply.
func TestStreamResubscribesAfterAccountSwitch(t *testing.T) {
	t.Parallel()

	const act = `{"topic":"act","args":{"selectedAccount":"U0000001","accounts":["U0000001","U0000002"]}}`
	const wait = 200 * time.Millisecond

	gateway, srv := newScriptedGateway(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	clock := newSettleClock()
	stream, err := New(srv.URL).dialStreamSettle(ctx, clock.now, wait)
	if err != nil {
		t.Fatalf("dialStreamSettle: %v", err)
	}
	defer stream.Close()

	conids := []int{111, 222}
	for _, conid := range conids {
		if err := stream.SubscribeMarketData(conid, FieldLastPrice); err != nil {
			t.Fatal(err)
		}
	}
	drainSubscribes(t, ctx, gateway.subscribes, conids)
	clock.advance(time.Hour)
	gateway.send(t, ctx, `{"topic":"smd+111","conid":111,"31":"1.5"}`)
	awaitLast(t, ctx, stream, 111, 1.5)

	sent := time.Now()
	gateway.send(t, ctx, act)
	gateway.send(t, ctx, act)
	drainSubscribes(t, ctx, gateway.subscribes, conids)
	if elapsed := time.Since(sent); elapsed < wait {
		t.Errorf("re-subscribed %v after the first notice, want no sooner than %v", elapsed, wait)
	}
	if got := stream.AccountSwitches(); got != 2 {
		t.Errorf("AccountSwitches() = %d, want 2", got)
	}

	// One round for the pair, not one per notice.
	select {
	case conid := <-gateway.subscribes:
		t.Errorf("a second round of subscribes followed the pair (conid %d)", conid)
	case <-time.After(3 * wait):
	}

	// The re-subscribe opened the settle window like any other subscribe.
	gateway.send(t, ctx, `{"topic":"smd+111","conid":111,"31":"7223.85"}`)
	awaitWithheld(t, ctx, stream, 1)
	clock.advance(subscribeSettle)
	gateway.send(t, ctx, `{"topic":"smd+111","conid":111,"31":"1.6"}`)
	awaitLast(t, ctx, stream, 111, 1.6)
}

// TestStreamUnsubscribeEndsTheWindow checks that a conid the caller
// unsubscribed is not tracked forever: its window is forgotten with it.
func TestStreamUnsubscribeEndsTheWindow(t *testing.T) {
	t.Parallel()

	gateway, srv := newScriptedGateway(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stream, err := New(srv.URL).dialStream(ctx, newSettleClock().now)
	if err != nil {
		t.Fatalf("dialStream: %v", err)
	}
	defer stream.Close()

	if err := stream.SubscribeMarketData(111, FieldLastPrice); err != nil {
		t.Fatal(err)
	}
	gateway.awaitSubscribe(t, ctx, 111)
	if err := stream.UnsubscribeMarketData(111); err != nil {
		t.Fatal(err)
	}
	stream.subsMu.Lock()
	n := len(stream.subscribedAt)
	stream.subsMu.Unlock()
	if n != 0 {
		t.Errorf("%d settle windows tracked after the only conid was unsubscribed, want 0", n)
	}
}

// TestStreamDeliverUnsettled checks the diagnostic opt-out: frames inside the
// window are delivered, marked, and not counted as withheld.
func TestStreamDeliverUnsettled(t *testing.T) {
	t.Parallel()

	gateway, srv := newScriptedGateway(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	clock := newSettleClock()
	stream, err := New(srv.URL).dialStream(ctx, clock.now)
	if err != nil {
		t.Fatalf("dialStream: %v", err)
	}
	defer stream.Close()
	stream.DeliverUnsettled()

	if err := stream.SubscribeMarketData(111, FieldLastPrice); err != nil {
		t.Fatal(err)
	}
	gateway.awaitSubscribe(t, ctx, 111)

	gateway.send(t, ctx, `{"topic":"smd+111","conid":111,"31":"1.5"}`)
	if u := awaitLast(t, ctx, stream, 111, 1.5); !u.Unsettled {
		t.Error("a frame inside the window is not marked Unsettled")
	}
	clock.advance(subscribeSettle)
	gateway.send(t, ctx, `{"topic":"smd+111","conid":111,"31":"2.5"}`)
	if u := awaitLast(t, ctx, stream, 111, 2.5); u.Unsettled {
		t.Error("a frame after the window is marked Unsettled")
	}
	if got := stream.Withheld(); got != 0 {
		t.Errorf("Withheld() = %d on a DeliverUnsettled stream, want 0", got)
	}
}

// TestStreamReconnect verifies that when the gateway drops the connection, the
// Stream reconnects, replays the active subscription, and keeps delivering on
// the same Updates channel without the caller re-subscribing.
func TestStreamReconnect(t *testing.T) {
	t.Parallel()

	const conid = 8314

	var conns atomic.Int32
	subscribed := make(chan int32, 4) // connection index that received a subscribe

	var upgrader websocket.Upgrader
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/api/tickle", func(w http.ResponseWriter, r *http.Request) {
		writeTickleAuthed(w)
	})
	mux.HandleFunc("/v1/api/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		n := conns.Add(1)
		conn.WriteMessage(websocket.TextMessage, []byte(stsFrame))
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			msg := string(data)
			switch {
			case strings.HasPrefix(msg, "smd+"):
				subscribed <- n
				if n == 1 {
					// First connection: drop immediately after the first
					// subscribe to force a reconnect.
					return
				}
				// Later connections: deliver a market-data frame.
				conn.WriteMessage(websocket.TextMessage,
					[]byte(`{"topic":"smd+8314","conid":8314,"31":"12.34"}`))
			case msg == "tic":
				// keep-alive; ignore
			}
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := New(srv.URL)
	stream, err := client.dialStream(ctx, pastSettleClock())
	if err != nil {
		t.Fatalf("DialStream: %v", err)
	}
	defer stream.Close()

	// Subscribe once; the caller never subscribes again after the drop.
	if err := stream.SubscribeMarketData(conid, FieldLastPrice); err != nil {
		t.Fatalf("SubscribeMarketData: %v", err)
	}

	// First subscribe lands on connection 1, which then drops.
	select {
	case n := <-subscribed:
		if n != 1 {
			t.Fatalf("first subscribe arrived on connection %d, want 1", n)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for first subscribe")
	}

	// The Stream must reconnect and replay the subscription itself.
	select {
	case n := <-subscribed:
		if n < 2 {
			t.Fatalf("replayed subscribe arrived on connection %d, want >= 2", n)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for replayed subscribe after reconnect")
	}

	// And the update delivered on the reconnected socket reaches the caller on
	// the same Updates channel.
	select {
	case u := <-stream.Updates():
		if u.Conid != conid {
			t.Errorf("update conid = %d, want %d", u.Conid, conid)
		}
		if got, ok := u.Float(FieldLastPrice); !ok || got != 12.34 {
			t.Errorf("update last price = %v, %v; want 12.34, true", got, ok)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for post-reconnect update")
	}

	if got := conns.Load(); got < 2 {
		t.Errorf("gateway saw %d connections, want >= 2 (reconnect)", got)
	}
}

// TestStreamRenewResubscribes verifies that a renewal re-sends every active
// subscription on the live connection, without a reconnect, so subscriptions
// outlive the gateway's 10-minute expiry. It drives the mechanism the renewal
// timer invokes on each tick directly, rather than waiting on the wall-clock
// interval.
func TestStreamRenewResubscribes(t *testing.T) {
	t.Parallel()

	subscribes := make(chan int, 8) // conids the gateway received smd requests for

	var upgrader websocket.Upgrader
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/api/tickle", func(w http.ResponseWriter, r *http.Request) {
		writeTickleAuthed(w)
	})
	mux.HandleFunc("/v1/api/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		conn.WriteMessage(websocket.TextMessage, []byte(stsFrame))
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			msg := string(data)
			if !strings.HasPrefix(msg, "smd+") {
				continue // ignore keep-alives
			}
			// Parse the conid out of "smd+<conid>+{...}".
			rest := strings.TrimPrefix(msg, "smd+")
			before, _, ok := strings.Cut(rest, "+")
			if !ok {
				t.Errorf("malformed smd frame: %q", msg)
				continue
			}
			conid, err := strconv.Atoi(before)
			if err != nil {
				t.Errorf("bad conid in %q: %v", msg, err)
				continue
			}
			subscribes <- conid
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := New(srv.URL)
	stream, err := client.DialStream(ctx)
	if err != nil {
		t.Fatalf("DialStream: %v", err)
	}
	defer stream.Close()

	want := []int{111, 222}
	for _, conid := range want {
		if err := stream.SubscribeMarketData(conid, FieldLastPrice); err != nil {
			t.Fatalf("SubscribeMarketData(%d): %v", conid, err)
		}
	}

	// Collect the initial subscribes so the renewal round is unambiguous.
	drainSubscribes(t, ctx, subscribes, want)

	// A renewal re-sends every active subscription on the same connection.
	stream.resubscribeAll()
	drainSubscribes(t, ctx, subscribes, want)
}

// drainSubscribes reads len(want) conids from ch and asserts they are exactly
// the set want (order-independent, since subscriptions are stored in a map).
func drainSubscribes(t *testing.T, ctx context.Context, ch <-chan int, want []int) {
	t.Helper()
	got := make(map[int]bool)
	for range want {
		select {
		case conid := <-ch:
			got[conid] = true
		case <-ctx.Done():
			t.Fatalf("timed out waiting for subscribes; got %v, want %v", got, want)
		}
	}
	for _, conid := range want {
		if !got[conid] {
			t.Errorf("missing subscribe for conid %d; got %v", conid, got)
		}
	}
}
