package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"time"
)

const maxFramedPayloadSize = 1 << 20 // 1 MiB

type frameMode int

const (
	frameModeAuto frameMode = iota
	frameModeNDJSON
	frameModeLengthPrefixed
)

// framedConn provides auto-detected NDJSON ('{' first byte) or 4-byte Big-Endian length-prefixed framing
// over any bidirectional byte stream (TCP net.Conn or QUIC stream).
type framedConn struct {
	rwc     io.ReadWriteCloser
	r       *bufio.Reader
	w       *bufio.Writer
	modeMu  sync.RWMutex
	mode    frameMode
	writeMu sync.Mutex
}

func newFramedConn(rwc io.ReadWriteCloser) *framedConn {
	return &framedConn{
		rwc: rwc,
		r:   bufio.NewReaderSize(rwc, 16<<10),
		w:   bufio.NewWriterSize(rwc, 16<<10),
	}
}

func (fc *framedConn) detectMode() (frameMode, error) {
	fc.modeMu.RLock()
	m := fc.mode
	fc.modeMu.RUnlock()
	if m != frameModeAuto {
		return m, nil
	}
	b, err := fc.r.Peek(1)
	if err != nil {
		return frameModeAuto, err
	}
	if b[0] == '{' {
		m = frameModeNDJSON
	} else {
		m = frameModeLengthPrefixed
	}
	fc.modeMu.Lock()
	fc.mode = m
	fc.modeMu.Unlock()
	return m, nil
}

func (fc *framedConn) ReadFrame() ([]byte, error) {
	mode, err := fc.detectMode()
	if err != nil {
		return nil, err
	}
	if mode == frameModeNDJSON {
		for {
			line, err := readBoundedLine(fc.r, maxFramedPayloadSize)
			if err != nil {
				return nil, err
			}
			line = bytes.TrimSpace(line)
			if len(line) == 0 {
				continue
			}
			return line, nil
		}
	}

	var hdr [4]byte
	if _, err := io.ReadFull(fc.r, hdr[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(hdr[:])
	if length == 0 || length > maxFramedPayloadSize {
		return nil, fmt.Errorf("invalid frame length %d (max %d)", length, maxFramedPayloadSize)
	}
	buf := make([]byte, int(length))
	if _, err := io.ReadFull(fc.r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func readBoundedLine(r *bufio.Reader, maxLen int) ([]byte, error) {
	var out []byte
	for {
		frag, isPrefix, err := r.ReadLine()
		if err != nil {
			if errors.Is(err, io.EOF) && len(out) > 0 {
				return out, nil
			}
			return nil, err
		}
		if len(out)+len(frag) > maxLen {
			return nil, fmt.Errorf("NDJSON line exceeds %d bytes", maxLen)
		}
		out = append(out, frag...)
		if !isPrefix {
			return out, nil
		}
	}
}

func (fc *framedConn) WriteFrame(payload []byte) error {
	fc.modeMu.RLock()
	mode := fc.mode
	fc.modeMu.RUnlock()
	if mode == frameModeAuto {
		mode = frameModeNDJSON
	}

	fc.writeMu.Lock()
	defer fc.writeMu.Unlock()

	if mode == frameModeLengthPrefixed {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
		if _, err := fc.w.Write(hdr[:]); err != nil {
			return err
		}
		if len(payload) > 0 {
			if _, err := fc.w.Write(payload); err != nil {
				return err
			}
		}
		return fc.w.Flush()
	}

	if _, err := fc.w.Write(payload); err != nil {
		return err
	}
	if err := fc.w.WriteByte('\n'); err != nil {
		return err
	}
	return fc.w.Flush()
}

type authNestedData struct {
	Token    string   `json:"token,omitempty"`
	Secret   string   `json:"secret,omitempty"`
	TenantID *int     `json:"tenantId,omitempty"`
	UserID   int      `json:"userId,omitempty"`
	Username string   `json:"username,omitempty"`
	Role     string   `json:"role,omitempty"`
	Topic    string   `json:"topic,omitempty"`
	Topics   []string `json:"topics,omitempty"`
}

// ServeFramedSession runs the shared authenticated multi-framing session loop
// used identically by both the Native TCP Gateway and the Native QUIC Stream Gateway.
func ServeFramedSession(ctx context.Context, gw *Gateway, rwc io.ReadWriteCloser, protocol string) {
	defer rwc.Close()

	fc := newFramedConn(rwc)

	var sub *Subscriber
	for sub == nil {
		raw, err := fc.ReadFrame()
		if err != nil {
			return
		}
		var frame ClientFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			_ = fc.WriteFrame(marshalAckError("", "invalid JSON frame"))
			return
		}
		op := strings.ToLower(strings.TrimSpace(frame.Op))
		if op == "ping" || (op == "" && strings.EqualFold(strings.TrimSpace(frame.Event), "ping")) {
			pong, _ := json.Marshal(ServerPong{Event: "pong", AckID: frame.AckID, TS: frameTSNow()})
			if err := fc.WriteFrame(pong); err != nil {
				return
			}
			continue
		}
		if op != "auth" {
			_ = fc.WriteFrame(marshalAckError(frame.AckID, "first frame must be auth"))
			return
		}

		token := frame.Token
		secret := frame.Secret
		tenantID := 0
		if frame.TenantID != nil {
			tenantID = *frame.TenantID
		}
		userID := frame.UserID
		username := frame.Username
		role := frame.Role
		topics := collectTopics(frame.Topic, frame.Topics)

		if len(frame.Data) > 0 {
			var nested authNestedData
			if json.Unmarshal(frame.Data, &nested) == nil {
				if token == "" {
					token = nested.Token
				}
				if secret == "" {
					secret = nested.Secret
				}
				if frame.TenantID == nil && nested.TenantID != nil {
					tenantID = *nested.TenantID
				}
				if userID == 0 {
					userID = nested.UserID
				}
				if username == "" {
					username = nested.Username
				}
				if role == "" {
					role = nested.Role
				}
				if len(topics) == 0 {
					topics = collectTopics(nested.Topic, nested.Topics)
				}
			}
		}

		ident, authErr := gw.VerifyProtocolAuth(token, secret, tenantID, userID, username, role)
		if authErr != nil {
			_ = fc.WriteFrame(marshalAckError(frame.AckID, authErr.Error()))
			return
		}

		rawTopics := strings.Join(topics, ",")
		sub = gw.Hub.RegisterWithRole(ident.TenantID, ident.UserID, ident.Username, ident.Role, ident.IsService, protocol, rawTopics)
		sub.SetCloser(func() { _ = rwc.Close() })

		ack := marshalAck(frame.AckID, map[string]any{
			"ok":       true,
			"subId":    sub.ID,
			"tenantId": sub.TenantID,
			"userId":   sub.UserID,
			"username": sub.Username,
			"protocol": sub.Protocol,
			"topics":   sub.TopicsList(),
		})
		if err := fc.WriteFrame(ack); err != nil {
			gw.Hub.Unregister(sub.ID)
			return
		}
	}

	defer gw.Hub.Unregister(sub.ID)

	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-sessionCtx.Done():
				return
			case <-sub.Done():
				_ = rwc.Close()
				return
			case ev := <-sub.Ch:
				wire, err := json.Marshal(ev)
				if err != nil {
					continue
				}
				if err := fc.WriteFrame(wire); err != nil {
					_ = rwc.Close()
					return
				}
			}
		}
	}()

	for {
		raw, err := fc.ReadFrame()
		if err != nil {
			break
		}
		var frame ClientFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			if wErr := fc.WriteFrame(marshalAckError("", "invalid JSON frame")); wErr != nil {
				break
			}
			continue
		}
		reply, shouldReply := gw.HandleClientFrame(sessionCtx, sub, frame)
		if shouldReply && len(reply) > 0 {
			if wErr := fc.WriteFrame(reply); wErr != nil {
				break
			}
		}
	}

	cancel()
	wg.Wait()
}

