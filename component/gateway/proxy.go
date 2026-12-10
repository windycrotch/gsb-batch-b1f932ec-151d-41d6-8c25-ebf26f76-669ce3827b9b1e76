package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"path"
	"sync"
	"sync/atomic"
	"time"

	"github.com/joyparty/gokit"
	"github.com/joyparty/nodehub/cluster"
	"github.com/joyparty/nodehub/component/rpc"
	"github.com/joyparty/nodehub/event"
	"github.com/joyparty/nodehub/internal/metrics"
	"github.com/joyparty/nodehub/logger"
	"github.com/joyparty/nodehub/proto/nh"
	"github.com/oklog/ulid/v2"
	"github.com/panjf2000/ants/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

// WriteTimeout 网络连接写超时时间
var WriteTimeout = 5 * time.Second

// Session 连接会话
type Session interface {
	Type() string
	ID() string
	SetID(string)
	SetMetadata(metadata.MD)
	MetadataCopy() metadata.MD
	Recv(*nh.Request) error
	Send(*nh.Reply) error
	LocalAddr() string
	RemoteAddr() string
	LastRWTime() time.Time
	Close() error
	LogValue() slog.Value
}

// Proxy 客户端会话运行环境
type Proxy struct {
	nodeID       string
	opts         *Options
	sessions     *SessionHub
	sessionCount *atomic.Int32
	stateTable   *stateTable
	cleanJobs    *gokit.MapOf[string, *time.Timer]
	lifecycle    *sessionLifecycle

	// stopped 标记网关是否已进入关停流程，用于阻止断开回调再安排延迟清理
	stopped  atomic.Bool
	stopOnce sync.Once

	done chan struct{}
}

// NewProxy 构造函数
func NewProxy(nodeID ulid.ULID, opt ...Option) (*Proxy, error) {
	p := &Proxy{
		nodeID:       nodeID.String(),
		opts:         newOptions(),
		sessions:     newSessionHub(),
		sessionCount: &atomic.Int32{},
		stateTable:   newStateTable(),
		cleanJobs:    gokit.NewMapOf[string, *time.Timer](),
		lifecycle:    newSessionLifecycle(),
		done:         make(chan struct{}),
	}

	for _, fn := range opt {
		fn(p.opts)
	}

	if err := p.opts.Validate(); err != nil {
		return nil, err
	}
	return p, nil
}

// Name 服务名称
func (p *Proxy) Name() string {
	return "proxy"
}

// CompleteNodeEntry 补全节点信息
func (p *Proxy) CompleteNodeEntry(entry *cluster.NodeEntry) {
	p.opts.Transporter.CompleteNodeEntry(entry)
}

// Start 启动服务
func (p *Proxy) Start(ctx context.Context) error {
	p.init(ctx)

	sc, err := p.opts.Transporter.Serve(ctx)
	if err != nil {
		return fmt.Errorf("start transporter, %w", err)
	}

	go func() {
		for {
			select {
			case <-p.done:
				return
			case sess, ok := <-sc:
				if !ok {
					return
				}

				if !p.submitTask(
					func() { p.handleSession(ctx, sess) },
					"handle session", "session", sess,
				) {
					_ = sess.Close()
				}
			}
		}
	}()

	return nil
}

// Stop 停止服务
func (p *Proxy) Stop(ctx context.Context) {
	p.stopOnce.Do(func() {
		// 先标记关停并关闭 done，使接收循环、僵尸会话清理等后台任务退出，
		// 同时让会话断开回调不再安排新的延迟清理任务
		p.stopped.Store(true)
		close(p.done)

		// 取消所有待执行的延迟路由清理，避免关停后定时器回调残留
		p.lifecycle.closeAll()
		p.cleanJobs.Range(func(id string, timer *time.Timer) bool {
			timer.Stop()
			p.cleanJobs.Delete(id)
			return true
		})

		// 回收全部状态路由，保证进程内不残留指向任何会话/节点的路由
		p.stateTable.CleanAll()

		// 关闭并摘除全部客户端会话（SessionHub.Close 自身幂等）
		p.sessions.Close()

		if err := p.opts.Transporter.Shutdown(ctx); err != nil && !errors.Is(err, net.ErrClosed) {
			logger.Error("shutdown gateway transporter", "error", err)
		}
	})
}

// NewGRPCService 网关管理服务
func (p *Proxy) NewGRPCService() nh.GatewayServer {
	return &gwService{
		sessionCount: p.sessionCount,
		sessionHub:   p.sessions,
		stateTable:   p.stateTable,
	}
}

