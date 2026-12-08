// ws.go ports WebSocketClient (server/src/Hub/WebSocket.js) over
// github.com/coder/websocket (dependency decision in contract 0.8):
// connect/disconnect, the post-close reconnect window (now + 5s +
// rand(0..15s)), and the 30s ping heartbeat that terminates the socket when
// the previous ping never got its pong. A close the Hub announced as
// plan_suspended swaps that window for the long suspendedBackoff ladder.
package hub

import (
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"odac/internal/logx"
)

const (
	heartbeatEvery = 30 * time.Second
	dialTimeout    = 30 * time.Second
	writeTimeout   = 30 * time.Second
)

// Disconnect reasons the Hub announces in a {"type":"disconnect"} text frame
// right before it closes the socket with 1008.
const (
	reasonPlanSuspended    = "plan_suspended"
	reasonTokenInvalid     = "token_invalid"
	reasonSignatureInvalid = "signature_invalid"
)

// suspendedBackoff is the reconnect ladder while the Hub keeps answering
// plan_suspended: consecutive suspensions climb one step each and stay on
// the last. A suspended server lives up to 30 days on the Hub, so these
// sleeps keep thousands of them near zero load while still coming back on
// their own once the plan covers them again. The 1h cap bounds how long a
// user who just paid waits for the server to return.
var suspendedBackoff = []time.Duration{15 * time.Minute, time.Hour}

// suspendedJitter spreads the agents a single billing run suspended
// together, so they do not return to the Hub in one burst.
const suspendedJitter = 0.1

// closeEvent tells onDisconnect why a socket ended: the Hub's announced
// reason (empty unless it applies to this close), the token the socket
// authenticated with, and how long until the next attempt.
type closeEvent struct {
	reason  string
	token   string
	retryIn time.Duration
}

type wsClient struct {
	log *logx.Logger
	now func() time.Time

	onConnect    func()
	onMessage    func(raw []byte)
	onDisconnect func(ev closeEvent)

	// dial is the test seam; the default dials the real endpoint with the
	// Authorization header and TLS verification (Node: rejectUnauthorized).
	dial      func(url, token string) (*websocket.Conn, error)
	pingEvery time.Duration

	mu            sync.Mutex
	conn          *websocket.Conn
	dialing       bool
	isAlive       bool
	nextReconnect time.Time
	closeOnce     *sync.Once
	token         string // token the current or dialing socket uses

	// closeReason is the reason the Hub announced on the live socket;
	// closeTrusted marks one that came in a signed frame.
	closeReason  string
	closeTrusted bool
	// suspendedStreak counts consecutive plan_suspended closes; any other
	// close of an established socket resets it.
	suspendedStreak int
}

func newWSClient() *wsClient {
	c := &wsClient{
		log:       logx.New("Hub", "WebSocket"),
		now:       time.Now,
		pingEvery: heartbeatEvery,
	}
	c.dial = func(url, token string) (*websocket.Conn, error) {
		ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}},
		})
		return conn, err
	}
	return c
}

// connected mirrors the readyState===OPEN getter.
func (c *wsClient) connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn != nil
}

// shouldReconnect mirrors Date.now() >= nextReconnectTime.
func (c *wsClient) shouldReconnect() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.now().Before(c.nextReconnect)
}

// connect dials asynchronously (Node's `new WebSocket` returns a CONNECTING
// socket immediately; the 1s check tick must never block on a dial). A
// second connect while one is in flight logs like Node's existing-socket
// guard. A failed dial follows Node's error→close path: reconnect window
// scheduled, onDisconnect fired.
func (c *wsClient) connect(url, token string) {
	c.mu.Lock()
	if c.conn != nil || c.dialing {
		c.mu.Unlock()
		c.log.Log("WebSocket already connected")
		return
	}
	c.dialing = true
	c.token = token
	c.mu.Unlock()

	c.log.Log("Connecting to WebSocket: %s", url)
	go func() {
		conn, err := c.dial(url, token)
		c.mu.Lock()
		c.dialing = false
		if err != nil {
			// A failed dial keeps the suspended streak: the next answer the
			// Hub gives decides whether the ladder climbs or resets.
			retryIn := c.scheduleReconnectLocked()
			c.mu.Unlock()
			c.log.Log("WebSocket error: %s", err.Error())
			if c.onDisconnect != nil {
				c.onDisconnect(closeEvent{token: token, retryIn: retryIn})
			}
			return
		}
		// Terminal output can exceed the 32KiB default; the main socket
		// only carries JSON but command payloads (env blobs) can be large.
		conn.SetReadLimit(16 * 1024 * 1024)
		c.conn = conn
		c.isAlive = true
		c.closeReason, c.closeTrusted = "", false
		once := &sync.Once{}
		c.closeOnce = once
		c.mu.Unlock()

		c.log.Log("WebSocket connected")
		go c.readLoop(conn, once)
		go c.heartbeat(conn, once)
		if c.onConnect != nil {
			c.onConnect()
		}
	}()
}

