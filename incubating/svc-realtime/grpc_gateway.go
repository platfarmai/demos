package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	grpcJSONCodecName = "json"
	grpcServiceName   = "platfarm.realtime.v1.RealtimeGateway"
)

type grpcJSONCodec struct{}

func (grpcJSONCodec) Marshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

func (grpcJSONCodec) Unmarshal(data []byte, v any) error {
	if len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, v)
}

func (grpcJSONCodec) Name() string {
	return grpcJSONCodecName
}

func init() {
	encoding.RegisterCodec(grpcJSONCodec{})
}

// GRPCPublishRequest is the JSON-codec request payload for Unary Publish.
type GRPCPublishRequest struct {
	TenantID *int            `json:"tenantId,omitempty"`
	UserID   int             `json:"userId,omitempty"`
	Topic    string          `json:"topic,omitempty"`
	Event    string          `json:"event"`
	Data     json.RawMessage `json:"data,omitempty"`
	Payload  json.RawMessage `json:"payload,omitempty"`
}

// GRPCPresenceRequest is the JSON-codec request payload for Unary Presence.
type GRPCPresenceRequest struct {
	TenantID *int   `json:"tenantId,omitempty"`
	Topic    string `json:"topic,omitempty"`
}

// GRPCSubscribeRequest is the JSON-codec request payload for Server-Streaming Subscribe.
type GRPCSubscribeRequest struct {
	Topic   string   `json:"topic,omitempty"`
	Topics  []string `json:"topics,omitempty"`
	SinceID int64    `json:"sinceId,omitempty"`
}