// SessionCount 当前会话数量
func (p *Proxy) SessionCount() int {
	return int(p.sessionCount.Load())
}

// SessionHub 会话集合
func (p *Proxy) SessionHub() *SessionHub {
	return p.sessions
}

func (p *Proxy) init(ctx context.Context) {
	p.opts.EventBus.Subscribe(ctx, func(ev event.UserConnected, eventAt time.Time) {
		if ev.GatewayID == p.nodeID {
			// 本网关自己发布的连接事件，重复注册已在 onConnect 内串行处理
			return
		}

		// 优先使用事件携带的纳秒级连接时间戳做新旧判别
		if ev.ConnectAt > 0 {
			eventAt = time.Unix(0, ev.ConnectAt)
		}

		// 账号已在其它网关完成初始化：立即关闭本网关上的同账号旧会话、
		// 从会话索引摘除（广播不再投递）并回收本网关的状态路由。
		// eventAt 用于丢弃延迟/重放的过期事件，避免旧事件误关新会话。
		p.kickAccount(ev.UserID, eventAt)
	})

	// 处理主动下行消息
	wgPool := gokit.NewPoolOf(func() *sync.WaitGroup {
		return &sync.WaitGroup{}
	})

	p.opts.Multicast.Subscribe(ctx, func(msg *nh.Multicast) {
		wg := wgPool.Get()
		defer wgPool.Put(wg)

		submit := ants.Submit
		if p := p.opts.GoPool; p != nil {
			submit = p.Submit
		}

		send := func(sess Session, msg *nh.Multicast) {
			logger.Debug("send multicast",
				"receiver", sess.ID(),
				"service", msg.GetContent().GetServiceCode(),
				"code", msg.GetContent().GetCode(),
				"time", msg.GetTime().AsTime().Format(time.RFC3339),
			)

			wg.Add(1)
			if err := submit(func() {
				defer wg.Done()

				p.sendReply(sess, msg.GetContent())
			}); err != nil {
				wg.Done()

				logger.Error("submit multicast task", "error", err)
			}
		}

		if len(msg.GetReceiver()) > 0 {
			for _, sessID := range msg.GetReceiver() {
				if sess, ok := p.sessions.Load(sessID); ok {
					send(sess, msg)
				}
			}
		} else if msg.GetToEveryone() {
			p.sessions.Range(func(sess Session) bool {
				send(sess, msg)
				return true
			})
		}

		// 一定要确保消息处理完毕以后才结束，否则会导致multicast stream特性不正常
		wg.Wait()
	})

	if p.opts.Registry != nil {
		// 节点条目被删除（租约过期/主动注销）时，回收指向该节点的路由
		p.opts.Registry.SubscribeDelete(ctx, func(entry cluster.NodeEntry) {
			p.stateTable.CleanNode(entry.ID)
		})

		// 节点状态变更：显式下线（down）时立即回收指向它的路由，
		// 使 auto 分配的后续请求重新选择健康节点；
		// lazy 表示不再接受新请求但已建路由仍可完成在途请求，
		// 因此保留既有路由；节点恢复 ok 后 resolver 会重新纳入分配。
		p.opts.Registry.SubscribeUpdate(ctx, func(entry cluster.NodeEntry) {
			if entry.State == cluster.NodeDown {
				p.stateTable.CleanNode(entry.ID)
			}
		})
	}

	go p.removeZombie()
}

// Handle 处理客户端连接
func (p *Proxy) handleSession(ctx context.Context, sess Session) {
	defer sess.Close()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	logger.Info("handle connection", "addr", sess.RemoteAddr())
	if err := p.onConnect(ctx, sess); err != nil {
		if !errors.Is(err, io.EOF) {
			logger.Error("initialize connect", "error", err, "addr", sess.RemoteAddr())
		}
		return
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		p.onDisconnect(ctx, sess)
	}()

	p.sessionCount.Add(1)
	defer p.sessionCount.Add(-1)

	metrics.IncrGatewaySession(sess.Type())
	defer metrics.DecrGatewaySession(sess.Type())

	reqC := make(chan *nh.Request)
	defer close(reqC)
	go p.handleRequestStream(ctx, sess, reqC)

	logger.Info("session connected", "session", sess, "gateway", p.nodeID)
	defer logger.Info("session disconnected", "session", sess, "gateway", p.nodeID)

	for {
		select {
		case <-p.done:
			return
		default:
		}

		req := &nh.Request{}

		if err := sess.Recv(req); err != nil {
			if !errors.Is(err, io.EOF) {
				logger.Error("recv request", "error", err, "session", sess)
			}
			return
		}

		if req.GetStream() == "" {
			// 没有指定stream的消息，直接并发处理
			p.submitTask(
				func() { p.handleRequest(ctx, sess, req) },
				"submit request task", "session", sess, "req", req,
			)
		} else {
			select {
			case <-p.done:
				return
			case reqC <- req:
			}
		}
	}
}

