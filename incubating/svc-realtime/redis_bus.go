package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const redisBusChannel = "pf:realtime:bus"

type redisBusEnvelope struct {
	OriginNode string        `json:"originNode"`
	Event      OutboundEvent `json:"event"`
}

type redisEndpoint struct {
	addr     string
	username string
	password string
	db       int
	useTLS   bool
	server   string
}

func parseRedisURL(raw string) (*redisEndpoint, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if !strings.Contains(s, "://") {
		s = "redis://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("invalid PF_REDIS_URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "redis" && scheme != "rediss" {
		return nil, fmt.Errorf("unsupported redis scheme %q", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		host = "127.0.0.1"
	}
	port := u.Port()
	if port == "" {
		port = "6379"
	}
	ep := &redisEndpoint{
		addr:   net.JoinHostPort(host, port),
		useTLS: scheme == "rediss",
		server: host,
	}
	if u.User != nil {
		ep.username = u.User.Username()
		ep.password, _ = u.User.Password()
	}
	if dbStr := strings.Trim(strings.TrimSpace(u.Path), "/"); dbStr != "" {
		if n, convErr := strconv.Atoi(dbStr); convErr == nil && n >= 0 {
			ep.db = n
		}
	}
	return ep, nil
}

// RedisBus implements a zero-dependency raw TCP RESP2 Pub/Sub bridge for multi-replica fanout.
// When PF_REDIS_URL is empty or unreachable, operations degrade cleanly to the local Hub.
type RedisBus struct {
	ep        *redisEndpoint
	nodeID    string
	onRemote  func(ev OutboundEvent)
	connected atomic.Bool

	pubMu   sync.Mutex
	pubConn net.Conn
	pubRW   *bufio.ReadWriter

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewRedisBus initializes and starts the background Redis subscriber loop if rawURL is non-empty.
func NewRedisBus(rawURL, nodeID string, onRemote func(ev OutboundEvent)) *RedisBus {
	ep, err := parseRedisURL(rawURL)
	if err != nil {
		log.Printf("svc-realtime: ignoring invalid PF_REDIS_URL (%v); running in local-hub mode", err)
		return nil
	}
	if ep == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &RedisBus{
		ep:       ep,
		nodeID:   nodeID,
		onRemote: onRemote,
		cancel:   cancel,
	}
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.subscribeLoop(ctx)
	}()
	return b
}

// Enabled reports whether PF_REDIS_URL was configured.
func (b *RedisBus) Enabled() bool {
	return b != nil && b.ep != nil
}

// Connected reports whether the background Pub/Sub subscriber is currently attached to Redis.
func (b *RedisBus) Connected() bool {
	return b != nil && b.connected.Load()
}

// Close stops the subscriber loop and closes open TCP connections.
func (b *RedisBus) Close() {
	if b == nil {
		return
	}
	if b.cancel != nil {
		b.cancel()
	}
	b.pubMu.Lock()
	if b.pubConn != nil {
		_ = b.pubConn.Close()
		b.pubConn = nil
		b.pubRW = nil
	}
	b.pubMu.Unlock()
	b.wg.Wait()
}

func (b *RedisBus) dialAndHandshake(timeout time.Duration) (net.Conn, *bufio.ReadWriter, error) {
	dialer := &net.Dialer{Timeout: timeout}
	var (
		conn net.Conn
		err  error
	)
	if b.ep.useTLS {
		conn, err = tls.DialWithDialer(dialer, "tcp", b.ep.addr, &tls.Config{
			ServerName: b.ep.server,
			MinVersion: tls.VersionTLS12,
		})
	} else {
		conn, err = dialer.Dial("tcp", b.ep.addr)
	}
	if err != nil {
		return nil, nil, err
	}
	rw := bufio.NewReadWriter(bufio.NewReaderSize(conn, 16<<10), bufio.NewWriterSize(conn, 16<<10))
	_ = conn.SetDeadline(time.Now().Add(timeout))

	if b.ep.password != "" {
		var authCmd []string
		if b.ep.username != "" && b.ep.username != "default" {
			authCmd = []string{"AUTH", b.ep.username, b.ep.password}
		} else {
			authCmd = []string{"AUTH", b.ep.password}
		}
		if err := writeRESPCommand(rw.Writer, authCmd...); err != nil {
			_ = conn.Close()
			return nil, nil, err
		}
		if _, err := readRESPValue(rw.Reader); err != nil {
			_ = conn.Close()
			return nil, nil, fmt.Errorf("redis AUTH: %w", err)
		}
	}
	if b.ep.db > 0 {
		if err := writeRESPCommand(rw.Writer, "SELECT", strconv.Itoa(b.ep.db)); err != nil {
			_ = conn.Close()
			return nil, nil, err
		}
		if _, err := readRESPValue(rw.Reader); err != nil {
			_ = conn.Close()
			return nil, nil, fmt.Errorf("redis SELECT: %w", err)
		}
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, rw, nil
}

// Publish broadcasts ev across Redis Pub/Sub with origin node tagging.
// Errors are non-fatal so local delivery succeeds even if Redis is temporarily unavailable.
func (b *RedisBus) Publish(ev OutboundEvent) error {
	if !b.Enabled() {
		return nil
	}
	raw, err := json.Marshal(redisBusEnvelope{
		OriginNode: b.nodeID,
		Event:      ev,
	})
	if err != nil {
		return err
	}
	payload := string(raw)

	b.pubMu.Lock()
	defer b.pubMu.Unlock()

	for attempt := 0; attempt < 2; attempt++ {
		if b.pubConn == nil {
			conn, rw, dErr := b.dialAndHandshake(1200 * time.Millisecond)
			if dErr != nil {
				return dErr
			}
			b.pubConn = conn
			b.pubRW = rw
		}
		_ = b.pubConn.SetDeadline(time.Now().Add(1200 * time.Millisecond))
		wErr := writeRESPCommand(b.pubRW.Writer, "PUBLISH", redisBusChannel, payload)
		if wErr == nil {
			_, wErr = readRESPValue(b.pubRW.Reader)
		}
		if wErr == nil {
			_ = b.pubConn.SetDeadline(time.Time{})
			return nil
		}
		_ = b.pubConn.Close()
		b.pubConn = nil
		b.pubRW = nil
	}
	return errors.New("redis publish unreachable")
}

func (b *RedisBus) subscribeLoop(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		err := b.runSubscriberSession(ctx)
		b.connected.Store(false)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 5*time.Second {
				backoff *= 2
				if backoff > 5*time.Second {
					backoff = 5 * time.Second
				}
			}
		} else {
			backoff = time.Second
		}
	}
}

func (b *RedisBus) runSubscriberSession(ctx context.Context) error {
	conn, rw, err := b.dialAndHandshake(2 * time.Second)
	if err != nil {
		return err
	}
	done := make(chan struct{})
	defer func() {
		close(done)
		_ = conn.Close()
	}()
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if err := writeRESPCommand(rw.Writer, "SUBSCRIBE", redisBusChannel); err != nil {
		return err
	}
	_ = conn.SetWriteDeadline(time.Time{})

	// Read initial subscribe confirmation frame: ["subscribe", "pf:realtime:bus", 1]
	if _, err := readRESPValue(rw.Reader); err != nil {
		return err
	}
	b.connected.Store(true)

	for {
		val, err := readRESPValue(rw.Reader)
		if err != nil {
			return err
		}
		arr, ok := val.([]any)
		if !ok || len(arr) < 3 {
			continue
		}
		kind, _ := arr[0].(string)
		chName, _ := arr[1].(string)
		rawMsg, _ := arr[2].(string)
		if !strings.EqualFold(kind, "message") || chName != redisBusChannel || rawMsg == "" {
			continue
		}
		var env redisBusEnvelope
		if json.Unmarshal([]byte(rawMsg), &env) != nil {
			continue
		}
		// Prevent double delivery on the origin node that already fanned out locally.
		if env.OriginNode == b.nodeID {
			continue
		}
		if b.onRemote != nil {
			b.onRemote(env.Event)
		}
	}
}

func writeRESPCommand(w *bufio.Writer, args ...string) error {
	if _, err := fmt.Fprintf(w, "*%d\r\n", len(args)); err != nil {
		return err
	}
	for _, arg := range args {
		if _, err := fmt.Fprintf(w, "$%d\r\n%s\r\n", len(arg), arg); err != nil {
			return err
		}
	}
	return w.Flush()
}

func readRESPValue(r *bufio.Reader) (any, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if len(line) == 0 {
		return nil, errors.New("empty RESP line")
	}
	prefix := line[0]
	body := line[1:]

	switch prefix {
	case '+':
		return body, nil
	case '-':
		return nil, errors.New(body)
	case ':':
		return strconv.ParseInt(body, 10, 64)
	case '$':
		n, err := strconv.Atoi(body)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		return string(buf[:n]), nil
	case '*':
		count, err := strconv.Atoi(body)
		if err != nil {
			return nil, err
		}
		if count < 0 {
			return nil, nil
		}
		items := make([]any, 0, count)
		for i := 0; i < count; i++ {
			v, err := readRESPValue(r)
			if err != nil {
				return nil, err
			}
			items = append(items, v)
		}
		return items, nil
	default:
		return nil, fmt.Errorf("unexpected RESP prefix %q", prefix)
	}
}
