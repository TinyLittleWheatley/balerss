package bale

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	balecommon "github.com/TinyLittleWheatley/balerss/gen/bale/common"
	baletransport "github.com/TinyLittleWheatley/balerss/gen/bale/transport"
)

const (
	DefaultEndpoint       = "wss://next-ws.bale.ai/ws/"
	DefaultOrigin         = "https://web.bale.ai"
	DefaultUserAgent      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:161.0) Gecko/20100101 Firefox/161.0"
	DefaultAPIVersion     = 189009
	DefaultMKProtoVersion = 1

	pingInterval    = 25 * time.Second
	dialTimeout     = 20 * time.Second
	writeTimeout    = 15 * time.Second
	maxReadBytes    = 64 * 1024 * 1024
)

// RPCError represents an application-level error returned by Bale's RPC layer.
type RPCError struct {
	Service string
	Method  string
	Code    int32
	Message string
	Raw     []byte
}

func (e *RPCError) Error() string {
	if e.Message != "" || e.Code != 0 {
		return fmt.Sprintf("bale rpc %s/%s failed (code %d): %s", e.Service, e.Method, e.Code, e.Message)
	}
	return fmt.Sprintf("bale rpc %s/%s failed: %x", e.Service, e.Method, e.Raw)
}

// Config configures a Bale WebSocket RPC connection.
type Config struct {
	Token          string
	Endpoint       string
	Origin         string
	UserAgent      string
	APIVersion     int64
	MKProtoVersion int32
}

// Conn implements grpc.ClientConnInterface over Bale's WebSocket transport.
// It maintains a single multiplexed connection and transparently reconnects on drop.
type Conn struct {
	cfg Config

	mu      sync.Mutex
	sess    *session
	closed  bool
	nextIdx atomic.Int64
}

type session struct {
	ws        *websocket.Conn
	sessionID int64
	writeMu   sync.Mutex

	pendingMu sync.Mutex
	pending   map[int64]chan *baletransport.Response
	closedCh  chan struct{}
	closeOnce sync.Once
	closeErr  error
	cancel    context.CancelFunc
}

var _ grpc.ClientConnInterface = (*Conn)(nil)

// NormalizeToken accepts either a raw JWT token or a Cookie string containing access_token=...
// and returns the bare access_token value.
func NormalizeToken(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if after, ok := strings.CutPrefix(part, "access_token="); ok {
			return strings.TrimSpace(after)
		}
	}
	return s
}

// NewConn creates a new Bale RPC connection. The WebSocket is dialed lazily on first call.
func NewConn(cfg Config) (*Conn, error) {
	cfg.Token = NormalizeToken(cfg.Token)
	if cfg.Token == "" {
		return nil, errors.New("bale access_token is required")
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = DefaultEndpoint
	}
	if cfg.Origin == "" {
		cfg.Origin = DefaultOrigin
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = DefaultUserAgent
	}
	if cfg.APIVersion == 0 {
		cfg.APIVersion = DefaultAPIVersion
	}
	if cfg.MKProtoVersion == 0 {
		cfg.MKProtoVersion = DefaultMKProtoVersion
	}
	return &Conn{cfg: cfg}, nil
}

// Close shuts down the underlying WebSocket connection.
func (c *Conn) Close() error {
	c.mu.Lock()
	c.closed = true
	sess := c.sess
	c.sess = nil
	c.mu.Unlock()
	if sess != nil {
		sess.shutdown(errors.New("connection closed"))
	}
	return nil
}

// Invoke implements grpc.ClientConnInterface for unary RPCs.
func (c *Conn) Invoke(ctx context.Context, fullMethod string, args any, reply any, _ ...grpc.CallOption) error {
	service, method, err := splitFullMethod(fullMethod)
	if err != nil {
		return err
	}
	reqMsg, ok := args.(proto.Message)
	if !ok {
		return fmt.Errorf("request arg %T does not implement proto.Message", args)
	}
	replyMsg, ok := reply.(proto.Message)
	if !ok {
		return fmt.Errorf("reply arg %T does not implement proto.Message", reply)
	}
	payload, err := proto.Marshal(reqMsg)
	if err != nil {
		return fmt.Errorf("marshal %s/%s request: %w", service, method, err)
	}

	var respBytes []byte
	for attempt := 0; attempt < 2; attempt++ {
		sess, err := c.getOrDial(ctx)
		if err != nil {
			return err
		}
		respBytes, err = c.callOnSession(ctx, sess, service, method, payload)
		if err == nil {
			break
		}
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) || ctx.Err() != nil {
			return err
		}
		c.dropSession(sess)
		if attempt == 1 {
			return err
		}
	}

	if err := proto.Unmarshal(respBytes, replyMsg); err != nil {
		return fmt.Errorf("unmarshal %s/%s response: %w", service, method, err)
	}
	return nil
}