// GRPCStreamMessage is the unified outbound message for Bidi Stream (covers live Hub events, __ack, and pong).
type GRPCStreamMessage struct {
	ID        int64           `json:"id,omitempty"`
	TenantID  int             `json:"tenantId,omitempty"`
	UserID    int             `json:"userId,omitempty"`
	Topic     string          `json:"topic,omitempty"`
	Event     string          `json:"event"`
	AckID     string          `json:"ackId,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
	Sender    string          `json:"sender,omitempty"`
	CreatedAt string          `json:"createdAt,omitempty"`
	TS        int64           `json:"ts,omitempty"`
}

type realtimeGRPCServer interface {
	Publish(context.Context, *GRPCPublishRequest) (*PublishResult, error)
	Presence(context.Context, *GRPCPresenceRequest) (*PresenceSnapshot, error)
	Subscribe(*GRPCSubscribeRequest, grpc.ServerStream) error
	Stream(grpc.ServerStream) error
}

type grpcServiceImpl struct {
	gw *Gateway
}

func firstMDValue(md metadata.MD, keys ...string) string {
	for _, k := range keys {
		vals := md.Get(strings.ToLower(k))
		for _, v := range vals {
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func (s *grpcServiceImpl) authenticate(ctx context.Context) (*ProtocolAuthIdentity, metadata.MD, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	authz := firstMDValue(md, "authorization")
	secret := firstMDValue(md, "x-pf-protocol-secret")
	tenantID, _ := strconv.Atoi(firstMDValue(md, "x-pf-tenant-id"))
	userID, _ := strconv.Atoi(firstMDValue(md, "x-pf-user-id"))
	username := firstMDValue(md, "x-pf-username")
	role := firstMDValue(md, "x-pf-role")

	ident, err := s.gw.VerifyProtocolAuth(authz, secret, tenantID, userID, username, role)
	if err != nil {
		return nil, md, status.Error(codes.Unauthenticated, err.Error())
	}
	return ident, md, nil
}

func canGRPCAdminOrPublish(ident *ProtocolAuthIdentity) bool {
	if ident == nil {
		return false
	}
	if ident.Role == "admin" || ident.ViaSecret {
		return true
	}
	if ident.IsService {
		for _, raw := range ident.Scopes {
			for _, sc := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' }) {
				sc = strings.TrimSpace(sc)
				if sc == "*" || sc == "svc-realtime" || sc == "svc-realtime:publish" || sc == "publish" {
					return true
				}
			}
		}
	}
	return false
}

func canGRPCCrossTenant(ident *ProtocolAuthIdentity) bool {
	if ident == nil {
		return false
	}
	return (ident.Role == "admin" && ident.TenantID == 0) || ident.IsService || ident.ViaSecret
}

func (s *grpcServiceImpl) Publish(ctx context.Context, req *GRPCPublishRequest) (*PublishResult, error) {
	ident, _, err := s.authenticate(ctx)
	if err != nil {
		return nil, err
	}
	if !canGRPCAdminOrPublish(ident) {
		return nil, status.Error(codes.PermissionDenied, "admin role, publish service scope, or protocol secret required")
	}

	targetTenant := ident.TenantID
	if req.TenantID != nil {
		if *req.TenantID != ident.TenantID && !canGRPCCrossTenant(ident) {
			return nil, status.Error(codes.PermissionDenied, "cross-tenant publish forbidden")
		}
		targetTenant = *req.TenantID
	}
	sender := ident.Username
	if sender == "" && ident.UserID > 0 {
		sender = "user:" + strconv.Itoa(ident.UserID)
	}
	res, pErr := s.gw.PublishEvent(ctx, PublishInput{
		TenantID: targetTenant,
		UserID:   req.UserID,
		Topic:    req.Topic,
		Event:    req.Event,
		Data:     req.Data,
		Payload:  req.Payload,
		Sender:   sender,
	})
	if pErr != nil {
		return nil, status.Error(codes.InvalidArgument, pErr.Error())
	}
	return res, nil
}

func (s *grpcServiceImpl) Presence(ctx context.Context, req *GRPCPresenceRequest) (*PresenceSnapshot, error) {
	ident, _, err := s.authenticate(ctx)
	if err != nil {
		return nil, err
	}
	targetTenant := ident.TenantID
	if req.TenantID != nil {
		if *req.TenantID != ident.TenantID && !canGRPCCrossTenant(ident) {
			return nil, status.Error(codes.PermissionDenied, "cross-tenant presence query forbidden")
		}
		targetTenant = *req.TenantID
	}
	snap := s.gw.Hub.PresenceSnapshot(targetTenant, req.Topic)
	return &snap, nil
}

func (s *grpcServiceImpl) Subscribe(req *GRPCSubscribeRequest, stream grpc.ServerStream) error {
	ctx := stream.Context()
	ident, _, err := s.authenticate(ctx)
	if err != nil {
		return err
	}

	topics := collectTopics(req.Topic, req.Topics)
	sub := s.gw.Hub.RegisterWithRole(ident.TenantID, ident.UserID, ident.Username, ident.Role, ident.IsService, "grpc", strings.Join(topics, ","))
	defer s.gw.Hub.Unregister(sub.ID)

	var maxReplayedID int64
	if req.SinceID > 0 && s.gw.DB != nil {
		if missed, rErr := loadMissedMessages(s.gw.DB, req.SinceID, sub); rErr == nil {
			for _, ev := range missed {
				evCopy := ev
				if err := stream.SendMsg(&evCopy); err != nil {
					return err
				}
				if ev.ID > maxReplayedID {
					maxReplayedID = ev.ID
				}
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sub.Done():
			return status.Error(codes.Aborted, "disconnected by server")
		case ev := <-sub.Ch:
			if ev.ID > 0 && ev.ID <= maxReplayedID {
				continue
			}
			evCopy := ev
			if err := stream.SendMsg(&evCopy); err != nil {
				return err
			}
		}
	}
}

func (s *grpcServiceImpl) Stream(stream grpc.ServerStream) error {
	ctx := stream.Context()
	ident, md, err := s.authenticate(ctx)
	if err != nil {
		return err
	}

	initialTopics := firstMDValue(md, "x-pf-topics")
	sub := s.gw.Hub.RegisterWithRole(ident.TenantID, ident.UserID, ident.Username, ident.Role, ident.IsService, "grpc", initialTopics)
	defer s.gw.Hub.Unregister(sub.ID)

	type recvItem struct {
		frame ClientFrame
		err   error
	}
	inCh := make(chan recvItem, 16)
	go func() {
		defer close(inCh)
		for {
			var frame ClientFrame
			rErr := stream.RecvMsg(&frame)
			select {
			case inCh <- recvItem{frame: frame, err: rErr}:
			case <-ctx.Done():
				return
			case <-sub.Done():
				return
			}
			if rErr != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sub.Done():
			return status.Error(codes.Aborted, "disconnected by server")
		case ev := <-sub.Ch:
			msg := GRPCStreamMessage{
				ID:        ev.ID,
				TenantID:  ev.TenantID,
				UserID:    ev.UserID,
				Topic:     ev.Topic,
				Event:     ev.Event,
				Data:      ev.Data,
				Sender:    ev.Sender,
				CreatedAt: ev.CreatedAt,
			}
			if err := stream.SendMsg(&msg); err != nil {
				return err
			}
		case item, ok := <-inCh:
			if !ok {
				return nil
			}
			if item.err != nil {
				if errors.Is(item.err, io.EOF) {
					return nil
				}
				return item.err
			}
			replyBytes, shouldReply := s.gw.HandleClientFrame(ctx, sub, item.frame)
			if shouldReply && len(replyBytes) > 0 {
				var msg GRPCStreamMessage
				if err := json.Unmarshal(replyBytes, &msg); err != nil {
					continue
				}
				if err := stream.SendMsg(&msg); err != nil {
					return err
				}
			}
		}
	}
}

func grpcPublishHandler(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
	in := new(GRPCPublishRequest)
	if err := dec(in); err != nil {
		return nil, err
	}
	if interceptor == nil {
		return srv.(realtimeGRPCServer).Publish(ctx, in)
	}
	info := &grpc.UnaryServerInfo{
		Server:     srv,
		FullMethod: "/" + grpcServiceName + "/Publish",
	}
	handler := func(ctx context.Context, req any) (any, error) {
		return srv.(realtimeGRPCServer).Publish(ctx, req.(*GRPCPublishRequest))
	}
	return interceptor(ctx, in, info, handler)
}

func grpcPresenceHandler(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
	in := new(GRPCPresenceRequest)
	if err := dec(in); err != nil {
		return nil, err
	}
	if interceptor == nil {
		return srv.(realtimeGRPCServer).Presence(ctx, in)
	}
	info := &grpc.UnaryServerInfo{
		Server:     srv,
		FullMethod: "/" + grpcServiceName + "/Presence",
	}
	handler := func(ctx context.Context, req any) (any, error) {
		return srv.(realtimeGRPCServer).Presence(ctx, req.(*GRPCPresenceRequest))
	}
	return interceptor(ctx, in, info, handler)
}

func grpcSubscribeHandler(srv any, stream grpc.ServerStream) error {
	in := new(GRPCSubscribeRequest)
	if err := stream.RecvMsg(in); err != nil {
		return err
	}
	return srv.(realtimeGRPCServer).Subscribe(in, stream)
}

func grpcStreamHandler(srv any, stream grpc.ServerStream) error {
	return srv.(realtimeGRPCServer).Stream(stream)
}

var realtimeGRPCServiceDesc = grpc.ServiceDesc{
	ServiceName: grpcServiceName,
	HandlerType: (*realtimeGRPCServer)(nil),
	Methods: []grpc.MethodDesc{
		{
			MethodName: "Publish",
			Handler:    grpcPublishHandler,
		},
		{
			MethodName: "Presence",
			Handler:    grpcPresenceHandler,
		},
	},
	Streams: []grpc.StreamDesc{
		{
			StreamName:    "Subscribe",
			Handler:       grpcSubscribeHandler,
			ServerStreams: true,
		},
		{
			StreamName:    "Stream",
			Handler:       grpcStreamHandler,
			ServerStreams: true,
			ClientStreams: true,
		},
	},
	Metadata: "platfarm/realtime/v1/realtime.json",
}

// GRPCGateway hosts the native gRPC server for platfarm.realtime.v1.RealtimeGateway.
type GRPCGateway struct {
	ln     net.Listener
	server *grpc.Server
	wg     sync.WaitGroup
}

// StartGRPCGateway binds addr and starts serving native gRPC requests with JSON codec support.
func StartGRPCGateway(addr string, gw *Gateway) (*GRPCGateway, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := grpc.NewServer()
	srv.RegisterService(&realtimeGRPCServiceDesc, &grpcServiceImpl{gw: gw})

	gg := &GRPCGateway{ln: ln, server: srv}
	gg.wg.Add(1)
	go func() {
		defer gg.wg.Done()
		if sErr := srv.Serve(ln); sErr != nil && !errors.Is(sErr, net.ErrClosed) {
			log.Printf("svc-realtime grpc server stopped: %v", sErr)
		}
	}()
	return gg, nil
}

// Addr returns the bound gRPC address.
func (g *GRPCGateway) Addr() string {
	if g == nil || g.ln == nil {
		return ""
	}
	return g.ln.Addr().String()
}

// Stop terminates the gRPC server cleanly.
func (g *GRPCGateway) Stop() {
	if g == nil {
		return
	}
	g.server.Stop()
	_ = g.ln.Close()
	g.wg.Wait()
}
