package main

import (
	"gohappy/glog"
	"gohappy/pb"

	"github.com/AsynkronIT/protoactor-go/actor"
)

// 玩家数据请求处理
func (a *GateActor) handlerLogin(msg interface{}, ctx actor.Context) {
	switch msg.(type) {
	case *pb.LoginElse:
		// 跨节点登录的驱逐由中心角色服务直接投递到本网关的账号 RoleActor
		// （见 RoleActor 的 *pb.LoginElse 处理）；会话表的状态迁移由
		// 旧连接清理路径的世代围栏完成，GateActor 不再直接删表/停角色，
		// 避免与新登录交错时误删新会话。
		arg := msg.(*pb.LoginElse)
		glog.Debugf("GateActor LoginElse (handled by role path) userid=%s gate=%s",
			arg.GetUserid(), arg.GetGate())
	case *pb.LoginedElse:
		//在别的节点登录响应
		arg := msg.(*pb.LoginedElse)
		glog.Debugf("LoginedElse %#v", arg)
	case *pb.SetLogin:
		arg := msg.(*pb.SetLogin)
		glog.Debugf("SetLogin %#v", arg)
		rsp := &pb.SetLogined{
			RolePid: a.rolePid,
		}
		glog.Infof("SetLogin %s", arg.Sender.String())
		ctx.Respond(rsp)
	case *pb.Logout:
		// 账号 RoleActor 在连接离线收尾后上报。会话表已由 WS 清理路径
		// 通过 sessionHub.Detach 原子迁移到离线缓存（带 TTL 计时），
		// 这里不再维护第二份表，避免两边互相覆盖。
		arg := msg.(*pb.Logout)
		glog.Debugf("GateActor Logout (hub already offline) userid=%s sender=%s",
			arg.GetUserid(), arg.GetSender().String())
	case *pb.SelectGate:
		//登录成功查询角色进程
		arg := msg.(*pb.SelectGate)
		glog.Debugf("SelectGate userid=%s", arg.GetUserid())
		a.selectRole(arg, ctx)
	default:
		glog.Errorf("unknown message %v", msg)
	}
}

// reapOffline 收割会话表中到期的离线缓存。
// session.Manager 保证每个离线片段只返回一次 LogoutEvent（重复扫描、
// 与登录接管竞争都不会重复），这里据此：
//  1. 通知缓存角色进程停止（OfflineStop -> 收尾并 StopRs）；
//  2. 向中心角色服务与房间服务发送唯一一次正式 Logout（结算/离桌通知）。
func (a *GateActor) reapOffline() {
	events := sessionHub.ExpireDue()
	for _, ev := range events {
		glog.Infof("offline cache expired userid=%s gen=%d", ev.Account, ev.Gen)
		if rp, ok := ev.Role.(*actor.PID); ok && rp != nil {
			rp.Tell(new(pb.OfflineStop))
		}
		// 正式下线通知：同一缓存片段仅此一次，重复触发不会重复结算。
		arg := new(pb.Logout)
		arg.Userid = ev.Account
		if rp, ok := ev.Role.(*actor.PID); ok && rp != nil {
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

// 登录成功查询：复用会话表中的角色进程（在线或离线缓存），
// 不存在则 spawn 新角色。WS 登录流程随后调用 sessionHub.Attach
// 绑定新连接世代并完成旧会话驱逐。
func (a *GateActor) selectRole(arg *pb.SelectGate, ctx actor.Context) {
	userid := arg.GetUserid()
	if rp := hubRolePid(userid); rp != nil {
		glog.Debugf("SelectGate reuse role userid=%s pid=%s", userid, rp.String())
		rsp := new(pb.SelectedGate)
		rsp.Role = rp
		rsp.Error = pb.OK
		ctx.Respond(rsp)
		return
	}
	//新玩家
	rolePid := a.spawnRole(userid)
	glog.Debugf("SelectGate spawn role userid=%s pid=%s", userid, rolePid.String())
	rsp := new(pb.SelectedGate)
	rsp.Role = rolePid
	rsp.Error = pb.OK
	ctx.Respond(rsp)
}

// 新玩家
func (a *GateActor) spawnRole(userid string) *actor.PID {
	newRole := NewRole()
	newRole.dbmsPid = a.dbmsPid
	newRole.roomPid = a.roomPid
	newRole.rolePid = a.rolePid
	newRole.loggerPid = a.loggerPid
	rolePid := newRole.initRs()
	newRole.pid = rolePid
	msg1 := &pb.ServeStart{
		Message: userid,
	}
	rolePid.Tell(msg1)
	return rolePid
}