func frameTSNow() int64 {
	return time.Now().UnixMilli()
}

// TCPGateway listens on a native TCP socket and serves multi-framing NDJSON / 4-byte length-prefixed clients.
type TCPGateway struct {
	ln     net.Listener
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// StartTCPGateway binds addr and serves incoming native TCP realtime sessions until Close or ctx cancellation.
func StartTCPGateway(ctx context.Context, addr string, gw *Gateway) (*TCPGateway, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	tg := &TCPGateway{ln: ln, cancel: cancel}

	tg.wg.Add(1)
	go func() {
		defer tg.wg.Done()
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				if runCtx.Err() != nil || errors.Is(aErr, net.ErrClosed) {
					return
				}
				log.Printf("svc-realtime tcp accept error: %v", aErr)
				continue
			}
			tg.wg.Add(1)
			go func(c net.Conn) {
				defer tg.wg.Done()
				ServeFramedSession(runCtx, gw, c, "tcp")
			}(conn)
		}
	}()

	return tg, nil
}

// Addr returns the actual bound TCP address (useful when binding ":0" in tests).
func (t *TCPGateway) Addr() string {
	if t == nil || t.ln == nil {
		return ""
	}
	return t.ln.Addr().String()
}

// Close shuts down the TCP listener and waits for active sessions to exit.
func (t *TCPGateway) Close() error {
	if t == nil {
		return nil
	}
	t.cancel()
	err := t.ln.Close()
	t.wg.Wait()
	return err
}