func (p *Proxy) handleRequest(ctx context.Context, sess Session, req *nh.Request) {
	var err error

	defer func() {
		if err == nil {
			return
		}

		// 以status.Error()构造的错误，都会被下行通知到客户端
		if s, ok := status.FromError(err); ok {
			if s.Code() == codes.Unknown {
				// unknown错误，不下行详细的错误描述，避免泄露信息到客户端
				s = status.New(codes.Unknown, "unknown error")
			}

			reply, _ := nh.NewReply(int32(nh.ReplyCode_RPC_ERROR), nh.RPCError_builder{
				RequestService: req.GetServiceCode(),
				RequestMethod:  req.GetMethod(),
				Status:         s.Proto(),
			}.Build())
			reply.SetRequestId(req.GetId())
			p.sendReply(sess, reply)
		}
	}()

	var (
		conn   *grpc.ClientConn
		desc   cluster.GRPCServiceDesc
		method string
	)

	logRequest := p.logRequest(sess, req)
	defer func() { logRequest(ctx, conn, desc, method, err) }()

	pass, err := p.opts.RequestInterceptor(ctx, sess, req)
	if err != nil {
		err = fmt.Errorf("request interceptor, %w", err)
		return
	} else if !pass {
		err = errors.New("request interceptor denied")
		return
	}

	desc, ok := p.router().GetGRPCDesc(req.GetServiceCode())
	if !ok {
		err = status.Errorf(codes.Unimplemented, "unknown service %d", req.GetServiceCode())
		return
	} else if !desc.Public {
		err = status.Errorf(codes.PermissionDenied, "request private service")
		return
	}

	conn, err = p.getUpstream(sess, req, desc)
	if err != nil {
		return
	}

	md := sess.MetadataCopy()
	md.Set(rpc.MDTransactionID, ulid.Make().String())
	md.Set(rpc.MDSessID, sess.ID())
	md.Set(rpc.MDGateway, p.nodeID)
	ctx = metadata.NewOutgoingContext(ctx, md)

	var cancel context.CancelFunc
	if timemout := p.opts.RequstTimeout; timemout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timemout)
		defer cancel()
	}

	input, err := newEmptyMessage(req.GetData())
	if err != nil {
		err = fmt.Errorf("unmarshal request data, %w", err)
		return
	}

	output := &nh.Reply{}
	method = path.Join(desc.Path, req.GetMethod())
	if err = conn.Invoke(ctx, method, input, output); err != nil {
		// 这里不要用fmt.Errorf()包装，否则fmt.Errorf()会污染status.Status.Message()，导致日志记录不必要的重复内容
		return
	}

	if req.GetNoReply() {
		return
	}

	output.SetRequestId(req.GetId())
	output.SetServiceCode(req.GetServiceCode())

	p.sendReply(sess, output)
}

func (p *Proxy) handleRequestStream(ctx context.Context, sess Session, reqC <-chan *nh.Request) {
	type worker struct {
		C      chan *nh.Request
		Active time.Time
	}

	workers := map[string]*worker{}
	defer func() {
		for _, w := range workers {
			close(w.C)
		}
	}()

	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			for stream, w := range workers {
				if time.Since(w.Active) > 1*time.Minute {
					close(w.C)
					delete(workers, stream)
				}
			}
		case req, ok := <-reqC:
			if !ok {
				return
			}

			w, ok := workers[req.GetStream()]
			if !ok {
				w = &worker{
					C: make(chan *nh.Request, 10),
				}
				workers[req.GetStream()] = w

				go func() {
					for req := range w.C {
						p.handleRequest(ctx, sess, req)
					}
				}()
			}

			select {
			case <-ctx.Done():
				return
			case w.C <- req:
				w.Active = time.Now()
			}
		}
	}
}

