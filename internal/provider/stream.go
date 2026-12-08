package provider

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"strings"
	"time"
)

// sseReader iterates "data:" payloads of a server-sent-events body. It also
// surfaces bare JSON lines (some backends return a plain error object with a
// 200 status) and enforces an idle watchdog: when no line arrives within
// StreamIdleTimeout the stream is cancelled and Err reports ErrStreamStalled.
type sseReader struct {
	sc      *bufio.Scanner
	cancel  context.CancelFunc
	timer   *time.Timer
	stalled chan struct{}
	event   string
}

// newSSEReader wraps body; cancel must abort the underlying request.
func newSSEReader(body io.Reader, cancel context.CancelFunc) *sseReader {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	r := &sseReader{sc: sc, cancel: cancel, stalled: make(chan struct{})}
	r.timer = time.AfterFunc(StreamIdleTimeout, func() {
		close(r.stalled)
		cancel()
	})
	return r
}

// next returns the next data payload, or ok=false at end of stream. The SSE
// "event:" name preceding the payload (if any) is available via eventName.
func (r *sseReader) next() (data string, ok bool) {
	for r.sc.Scan() {
		r.timer.Reset(StreamIdleTimeout)
		line := strings.TrimRight(r.sc.Text(), "\r")
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, ":"):
			continue // comment / keep-alive
		case strings.HasPrefix(line, "event:"):
			r.event = strings.TrimSpace(line[len("event:"):])
			continue
		case strings.HasPrefix(line, "data:"):
			return strings.TrimSpace(line[len("data:"):]), true
		case strings.HasPrefix(strings.TrimSpace(line), "{"):
			return strings.TrimSpace(line), true
		}
	}
	return "", false
}

// eventName returns the most recent SSE event name.
func (r *sseReader) eventName() string { return r.event }

// close stops the watchdog.
func (r *sseReader) close() { r.timer.Stop() }

// Err reports the scanner error, translating watchdog aborts to
// ErrStreamStalled.
func (r *sseReader) Err() error {
	select {
	case <-r.stalled:
		return ErrStreamStalled
	default:
	}
	return r.sc.Err()
}

// thinkSplitter separates inline <think>…</think> chain-of-thought (emitted
// in the content channel by many local models served without a reasoning
// parser) from the visible answer. It is streaming-safe: partial tags split
// across deltas are buffered until they can be classified.
type thinkSplitter struct {
	inThink bool
	pending string
	// seenContent stops tag detection once real answer text has appeared, so a
	// literal "<think>" later in an answer is not swallowed.
	seenContent bool
}

const (
	thinkOpen  = "<think>"
	thinkClose = "</think>"
)

// feed consumes one delta and returns the (visible, reasoning) text that can
// be emitted now.
func (t *thinkSplitter) feed(delta string) (visible, reasoning string) {
	s := t.pending + delta
	t.pending = ""
	var vis, rsn strings.Builder
	for s != "" {
		if t.inThink {
			if i := strings.Index(s, thinkClose); i >= 0 {
				rsn.WriteString(s[:i])
				s = strings.TrimLeft(s[i+len(thinkClose):], "\n")
				t.inThink = false
				continue
			}
			keep := partialSuffix(s, thinkClose)
			rsn.WriteString(s[:len(s)-keep])
			t.pending = s[len(s)-keep:]
			break
		}
		if t.seenContent {
			vis.WriteString(s)
			break
		}
		trimmed := strings.TrimLeft(s, " \t\r\n")
		if strings.HasPrefix(trimmed, thinkOpen) {
			t.inThink = true
			s = trimmed[len(thinkOpen):]
			continue
		}
		if trimmed == "" || strings.HasPrefix(thinkOpen, trimmed) {
			// Only whitespace or a possible partial "<think" so far: wait.
			t.pending = s
			break
		}
		t.seenContent = true
		vis.WriteString(s)
		break
	}
	return vis.String(), rsn.String()
}

// flush returns any buffered text at end of stream.
func (t *thinkSplitter) flush() (visible, reasoning string) {
	p := t.pending
	t.pending = ""
	if t.inThink {
		return "", p
	}
	return p, ""
}

// partialSuffix returns the length of the longest suffix of s that is a
// proper prefix of tag (so it may complete in the next delta).
func partialSuffix(s, tag string) int {
	for n := len(tag) - 1; n > 0; n-- {
		if len(s) >= n && strings.HasSuffix(s, tag[:n]) {
			return n
		}
	}
	return 0
}

// randSuffix returns a short random hex string for synthesized identifiers.
func randSuffix() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
