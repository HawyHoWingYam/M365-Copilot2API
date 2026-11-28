package chathub

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type pooledConn struct {
	conn      *websocket.Conn
	created   time.Time
	handshook bool
	wsURL     string
}

const maxPoolPerKey = 2

// MaxPoolPerKey is the number of idle connections kept per account. Exported so
// the keep-alive loop refills only to the pool's real capacity.
const MaxPoolPerKey = maxPoolPerKey

type ConnPool struct {
	mu     sync.Mutex
	conns  map[string][]*pooledConn // key = oid|tid, up to maxPoolPerKey connections
	dialer *websocket.Dialer
	header http.Header
	stop   chan struct{}
}

func NewConnPool(dialer *websocket.Dialer, header http.Header) *ConnPool {
	p := &ConnPool{
		conns:  make(map[string][]*pooledConn),
		dialer: dialer,
		header: header,
		stop:   make(chan struct{}),
	}
	go p.gcLoop()
	return p
}

func isStreamHubURL(wsURL string) bool {
	return strings.Contains(strings.ToLower(wsURL), "/streamhub/")
}

func dialHeadersForURL(base http.Header, wsURL string) http.Header {
	var h http.Header
	if base != nil {
		h = base.Clone()
	} else {
		h = make(http.Header)
	}
	if isStreamHubURL(wsURL) {
		h.Set("Origin", "https://copilot.cloud.microsoft")
		h.Set("Referer", "https://copilot.cloud.microsoft/")
	}
	return h
}

func wsPoolProfileKey(wsURL string) string {
	if wsURL == "" {
		return ""
	}
	u, err := url.Parse(wsURL)
	if err != nil {
		return ""
	}
	q := u.Query()
	return u.Path + "|agent=" + q.Get("agent") + "|lic=" + q.Get("licenseType") + "|scn=" + q.Get("scenario") + "|nomem=" + q.Get("disableMemory")
}

func (p *ConnPool) key(oid, tid string) string { return oid + "|" + tid }

func (p *ConnPool) keyForURL(oid, tid, wsURL string) string {
	if profile := wsPoolProfileKey(wsURL); profile != "" {
		return oid + "|" + tid + "|" + profile
	}
	return oid + "|" + tid
}

func (p *ConnPool) Take(ctx context.Context, oid, tid string, wsURL string) (*websocket.Conn, string, bool, error) {
	p.mu.Lock()
	key := p.keyForURL(oid, tid, wsURL)
	conns := p.conns[key]
	for i := len(conns) - 1; i >= 0; i-- {
		pc := conns[i]
		if time.Since(pc.created) < 2*time.Minute && pc.handshook {
			p.conns[key] = append(conns[:i], conns[i+1:]...)
			p.mu.Unlock()
			return pc.conn, pc.wsURL, true, nil
		}
		pc.conn.Close()
		conns = append(conns[:i], conns[i+1:]...)
		p.conns[key] = conns
	}
	p.mu.Unlock()

	conn, resp, err := p.dialer.DialContext(ctx, wsURL, dialHeadersForURL(p.header, wsURL))
	if err != nil {
		if resp != nil {
			log.Printf("[connpool] dial failed oid=%s status=%d", oid, resp.StatusCode)
		}
		return nil, "", false, err
	}
	return conn, wsURL, false, nil
}

func (p *ConnPool) Warm(ctx context.Context, acc Account, wsURL string) bool {
	if wsURL == "" {
		return false
	}
	key := p.keyForURL(acc.OID, acc.TID, wsURL)

	p.mu.Lock()
	if len(p.conns[key]) >= maxPoolPerKey {
		p.mu.Unlock()
		return false
	}
	p.mu.Unlock()

	conn, resp, err := p.dialer.DialContext(ctx, wsURL, dialHeadersForURL(p.header, wsURL))
	if err != nil {
		if resp != nil {
			log.Printf("[connpool] warm dial failed oid=%s status=%d err=%v", acc.OID, resp.StatusCode, err)
		} else {
			log.Printf("[connpool] warm dial failed oid=%s err=%v", acc.OID, err)
		}
		return false
	}

	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"protocol":"json","version":1}`+"\x1e")); err != nil {
		log.Printf("[connpool] warm handshake send failed: %v", err)
		conn.Close()
		return false
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, _, err = conn.ReadMessage()
	if err != nil {
		log.Printf("[connpool] warm handshake recv failed: %v", err)
		conn.Close()
		return false
	}
	_ = conn.SetReadDeadline(time.Time{})

	p.mu.Lock()
	if len(p.conns[key]) >= maxPoolPerKey {
		conn.Close()
		p.mu.Unlock()
		return false
	}
	p.conns[key] = append(p.conns[key], &pooledConn{conn: conn, created: time.Now(), handshook: true, wsURL: websocketURLWithoutToken(wsURL)})
	p.mu.Unlock()

	log.Printf("[connpool] warmed connection oid=%s tid=%s", acc.OID, acc.TID)
	return true
}

// Idle returns how many pooled, still-fresh connections this pool currently
// holds for the account across all URL profiles. Used by the keeper to refill
// only the real gap.
func (p *ConnPool) Idle(oid, tid string) int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	base := p.key(oid, tid)
	prefix := base + "|"
	n := 0
	for k, conns := range p.conns {
		if k != base && !strings.HasPrefix(k, prefix) {
			continue
		}
		for _, pc := range conns {
			if now.Sub(pc.created) < 2*time.Minute && pc.handshook {
				n++
			}
		}
	}
	return n
}

// IdleForURL returns how many pooled, still-fresh connections match the exact
// account + WebSocket URL profile (agent/licenseType/scenario/disableMemory).
func (p *ConnPool) IdleForURL(oid, tid, wsURL string) int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	n := 0
	for _, pc := range p.conns[p.keyForURL(oid, tid, wsURL)] {
		if now.Sub(pc.created) < 2*time.Minute && pc.handshook {
			n++
		}
	}
	return n
}

func (p *ConnPool) Return(oid, tid string, conn *websocket.Conn) {
	if conn == nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	_ = conn.SetWriteDeadline(time.Time{})
	key := p.key(oid, tid)
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.conns[key]) >= maxPoolPerKey {
		conn.Close()
		return
	}
	p.conns[key] = append(p.conns[key], &pooledConn{conn: conn, created: time.Now(), handshook: true})
}

func (p *ConnPool) Discard(oid, tid string, conn *websocket.Conn) {
	if conn != nil {
		conn.Close()
	}
}

func (p *ConnPool) GC() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for k, conns := range p.conns {
		kept := conns[:0]
		for _, pc := range conns {
			if now.Sub(pc.created) > 2*time.Minute {
				pc.conn.Close()
			} else {
				kept = append(kept, pc)
			}
		}
		if len(kept) == 0 {
			delete(p.conns, k)
		} else {
			p.conns[k] = kept
		}
	}
}

func (p *ConnPool) Close() {
	close(p.stop)
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, conns := range p.conns {
		for _, pc := range conns {
			pc.conn.Close()
		}
		delete(p.conns, k)
	}
}

func (p *ConnPool) Stats() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	total := 0
	details := make([]map[string]any, 0)
	for k, conns := range p.conns {
		for _, pc := range conns {
			total++
			details = append(details, map[string]any{"key": k, "age_ms": time.Since(pc.created).Milliseconds(), "handshook": pc.handshook})
		}
	}
	return map[string]any{"mode": "connpool", "pooled_connections": total, "details": details}
}

func (p *ConnPool) gcLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-ticker.C:
			p.GC()
		}
	}
}