// disconnect ports disconnect(): a manual close still runs the close path
// (reconnect window + onDisconnect), exactly like Node where the 'close'
// event fires after socket.close(). Hub.stop() clears the active flag so
// check() never uses the window.
func (c *wsClient) disconnect() {
	c.mu.Lock()
	conn, once := c.conn, c.closeOnce
	c.mu.Unlock()
	if conn == nil {
		return
	}
	c.log.Log("Disconnecting WebSocket")
	conn.Close(websocket.StatusNormalClosure, "")
	// The read loop notices and runs handleClose; nothing else to do here.
	_ = once
}

// send writes one text frame; false when not connected (Node returns false
// and the message is dropped).
func (c *wsClient) send(payload []byte) bool {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, payload); err != nil {
		// Node dropped silently; keep the drop but not the silence — a
		// systematic write failure is otherwise invisible in the logs.
		c.log.Log("WebSocket write failed (%s bytes): %s", fmt.Sprint(len(payload)), err.Error())
		return false
	}
	return true
}

func (c *wsClient) readLoop(conn *websocket.Conn, once *sync.Once) {
	for {
		_, data, err := conn.Read(context.Background())
		if err != nil {
			c.handleClose(conn, once, err)
			return
		}
		if c.onMessage != nil {
			c.onMessage(data)
		}
	}
}

// heartbeat ports #startHeartbeat: every 30s, a still-pending ping means the
// peer is gone — terminate (CloseNow) so the read loop runs the close path.
func (c *wsClient) heartbeat(conn *websocket.Conn, once *sync.Once) {
	t := time.NewTicker(c.pingEvery)
	defer t.Stop()
	for range t.C {
		c.mu.Lock()
		gone := c.conn != conn
		alive := c.isAlive
		c.mu.Unlock()
		if gone {
			return
		}
		if !alive {
			c.log.Log("WebSocket connection dead (no pong), terminating...")
			conn.CloseNow()
			return
		}
		c.mu.Lock()
		c.isAlive = false
		c.mu.Unlock()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), c.pingEvery)
			defer cancel()
			if conn.Ping(ctx) == nil {
				c.mu.Lock()
				if c.conn == conn {
					c.isAlive = true
				}
				c.mu.Unlock()
			}
		}()
	}
}

// noteCloseReason records the reason a disconnect frame announced. The Hub
// sends it as a text frame and then closes with 1008, and the read loop
// handles the frame before it reads the close, so handleClose always sees
// it. An unsigned reason only counts when that 1008 close follows.
func (c *wsClient) noteCloseReason(reason string, trusted bool) {
	c.mu.Lock()
	c.closeReason, c.closeTrusted = reason, trusted
	c.mu.Unlock()
}

// forgetUnsignedReason drops an unsigned reason once another frame follows
// it, so a later 1008 (a bad signature, say) never acts on it.
func (c *wsClient) forgetUnsignedReason() {
	c.mu.Lock()
	if !c.closeTrusted {
		c.closeReason = ""
	}
	c.mu.Unlock()
}

// resetBackoff clears any pending reconnect window and the suspended
// streak: fresh credentials from `odac link` connect on the next tick.
func (c *wsClient) resetBackoff() {
	c.mu.Lock()
	c.nextReconnect = time.Time{}
	c.suspendedStreak = 0
	c.mu.Unlock()
}

func (c *wsClient) handleClose(conn *websocket.Conn, once *sync.Once, cause error) {
	once.Do(func() {
		conn.CloseNow()
		status := websocket.CloseStatus(cause)
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		ev := closeEvent{token: c.token}
		if c.closeTrusted || status == websocket.StatusPolicyViolation {
			ev.reason = c.closeReason
		}
		c.closeReason, c.closeTrusted = "", false
		if ev.reason == reasonPlanSuspended {
			ev.retryIn = c.scheduleSuspendedLocked()
		} else {
			c.suspendedStreak = 0
			ev.retryIn = c.scheduleReconnectLocked()
		}
		c.mu.Unlock()
		// The cause distinguishes "peer sent close 1008: bad signature" from
		// a local read failure — without it a server-side rejection and a
		// dropped TCP conn log identically and are undebuggable.
		if cause != nil {
			if status != -1 {
				c.log.Log("WebSocket disconnected (close %s: %s)", fmt.Sprint(int(status)), cause.Error())
			} else {
				c.log.Log("WebSocket disconnected (%s)", cause.Error())
			}
		} else {
			c.log.Log("WebSocket disconnected")
		}
		if c.onDisconnect != nil {
			c.onDisconnect(ev)
		}
	})
}

func (c *wsClient) scheduleReconnectLocked() time.Duration {
	delay := 5*time.Second + time.Duration(rand.Int63n(15000))*time.Millisecond
	c.nextReconnect = c.now().Add(delay)
	return delay
}

// scheduleSuspendedLocked arms the next step of suspendedBackoff (plus up
// to suspendedJitter of it) and climbs the streak.
func (c *wsClient) scheduleSuspendedLocked() time.Duration {
	step := c.suspendedStreak
	if step >= len(suspendedBackoff) {
		step = len(suspendedBackoff) - 1
	}
	base := suspendedBackoff[step]
	delay := base + time.Duration(rand.Int63n(int64(float64(base)*suspendedJitter)+1))
	c.suspendedStreak++
	c.nextReconnect = c.now().Add(delay)
	return delay
}