// NewStream is not supported over Bale's unary WebSocket framing.
func (c *Conn) NewStream(_ context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, errors.New("streaming RPCs are not supported")
}

func splitFullMethod(fullMethod string) (string, string, error) {
	trimmed := strings.TrimPrefix(fullMethod, "/")
	service, method, ok := strings.Cut(trimmed, "/")
	if !ok || service == "" || method == "" {
		return "", "", fmt.Errorf("invalid gRPC full method name %q", fullMethod)
	}
	return service, method, nil
}

func (c *Conn) getOrDial(ctx context.Context) (*session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errors.New("bale connection is closed")
	}
	if c.sess != nil && !c.sess.isClosed() {
		return c.sess, nil
	}
	sess, err := c.dialSession(ctx)
	if err != nil {
		return nil, err
	}
	c.sess = sess
	return sess, nil
}

func (c *Conn) dropSession(sess *session) {
	c.mu.Lock()
	if c.sess == sess {
		c.sess = nil
	}
	c.mu.Unlock()
	sess.shutdown(errors.New("session dropped"))
}

func (c *Conn) dialSession(ctx context.Context) (*session, error) {
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()

	headers := http.Header{}
	headers.Set("Cookie", "access_token="+c.cfg.Token)
	headers.Set("Origin", c.cfg.Origin)
	headers.Set("User-Agent", c.cfg.UserAgent)

	ws, _, err := websocket.Dial(dialCtx, c.cfg.Endpoint, &websocket.DialOptions{
		HTTPHeader: headers,
	})
	if err != nil {
		return nil, fmt.Errorf("dial bale websocket: %w", err)
	}
	ws.SetReadLimit(maxReadBytes)

	handshakeBytes, err := proto.Marshal(&baletransport.ClientFrame{
		HandshakeRequest: &baletransport.HandshakeRequest{
			MkprotoVersion: c.cfg.MKProtoVersion,
			ApiVersion:     c.cfg.APIVersion,
		},
	})
	if err != nil {
		_ = ws.CloseNow()
		return nil, fmt.Errorf("marshal handshake: %w", err)
	}
	if err := ws.Write(dialCtx, websocket.MessageBinary, handshakeBytes); err != nil {
		_ = ws.CloseNow()
		return nil, fmt.Errorf("send handshake: %w", err)
	}

	for {
		_, data, err := ws.Read(dialCtx)
		if err != nil {
			_ = ws.CloseNow()
			return nil, fmt.Errorf("read handshake response: %w", err)
		}
		var sf baletransport.ServerFrame
		if err := proto.Unmarshal(data, &sf); err != nil {
			continue
		}
		if sf.GetTerminateSession() != nil {
			_ = ws.CloseNow()
			return nil, errors.New("bale server terminated session during handshake (check access_token)")
		}
		if sf.GetHandshakeResponse() != nil {
			break
		}
	}

	sessCtx, sessCancel := context.WithCancel(context.Background())
	sess := &session{
		ws:        ws,
		sessionID: time.Now().UnixMilli(),
		pending:   make(map[int64]chan *baletransport.Response),
		closedCh:  make(chan struct{}),
		cancel:    sessCancel,
	}
	go sess.readLoop(sessCtx)
	go sess.pingLoop(sessCtx)
	return sess, nil
}

