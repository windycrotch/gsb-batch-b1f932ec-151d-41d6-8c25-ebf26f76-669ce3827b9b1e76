package main

import (
	"time"

	"gohappy/gate/session"
	"gohappy/glog"
	"gohappy/pb"

	"github.com/AsynkronIT/protoactor-go/actor"
	"github.com/gogo/protobuf/proto"
)

// Handler 消息处理
func (a *GateActor) Handler(msg interface{}, ctx actor.Context) {
	switch msg.(type) {
	case *pb.Connected:
		//连接成功
		arg := msg.(*pb.Connected)
		glog.Infof("Connected %s", arg.Name)
	case *pb.Disconnected:
		//成功断开
		arg := msg.(*pb.Disconnected)
		glog.Infof("Disconnected %s", arg.Name)
	case *pb.ServeStop:
		//关闭服务
		a.handlerStop(ctx)
		//响应登录
		rsp := new(pb.ServeStoped)
		ctx.Respond(rsp)
	case *pb.ServeStart:
		//初始化建立连接
		a.start(ctx)
		//响应
		//rsp := new(pb.ServeStarted)
		//ctx.Respond(rsp)
	case *pb.Tick:
		a.ding(ctx)
	case proto.Message:
		a.handlerUser(msg, ctx)
	default:
		glog.Errorf("unknown message %v", msg)
	}
}

// 启动服务
func (a *GateActor) start(ctx actor.Context) {
	glog.Infof("gate start: %v", ctx.Self().String())
	//dbms
	bind := cfg.Section("dbms").Key("bind").Value()
	kind := cfg.Section("dbms").Key("kind").Value()
	room := cfg.Section("dbms").Key("room").Value()
	role := cfg.Section("dbms").Key("role").Value()
	logger := cfg.Section("dbms").Key("logger").Value()
	a.dbmsPid = actor.NewPID(bind, kind)
	a.roomPid = actor.NewPID(bind, room)
	a.rolePid = actor.NewPID(bind, role)
	a.loggerPid = actor.NewPID(bind, logger)
	connect := &pb.Connect{
		Name: a.Name,
	}
	a.dbmsPid.Request(connect, ctx.Self())
	glog.Infof("a.dbmsPid: %s", a.dbmsPid.String())
	glog.Infof("a.roomPid: %s", a.roomPid.String())
	glog.Infof("a.rolePid: %s", a.rolePid.String())
	glog.Infof("a.loggerPid: %s", a.loggerPid.String())
	//启动
	go a.ticker(ctx)
}

// 时钟：每秒检查一次离线缓存到期，保证过期条目及时收割、
// 在线表/离线表/缓存计时三者一致。
func (a *GateActor) ticker(ctx actor.Context) {
	tick := time.Tick(gateReapInterval)
	msg := new(pb.Tick)
	for {
		select {
		case <-a.stopCh:
			glog.Info("gate ticker closed")
			return
		default: //防止阻塞
		}
		select {
		case <-a.stopCh:
			glog.Info("gate ticker closed")
			return
		case <-tick:
			ctx.Self().Tell(msg)
		}
	}
}

// 钟声：收割到期离线缓存（唯一正式下线通知在 reapOffline 内保证）
func (a *GateActor) ding(ctx actor.Context) {
	_ = ctx
	a.reapOffline()
}

// 关闭时钟
func (a *GateActor) closeTick() {
	select {
	case <-a.stopCh:
		return
	default:
		//停止发送消息
		close(a.stopCh)
	}
}

func (a *GateActor) handlerStop(ctx actor.Context) {
	glog.Infof("handlerStop: %s begin", a.Name)
	// 停止周期收割时钟
	a.closeTick()

	// 会话状态机翻转关停：此后新登录 Attach 被拒绝；
	// 一次性返回在线与离线缓存中的全部账号动作。
	actions := sessionHub.Shutdown()
	glog.Infof("handlerStop: %s shutdown actions=%d", a.Name, len(actions))

	for _, act := range actions {
		switch act.Phase {
		case session.PhaseOnline:
			// 在线连接：有序下发停服踢人帧并关闭 socket。
			if ws, ok := act.Conn.(*WSConn); ok && ws != nil {
				ws.kickClose(int32(pb.LOGOUT_TYPE2), time.Now())
			} else if act.Conn != nil {
				act.Conn.Close()
			}
			// 角色进程收到停服信号后做收尾并停止。
			if rp, ok := act.Role.(*actor.PID); ok && rp != nil {
				rp.Tell(new(pb.ServeClose))
			}
		case session.PhaseOffline:
			// 离线缓存角色：收到下线信号并停止缓存进程。
			if rp, ok := act.Role.(*actor.PID); ok && rp != nil {
				rp.Tell(new(pb.OfflineStop))
			}
			// 离线缓存角色在关停时也要收到唯一一次正式下线通知（结算）。
			if act.Logout != nil {
				arg := new(pb.Logout)
				arg.Userid = act.Account
				if rp, ok := act.Role.(*actor.PID); ok && rp != nil {
					arg.Sender = rp
				}
				if a.rolePid != nil {
					a.rolePid.Tell(arg)
				}
				if a.roomPid != nil {
					a.roomPid.Tell(arg)
				}
			}
		}
	}

	// 有界等待本地 actor 邮箱与连接关闭收尾。旧实现此处固定等待 5s，
	// 且 main 之后还无条件等待 10s，是关停超过 15s 的主要原因。
	<-time.After(shutdownDrainBudget)

	// 向中心服务注销本网关（Request 仅设置回复目标，不阻塞关停）。
	msg := &pb.Disconnect{
		Name: a.Name,
	}
	if a.dbmsPid != nil {
		a.dbmsPid.Request(msg, ctx.Self())
	}
	glog.Infof("handlerStop: %s done", a.Name)
}
