package main

import (
	"time"

	"gohappy/glog"
	"gohappy/pb"

	"github.com/AsynkronIT/protoactor-go/actor"
	"github.com/AsynkronIT/protoactor-go/mailbox"
	"github.com/AsynkronIT/protoactor-go/remote"
	"github.com/gogo/protobuf/proto"
)

var (
	nodePid *actor.PID
)

// GateActor 网关服务。
//
// 账号在线/离线会话表与缓存计时不再保存在 actor 的 map 中，
// 统一由 sessionHub（gate/session.Manager）作为唯一权威状态机维护：
// 登录接管、断线迁移、TTL 到期、关停都经过它，保证在线表、离线表、
// 缓存计时三者一致且对交错请求确定可恢复。
type GateActor struct {
	Name string
	//中心服务
	dbmsPid *actor.PID
	//房间服务
	roomPid *actor.PID
	//角色服务
	rolePid *actor.PID
	//日志服务
	loggerPid *actor.PID
	//关闭通道
	stopCh chan struct{}
}

// Receive is sent messages to be processed from the mailbox associated with the instance of the actor
func (a *GateActor) Receive(ctx actor.Context) {
	switch msg := ctx.Message().(type) {
	case *pb.Request:
		ctx.Respond(&pb.Response{})
	case *actor.Started:
		glog.Notice("Starting, initialize actor here")
	case *actor.Stopping:
		glog.Notice("Stopping, actor is about to shut down")
	case *actor.Stopped:
		glog.Notice("Stopped, actor and its children are stopped")
	case *actor.Restarting:
		glog.Notice("Restarting, actor is about to restart")
	case *actor.ReceiveTimeout:
		glog.Infof("ReceiveTimeout: %v", ctx.Self().String())
	case proto.Message:
		a.Handler(msg, ctx)
	default:
		glog.Errorf("unknown message %v", msg)
	}
}

func newGateActor() actor.Producer {
	return func() actor.Actor {
		a := new(GateActor)
		a.Name = cfg.Section(nodeName).Name()
		glog.Debugf("Name %s", a.Name)
		a.stopCh = make(chan struct{})
		return a
	}
}

// NewRemote 启动服务
func NewRemote(bind, kind string) {
	remote.Start(bind)
	props := actor.
		FromProducer(newGateActor()).
		WithMailbox(mailbox.Bounded(20000))
	remote.Register(kind, props)
	var err error
	nodePid, err = actor.SpawnNamed(props, kind)
	if err != nil {
		glog.Fatalf("nodePid err %v", err)
	}
	glog.Infof("nodePid %s", nodePid.String())
	nodePid.Tell(new(pb.ServeStart))
}

// Stop 关闭服务：向 GateActor 发 ServeStop 并等待其有界关停流程完成。
// 整体预算远小于 15s（GateActor 内部收尾约 2s + 网络/调度余量）。
func Stop() {
	if nodePid == nil {
		return
	}
	timeout := 8 * time.Second
	msg := new(pb.ServeStop)
	res1, err1 := nodePid.RequestFuture(msg, timeout).Result()
	if err1 != nil {
		glog.Errorf("nodePid Stop err: %v", err1)
	} else if response1, ok := res1.(*pb.ServeStoped); ok {
		glog.Debugf("response1: %#v", response1)
	} else {
		glog.Errorf("nodePid Stop unexpected response: %#v", res1)
	}
	nodePid.Stop()
}