func (p *Proxy) onConnect(ctx context.Context, sess Session) error {
	if p.stopped.Load() {
		return errors.New("proxy is stopping")
	}

	userID, md, err := p.opts.Initializer(ctx, sess)
	if err != nil {
		return fmt.Errorf("deny by initializer, %w", err)
	} else if userID == "" {
		return errors.New("empty userID")
	} else if md == nil {
		md = metadata.MD{}
	}

	sess.SetID(userID)
	sess.SetMetadata(md)

	if err := p.opts.ConnectInterceptor(ctx, sess); err != nil {
		return err
	}

	// 先广播账号上线事件，通知集群内其它网关闭掉该账号的旧会话。
	// 发布失败时本次连接直接失败，且尚未写入会话索引，不会留下脏会话。
	connectAt := time.Now().UnixNano()
	if err := p.opts.EventBus.Publish(ctx, event.UserConnected{
		UserID:     sess.ID(),
		GatewayID:  p.nodeID,
		RemoteAddr: sess.RemoteAddr(),
		Metadata:   md,
		ConnectAt:  connectAt,
	}); err != nil {
		return fmt.Errorf("publish event, %w", err)
	}

	// 串行登记为该账号在本网关的唯一有效会话：
	// 并发重连（含 200ms 内的重连风暴）在此排队，每个新会话都会
	// 顶替并关闭前一个会话，同时取消旧世代的延迟清理任务。
	prev, _ := p.registerSession(sess)
	if prev != nil && prev != sess {
		logger.Warn("close duplicate session", "session", prev, "new", sess)
		_ = prev.Close()
	}

	return nil
}

func (p *Proxy) onDisconnect(ctx context.Context, sess Session) {
	p.opts.DisconnectInterceptor(ctx, sess)

	// CAS 删除：只有索引中仍是本会话时才删除，避免误删已顶替它的新会话
	p.sessions.Delete(sess)

	// 即使出错也不中断断开流程
	_ = p.opts.EventBus.Publish(ctx, event.UserDisconnected{
		UserID:     sess.ID(),
		GatewayID:  p.nodeID,
		RemoteAddr: sess.RemoteAddr(),
	})

	// 仅当前世代会话的断开会安排世代校验的延迟清理；
	// 被顶替/被跨网关接管的旧会话断开时不会触碰新会话的路由。
	p.releaseSession(sess)
}

func (p *Proxy) getUpstream(sess Session, req *nh.Request, desc cluster.GRPCServiceDesc) (conn *grpc.ClientConn, err error) {
	router := p.router()
	serviceCode := req.GetServiceCode()
	userID := sess.ID()

	// 获取节点连接的统一封装：节点下线/摘除时返回 Aborted
	getConn := func(nodeID ulid.ULID) (*grpc.ClientConn, error) {
		c, gerr := router.GetGRPCConn(nodeID)
		if gerr != nil {
			return nil, status.Errorf(codes.Aborted, "get grpc conn, %v", gerr)
		}
		return c, nil
	}

	// 无状态服务，根据负载均衡策略选择一个节点发送
	if !desc.Stateful {
		nodeID, allocErr := router.AllocGRPCNode(serviceCode, sess)
		if allocErr != nil {
			err = status.Errorf(codes.Aborted, "pick grpc node, %v", allocErr)
			return
		}

		return getConn(nodeID)
	}

	// client 分配：每次客户端显式指定了节点，就以指定节点为准并记录路由，
	// 后续即使不再指定 node_id，也继续路由到该节点，直到客户端指定其它节点
	if desc.Allocation == cluster.ClientAllocate && req.GetNodeId() != "" {
		nodeID, parseErr := ulid.Parse(req.GetNodeId())
		if parseErr != nil {
			err = status.Errorf(codes.InvalidArgument, "invalid request.NodeId, %s", req.GetNodeId())
			return
		}

		conn, err = getConn(nodeID)
		if err == nil {
			p.stateTable.Store(userID, serviceCode, nodeID)
		}
		return
	}

	// 从状态路由表查询既有节点，保证同一会话的后续请求稳定命中同一节点
	if nodeID, ok := p.stateTable.Find(userID, serviceCode); ok {
		conn, err = getConn(nodeID)
		if err == nil {
			return
		}

		// 路由指向的节点已下线或被摘除。
		// auto 分配策略下丢弃陈旧路由并重新分配健康节点，避免请求
		// 被送到已下线节点（“无可用节点/路由到已下线节点”）；
		// server/client 策略保持显式路由语义，由服务端 ReplaceServiceRoute
		// 或客户端重新指定 node_id 完成迁移。
		if desc.Allocation != cluster.AutoAllocate {
			return
		}
		p.stateTable.Remove(userID, serviceCode)
	} else if desc.Allocation != cluster.AutoAllocate {
		// 非自动分配策略且没有找到节点，中断请求
		err = status.Error(codes.Aborted, "no node allocated")
		return
	}

	// 自动分配（或 auto 陈旧路由自愈）：根据负载均衡策略在
	// 状态为 ok 的可用节点中选择一个，并建立路由关系
	nodeID, allocErr := router.AllocGRPCNode(serviceCode, sess)
	if allocErr != nil {
		err = status.Errorf(codes.Aborted, "pick grpc node, %v", allocErr)
		return
	}

	conn, err = getConn(nodeID)
	if err == nil {
		p.stateTable.Store(userID, serviceCode, nodeID)
	}
	return
}

