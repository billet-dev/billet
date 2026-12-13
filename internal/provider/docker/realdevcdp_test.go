package docker

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// THE SMALLEST CDP CLIENT, as the Firecracker backend's real tests drive a session's browser with
// (realbrowser_linux_test.go there), for the dev backend's real lock-down test.

// realPage is a page in a session's browser, over its CDP.
type realPage struct {
	conn    net.Conn
	cdp     *cdpClient
	session string
}

// openPage opens url in the browser conn's CDP reaches and waits for it to load.
func openPage(t *testing.T, conn net.Conn, url string) *realPage {
	t.Helper()

	if err := conn.SetDeadline(time.Now().Add(3 * time.Minute)); err != nil {
		t.Fatal(err)
	}

	pg := &realPage{conn: conn, cdp: dialCDP(t, conn)}

	var target struct {
		TargetID string `json:"targetId"`
	}

	pg.cdp.call(t, "", "Target.createTarget", map[string]any{"url": url}, &target)

	var attached struct {
		SessionID string `json:"sessionId"`
	}

	pg.cdp.call(t, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true},
		&attached)
	pg.session = attached.SessionID

	for deadline := time.Now().Add(time.Minute); ; time.Sleep(250 * time.Millisecond) {
		if pg.eval(t, "document.readyState === 'complete' && location.href.startsWith('http') ? location.href : ''") != "" {
			return pg
		}

		if time.Now().After(deadline) {
			t.Fatalf("%s did not load within a minute", url)
		}
	}
}

// eval evaluates expression in the page and answers its string value.
func (pg *realPage) eval(t *testing.T, expression string) string {
	t.Helper()

	var evaluated struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}

	pg.cdp.call(t, pg.session, "Runtime.evaluate", map[string]any{"expression": expression, "returnByValue": true},
		&evaluated)

	return evaluated.Result.Value
}

// fetch fetches url from the page, its answer opaque, and says what became of it: reached,
// refused (the fetch failed before its bound) or timeout (eight seconds passed), and how
// long it took by the page's clock.
func (pg *realPage) fetch(t *testing.T, url string) (string, time.Duration) {
	t.Helper()

	var evaluated struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}

	pg.cdp.call(t, pg.session, "Runtime.evaluate", map[string]any{"expression": fmt.Sprintf(`(async () => {
  const began = performance.now();
  let outcome = "reached";
  try {
    await fetch(%s, {mode: "no-cors", cache: "no-store", signal: AbortSignal.timeout(8000)});
  } catch (e) {
    outcome = e.name === "TimeoutError" ? "timeout" : "refused";
  }
  return outcome + " " + Math.round(performance.now() - began);
})()`, strconv.Quote(url)), "returnByValue": true, "awaitPromise": true}, &evaluated)

	outcome, ms, ok := strings.Cut(evaluated.Result.Value, " ")

	took, err := strconv.Atoi(ms)
	if !ok || err != nil {
		t.Fatalf("the fetch of %s answered %q", url, evaluated.Result.Value)
	}

	return outcome, time.Duration(took) * time.Millisecond
}

// cdpClient is the smallest CDP client over one WebSocket: text frames, masked as a
// client's are, one call at a time, events skipped.
type cdpClient struct {
	conn net.Conn
	r    *bufio.Reader
	next int
}

// dialCDP upgrades conn to the engine's browser endpoint.
func dialCDP(t *testing.T, conn net.Conn) *cdpClient {
	t.Helper()

	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}

	request := "GET /devtools/browser HTTP/1.1\r\nHost: 127.0.0.1\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + base64.StdEncoding.EncodeToString(key) + "\r\nSec-WebSocket-Version: 13\r\n\r\n"

	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write the handshake: %v", err)
	}

	r := bufio.NewReader(conn)

	status, err := r.ReadString('\n')
	if err != nil || !strings.HasPrefix(status, "HTTP/1.1 101") {
		t.Fatalf("the handshake answered %q, %v", status, err)
	}

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read the handshake's headers: %v", err)
		}

		if line == "\r\n" {
			break
		}
	}

	return &cdpClient{conn: conn, r: r}
}

// call sends one CDP method and decodes its result into out, skipping events.
func (c *cdpClient) call(t *testing.T, session, method string, params, out any) {
	t.Helper()

	c.next++

	msg := map[string]any{"id": c.next, "method": method}
	if params != nil {
		msg["params"] = params
	}

	if session != "" {
		msg["sessionId"] = session
	}

	body, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}

	if err := c.writeFrame(body); err != nil {
		t.Fatalf("send %s: %v", method, err)
	}

	for {
		frame, err := c.readFrame()
		if err != nil {
			t.Fatalf("read the answer to %s: %v", method, err)
		}

		var reply struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}

		if err := json.Unmarshal(frame, &reply); err != nil {
			t.Fatalf("an answer that is not JSON: %v", err)
		}

		if reply.ID != c.next {
			continue
		}

		if reply.Error != nil {
			t.Fatalf("%s answered an error: %s", method, reply.Error.Message)
		}

		if out != nil {
			if err := json.Unmarshal(reply.Result, out); err != nil {
				t.Fatalf("decode the answer to %s: %v", method, err)
			}
		}

		return
	}
}

// writeFrame writes one masked text frame.
func (c *cdpClient) writeFrame(payload []byte) error {
	header := []byte{0x81}

	switch n := len(payload); {
	case n < 126:
		header = append(header, 0x80|byte(n))
	case n <= 0xffff:
		header = append(header, 0x80|126, byte(n>>8), byte(n))
	default:
		header = binary.BigEndian.AppendUint64(append(header, 0x80|127), uint64(n))
	}

	mask := make([]byte, 4)
	if _, err := rand.Read(mask); err != nil {
		return err
	}

	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}

	_, err := c.conn.Write(append(append(header, mask...), masked...))

	return err
}

// readFrame reads one whole message, joining its continuation frames.
func (c *cdpClient) readFrame() ([]byte, error) {
	var message []byte

	for {
		head := make([]byte, 2)
		if _, err := io.ReadFull(c.r, head); err != nil {
			return nil, err
		}

		n := uint64(head[1] & 0x7f)

		switch n {
		case 126:
			ext := make([]byte, 2)
			if _, err := io.ReadFull(c.r, ext); err != nil {
				return nil, err
			}

			n = uint64(binary.BigEndian.Uint16(ext))
		case 127:
			ext := make([]byte, 8)
			if _, err := io.ReadFull(c.r, ext); err != nil {
				return nil, err
			}

			n = binary.BigEndian.Uint64(ext)
		}

		if n > 64<<20 {
			return nil, fmt.Errorf("a frame of %d bytes", n)
		}

		payload := make([]byte, n)
		if _, err := io.ReadFull(c.r, payload); err != nil {
			return nil, err
		}

		message = append(message, payload...)

		if head[0]&0x80 != 0 {
			return message, nil
		}
	}
}
