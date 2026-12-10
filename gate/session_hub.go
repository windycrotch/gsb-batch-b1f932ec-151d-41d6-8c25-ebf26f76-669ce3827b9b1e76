package main

import (
	"time"

	"gohappy/gate/session"
	"gohappy/glog"
	"gohappy/pb"

	"github.com/AsynkronIT/protoactor-go/actor"
)

// offlineCacheTTL 与历史“30s 钟摆 × 10 次”的离线缓存时长保持一致（5 分钟）。
const offlineCacheTTL = 5 * time.Minute

// shutdownDrainBudget 是关停时等待角色/连接收尾的有界时间，
// 加上监听关闭与 GateActor 停止，整体关停流程显著小于 15s 预算。
const shutdownDrainBudget = 2 * time.Second

// gateReapInterval 是 GateActor 扫描离线缓存到期的周期。
const gateReapInterval = time.Second

// sessionHub 是本网关“账号 -> 唯一有效会话”的权威状态机。
// 登录接管、断线迁移、缓存到期、关停都经过它；测试可替换为自定义实例。
var sessionHub = session.NewManager(session.Options{OfflineTTL: offlineCacheTTL})

// kickOldSession 投递给旧连接的 WS actor：执行有序踢人并关闭本连接。
type kickOldSession struct {
	Account     string
	OldGen      uint64
	Reason      int32
	CommittedAt time.Time
}

// roleDisconnected 由旧连接清理路径在 hub.Detach 成功后投递给角色进程，
// 携带断开连接的世代令牌。
type roleDisconnected struct {
	Account string
	Gen     uint64
	ConnID  uint64
}

// sessionSuperseded 新登录接管时投递给账号角色进程，触发旧会话业务收尾；
// 角色进程本身保留给新连接复用。
type sessionSuperseded struct {
	Account   string
	OldGen    uint64
	OldConnID uint64
}

// sessionBind 在新连接 LoginSuccess 之后投递给角色进程，绑定当前
// 连接的世代令牌（用于后续断开事件的围栏校验）。
type sessionBind struct {
	Account string
	Gen     uint64
	ConnID  uint64
	WsPid   *actor.PID
}

// hubEvictOld 执行 Attach 返回的旧连接驱逐指令：
// 先让旧 WS actor 有序下发 SLoginOut 并关闭 socket，
// 再通知同一账号的角色进程做旧会话业务收尾。
// 两条消息都携带旧世代，迟到/乱序的清理事件无法影响新会话。
func hubEvictOld(ev *session.Eviction) {
	if ev == nil {
		return
	}
	oldWS, ok := ev.OldConn.(*WSConn)
	if !ok || oldWS == nil {
		ev.OldConn.Close()
		return
	}
	glog.Infof("session takeover evict old conn account=%s oldGen=%d conn=%d",
		ev.Account, ev.OldGen, ev.OldConnID)

	// 1) 旧连接：有序踢人 + 关闭（关闭耗时由 writePump 回填直方图）。
	oldWS.pid.Tell(&kickOldSession{
		Account:     ev.Account,
		OldGen:      ev.OldGen,
		Reason:      int32(pb.LOGOUT_TYPE4), // 别处登录
		CommittedAt: ev.CommittedAt,
	})

	// 2) 角色进程：旧牌桌/数据/日志收尾（不停止角色，新连接复用）。
	if oldWS.rsPid != nil {
		oldWS.rsPid.Tell(&sessionSuperseded{
			Account:   ev.Account,
			OldGen:    ev.OldGen,
			OldConnID: ev.OldConnID,
		})
	}
}

// hubRolePid 从会话表读取账号当前角色进程 PID（在线或离线缓存中均可能存在）。
func hubRolePid(userid string) *actor.PID {
	e, ok := sessionHub.Get(userid)
	if !ok {
		return nil
	}
	rp, _ := e.Role.(*actor.PID)
	return rp
}

// hubOnlineRolePid 仅当账号当前在线（有活动连接）时返回角色进程 PID。
func hubOnlineRolePid(userid string) *actor.PID {
	e, ok := sessionHub.Get(userid)
	if !ok || e.Phase != session.PhaseOnline {
		return nil
	}
	rp, _ := e.Role.(*actor.PID)
	return rp
}

// hubBroadcastOnline 向所有在线账号的角色进程广播消息。
func hubBroadcastOnline(msg interface{}) {
	for _, e := range sessionHub.Snapshot() {
		if e.Phase != session.PhaseOnline {
			continue
		}
		if rp, ok := e.Role.(*actor.PID); ok && rp != nil {
			rp.Tell(msg)
		}
	}
}

// handleKick 由旧连接自己的 WS actor 执行。
func (ws *WSConn) handleKick(k *kickOldSession, ctx actor.Context) {
	// 双保险：消息虽直投本连接，仍校验世代，防止任何重投/错投。
	if k.OldGen != 0 && ws.gen != k.OldGen {
		glog.Warningf("kick generation mismatch conn=%d wsGen=%d kickGen=%d",
			ws.id, ws.gen, k.OldGen)
		return
	}
	glog.Infof("ws kick close account=%s conn=%d gen=%d reason=%d",
		k.Account, ws.id, ws.gen, k.Reason)
	ws.online = false
	// kickClose 把踢人帧和关闭哨兵按 FIFO 放入 writePump；
	// 关闭完成时由 writePump 记录接管→关闭延迟样本。
	ws.kickClose(k.Reason, k.CommittedAt)
	// WS actor 自身停止；socket 关闭由 writePump 哨兵完成，
	// ServeHTTP 清理路径的迟到 Detach 会被 hub 围栏忽略。
	ctx.Self().Stop()
}
