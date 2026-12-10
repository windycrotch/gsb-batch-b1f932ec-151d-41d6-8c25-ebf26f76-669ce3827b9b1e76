package main

import (
	"gohappy/glog"
	"gohappy/pb"

	"github.com/AsynkronIT/protoactor-go/actor"
)

// 本文件实现会话世代围栏在 RoleActor（账号角色进程）侧的处理：
// 新连接绑定令牌、当前连接断线收尾、被新登录接管时的旧会话业务收尾。
// 所有事件都携带 (Gen, ConnID)，与 RoleActor 当前绑定不一致时一律忽略，
// 从机制上保证旧连接的关闭过程不可能误踢新会话。

// handleSessionBind 绑定新 WS 连接的世代令牌（在 LoginSuccess 之后到达）。
func (rs *RoleActor) handleSessionBind(b *sessionBind) {
	rs.wsGen = b.Gen
	rs.wsConnID = b.ConnID
	if b.WsPid != nil {
		rs.wsPid = b.WsPid
	}
	glog.Debugf("role bind session user=%s gen=%d conn=%d ws=%s",
		rs.User.GetUserid(), b.Gen, b.ConnID, b.WsPid.String())
}

// handleRoleDisconnected 处理当前绑定连接的真实断开。
func (rs *RoleActor) handleRoleDisconnected(d *roleDisconnected, ctx actor.Context) {
	if rs.wsGen != d.Gen || rs.wsConnID != d.ConnID {
		glog.Infof("role disconnect fenced: binding gen=%d conn=%d, event gen=%d conn=%d",
			rs.wsGen, rs.wsConnID, d.Gen, d.ConnID)
		return
	}
	if !rs.online {
		// 已被“别处登录/接管”收尾过，避免重复离线处理与重复日志。
		return
	}
	rs.runOffline(ctx, int32(pb.LOGOUT_TYPE1)) // 正常断线
}

// handleSessionSuperseded 处理同网关新登录接管：旧会话做业务收尾，
// 角色进程保留给新连接复用（不 StopRs）。
func (rs *RoleActor) handleSessionSuperseded(k *sessionSuperseded, ctx actor.Context) {
	if rs.wsGen != k.OldGen || rs.wsConnID != k.OldConnID {
		glog.Infof("role superseded fenced: binding gen=%d conn=%d, kick gen=%d conn=%d",
			rs.wsGen, rs.wsConnID, k.OldGen, k.OldConnID)
		return
	}
	glog.Infof("role session superseded account=%s gen=%d", k.Account, k.OldGen)
	rs.wrapUpForTakeover()
}

// runOffline 执行连接断开后的角色离线收尾（与历史 rs.stop 行为等价）：
// 关闭旧 WS 引用、离开牌桌、回存数据、写登出日志，并通知 GateActor。
// 正式的下游 Logout（结算）由 GateActor 在离线缓存到期/关停时
// 按 session.Manager 的唯一事件发送，这里不直接发下游，避免重复结算。
func (rs *RoleActor) runOffline(ctx actor.Context, eventType int32) {
	glog.Infof("rs runOffline: %v event=%d", ctx.Self().String(), eventType)
	if rs.User != nil {
		rs.CloseWs()
		rs.leaveDesk()
		rs.syncUser()
		if rs.loggerPid != nil {
			rs.loggerPid.Tell(&pb.LogLogout{
				Userid: rs.User.Userid,
				Event:  eventType,
			})
		}
		if nodePid != nil {
			nodePid.Tell(&pb.Logout{
				Sender: ctx.Self(),
				Userid: rs.User.Userid,
			})
		}
	}
	rs.online = false
	rs.wsGen = 0
	rs.wsConnID = 0
}

// wrapUpForTakeover 处理被新登录接管的旧会话业务收尾。
// 旧 WS 的踢人帧与 socket 关闭由 sessionHub 驱逐路径直接完成，
// 这里只做牌桌/数据/日志收尾并解除旧 WS 引用；
// 新连接的 LoginSuccess + sessionBind 会重新绑定本角色。
func (rs *RoleActor) wrapUpForTakeover() {
	if rs.User != nil {
		rs.leaveDesk()
		rs.syncUser()
		if rs.loggerPid != nil {
			rs.loggerPid.Tell(&pb.LogLogout{
				Userid: rs.User.Userid,
				Event:  int32(pb.LOGOUT_TYPE4), // 别处登录
			})
		}
	}
	rs.wsPid = nil
	rs.online = false
	rs.wsGen = 0
	rs.wsConnID = 0
}
