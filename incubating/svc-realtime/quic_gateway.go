package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
)

const quicALPN = "pf-realtime/1"

func loadOrGenerateQUICTLSConfig(certFile, keyFile string) (*tls.Config, error) {
	certFile = strings.TrimSpace(certFile)
	keyFile = strings.TrimSpace(keyFile)

	var cert tls.Certificate
	var err error
	if certFile != "" && keyFile != "" {
		cert, err = tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("load QUIC TLS keypair: %w", err)
		}
	} else {
		cert, err = generateEphemeralECDSACert()
		if err != nil {
			return nil, fmt.Errorf("generate ephemeral QUIC TLS cert: %w", err)
		}
	}

	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{quicALPN},
		MinVersion:   tls.VersionTLS13,
	}, nil
}

func generateEphemeralECDSACert() (tls.Certificate, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "svc-realtime.platfarm.local",
			Organization: []string{"PlatFarm Realtime"},
		},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost", "svc-realtime"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}, nil
}

// quicStreamRWC adapts *quic.Stream to io.ReadWriteCloser so Close() cancels both directions
// immediately (required for prompt admin Kick / shutdown).
type quicStreamRWC struct {
	*quic.Stream
	closeOnce sync.Once
}

func newQUICStreamRWC(s *quic.Stream) *quicStreamRWC {
	return &quicStreamRWC{Stream: s}
}

func (q *quicStreamRWC) Close() error {
	var err error
	q.closeOnce.Do(func() {
		q.Stream.CancelRead(0)
		q.Stream.CancelWrite(0)
		err = q.Stream.Close()
	})
	return err
}

// QUICGateway accepts native QUIC UDP/TLS 1.3 connections and runs ServeFramedSession on each bidi stream.
type QUICGateway struct {
	ln     *quic.Listener
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// StartQUICGateway binds UDP addr and serves QUIC bidirectional streams using ALPN "pf-realtime/1".
func StartQUICGateway(ctx context.Context, addr, certFile, keyFile string, gw *Gateway) (*QUICGateway, error) {
	tlsConf, err := loadOrGenerateQUICTLSConfig(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	qConf := &quic.Config{
		KeepAlivePeriod: 20 * time.Second,
		MaxIdleTimeout:  90 * time.Second,
	}
	ln, err := quic.ListenAddr(addr, tlsConf, qConf)
	if err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithCancel(ctx)
	qg := &QUICGateway{ln: ln, cancel: cancel}

	qg.wg.Add(1)
	go func() {
		defer qg.wg.Done()
		for {
			conn, aErr := ln.Accept(runCtx)
			if aErr != nil {
				if runCtx.Err() != nil || errors.Is(aErr, quic.ErrServerClosed) {
					return
				}
				log.Printf("svc-realtime quic accept error: %v", aErr)
				continue
			}
			qg.wg.Add(1)
			go func(c *quic.Conn) {
				defer qg.wg.Done()
				defer c.CloseWithError(0, "closing")
				for {
					stream, sErr := c.AcceptStream(runCtx)
					if sErr != nil {
						return
					}
					qg.wg.Add(1)
					go func(st *quic.Stream) {
						defer qg.wg.Done()
						ServeFramedSession(runCtx, gw, newQUICStreamRWC(st), "quic")
					}(stream)
				}
			}(conn)
		}
	}()

	return qg, nil
}

// Addr returns the actual bound UDP address.
func (q *QUICGateway) Addr() string {
	if q == nil || q.ln == nil {
		return ""
	}
	return q.ln.Addr().String()
}

// Close shuts down the QUIC listener and waits for active sessions to exit.
func (q *QUICGateway) Close() error {
	if q == nil {
		return nil
	}
	q.cancel()
	err := q.ln.Close()
	q.wg.Wait()
	return err
}