func (p *Proxy) logRequest(sess Session, req *nh.Request) func(context.Context, *grpc.ClientConn, cluster.GRPCServiceDesc, string, error) {
	start := time.Now()

	return func(ctx context.Context, upstream *grpc.ClientConn, desc cluster.GRPCServiceDesc, method string, err error) {
		// 如果method为空，说明还没有到达请求阶段
		if method != "" {
			metrics.IncrGRPCRequests(method, err, start)
		}

		if err == nil && p.opts.RequestLogger == nil {
			return
		}

		logValues := []any{
			"gateway", p.nodeID,
			"session", sess,
			"req", req,
			"duration", time.Since(start).String(),
		}

		if name := desc.Name; name != "" {
			logValues = append(logValues, "service", name)
		}

		if upstream != nil {
			logValues = append(logValues, "upstream", upstream.Target())
		}

		if md, ok := metadata.FromOutgoingContext(ctx); ok {
			if v := md.Get(rpc.MDTransactionID); len(v) > 0 {
				logValues = append(logValues, "transID", v[0])
			}
		}

		if err == nil {
			p.opts.RequestLogger.Info("handle request", logValues...)
		} else {
			if s, ok := status.FromError(err); ok {
				logValues = append(logValues, "error", s.Message(), "grpcCode", s.Code().String())
			} else {
				logValues = append(logValues, "error", err)
			}

			if p.opts.RequestLogger == nil {
				logger.Error("handle request", logValues...)
			} else {
				p.opts.RequestLogger.Error("handle request", logValues...)
			}
		}
	}
}

func (p *Proxy) submitTask(task func(), logMsg string, logArgs ...any) bool {
	var submit func(func()) error
	if pool := p.opts.GoPool; pool != nil {
		submit = pool.Submit
	} else {
		submit = ants.Submit
	}

	if err := submit(task); err != nil {
		logArgs = append(logArgs, "error", err)
		logger.Error(logMsg, logArgs...)
		return false
	}
	return true
}

func (p *Proxy) sendReply(sess Session, reply *nh.Reply) {
	if err := sess.Send(reply); err != nil {
		logger.Error("send reply",
			"error", err,
			"session", sess,
			"reply", reply,
		)
	}
}

// 定时移除心跳超时的连接
func (p *Proxy) removeZombie() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-p.done:
			return
		case <-ticker.C:
			p.sessions.Range(func(s Session) bool {
				if time.Since(s.LastRWTime()) > p.opts.KeepaliveInterval {
					logger.Info("remove heartbeat timeout session", "session", s)
					_ = s.Close()
				}
				return true
			})
		}
	}
}

var emptyMessage = &emptypb.Empty{}

func newEmptyMessage(data []byte) (*emptypb.Empty, error) {
	if len(data) == 0 {
		return emptyMessage, nil
	}

	msg := &emptypb.Empty{}
	err := proto.Unmarshal(data, msg)
	return msg, err
}

// SessionHub 会话集合
type SessionHub struct {
	sessions *gokit.MapOf[string, Session]
	closed   *atomic.Bool
}

func newSessionHub() *SessionHub {
	hub := &SessionHub{
		sessions: gokit.NewMapOf[string, Session](),
		closed:   &atomic.Bool{},
	}

	return hub
}

// Store 存储会话
func (h *SessionHub) Store(sess Session) {
	h.sessions.Store(sess.ID(), sess)
}

// Load 根据ID加载会话
func (h *SessionHub) Load(id string) (Session, bool) {
	return h.sessions.Load(id)
}

// Delete 删除会话
func (h *SessionHub) Delete(sess Session) {
	h.sessions.CompareAndDelete(sess.ID(), sess)
}

// Range 遍历会话
func (h *SessionHub) Range(f func(s Session) bool) {
	h.sessions.Range(func(_ string, value Session) bool {
		return f(value)
	})
}

// Close 清除所有会话
func (h *SessionHub) Close() {
	if h.closed.CompareAndSwap(false, true) {
		h.sessions.Range(func(id string, sess Session) bool {
			_ = sess.Close()
			h.sessions.Delete(id)
			return true
		})
	}
}