func (c *Conn) callOnSession(ctx context.Context, sess *session, service, method string, payload []byte) ([]byte, error) {
	idx := c.nextIdx.Add(1)
	respCh := make(chan *baletransport.Response, 1)

	if err := sess.register(idx, respCh); err != nil {
		return nil, err
	}
	defer sess.unregister(idx)

	frameBytes, err := proto.Marshal(&baletransport.ClientFrame{
		Request: &baletransport.Request{
			ServiceName: service,
			Method:      method,
			Payload:     payload,
			Metadata:    buildMetadata(c.cfg.APIVersion, sess.sessionID),
			Index:       idx,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("marshal request frame: %w", err)
	}

	writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if err := sess.writeBinary(writeCtx, frameBytes); err != nil {
		return nil, fmt.Errorf("write request frame: %w", err)
	}

	select {
	case resp := <-respCh:
		if len(resp.Error) > 0 {
			return nil, parseRPCError(service, method, resp.Error)
		}
		return resp.Response, nil
	case <-sess.closedCh:
		return nil, fmt.Errorf("bale websocket closed while waiting for %s/%s: %w", service, method, sess.err())
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func parseRPCError(service, method string, raw []byte) *RPCError {
	rpcErr := &RPCError{
		Service: service,
		Method:  method,
		Raw:     raw,
	}
	var pbErr balecommon.Error
	if err := proto.Unmarshal(raw, &pbErr); err == nil && (pbErr.GetCode() != 0 || pbErr.GetMessage() != "") {
		rpcErr.Code = pbErr.GetCode()
		rpcErr.Message = pbErr.GetMessage()
	}
	return rpcErr
}

func buildMetadata(apiVersion, sessionID int64) *balecommon.Metadata {
	apiStr := strconv.FormatInt(apiVersion, 10)
	sessStr := strconv.FormatInt(sessionID, 10)
	pairs := [][2]string{
		{"app_version", apiStr},
		{"browser_type", "2"},
		{"browser_version", "161.0"},
		{"os_type", "3"},
		{"session_id", sessStr},
		{"mt_app_version", apiStr},
		{"mt_browser_type", "2"},
		{"mt_browser_version", "161.0"},
		{"mt_os_type", "3"},
		{"mt_session_id", sessStr},
		{"language", "en"},
		{"mt_language", "en"},
	}
	items := make([]*balecommon.MetadataItem, 0, len(pairs))
	for _, kv := range pairs {
		v := kv[1]
		items = append(items, &balecommon.MetadataItem{
			Key: kv[0],
			Value: &balecommon.MetadataValue{
				StringValue: &v,
			},
		})
	}
	return &balecommon.Metadata{Items: items}
}

func (s *session) isClosed() bool {
	select {
	case <-s.closedCh:
		return true
	default:
		return false
	}
}

func (s *session) err() error {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if s.closeErr != nil {
		return s.closeErr
	}
	return errors.New("session closed")
}

func (s *session) register(idx int64, ch chan *baletransport.Response) error {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if s.isClosed() {
		return s.closeErr
	}
	s.pending[idx] = ch
	return nil
}

func (s *session) unregister(idx int64) {
	s.pendingMu.Lock()
	delete(s.pending, idx)
	s.pendingMu.Unlock()
}

func (s *session) writeBinary(ctx context.Context, data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.ws.Write(ctx, websocket.MessageBinary, data)
}

func (s *session) shutdown(err error) {
	s.closeOnce.Do(func() {
		s.pendingMu.Lock()
		s.closeErr = err
		s.pendingMu.Unlock()
		close(s.closedCh)
		s.cancel()
		_ = s.ws.CloseNow()
	})
}

func (s *session) readLoop(ctx context.Context) {
	for {
		_, data, err := s.ws.Read(ctx)
		if err != nil {
			s.shutdown(err)
			return
		}
		var sf baletransport.ServerFrame
		if err := proto.Unmarshal(data, &sf); err != nil {
			continue
		}
		if sf.GetTerminateSession() != nil {
			s.shutdown(errors.New("server terminated session"))
			return
		}
		if resp := sf.GetResponse(); resp != nil {
			s.pendingMu.Lock()
			ch, ok := s.pending[resp.GetIndex()]
			if ok {
				delete(s.pending, resp.GetIndex())
			}
			s.pendingMu.Unlock()
			if ok {
				ch <- resp
			}
		}
	}
}

func (s *session) pingLoop(ctx context.Context) {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	var pingID int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pingID++
			frameBytes, err := proto.Marshal(&baletransport.ClientFrame{
				Ping: &baletransport.Ping{Id: pingID},
			})
			if err != nil {
				continue
			}
			writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
			err = s.writeBinary(writeCtx, frameBytes)
			cancel()
			if err != nil {
				s.shutdown(err)
				return
			}
		}
	}
}
