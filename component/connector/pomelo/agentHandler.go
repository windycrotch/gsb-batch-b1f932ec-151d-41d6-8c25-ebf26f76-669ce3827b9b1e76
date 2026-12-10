package pomelo

import (
	"bytes"
	"encoding/json"
	"github.com/kudoochui/kudos/log"
	"github.com/kudoochui/kudos/protocol/pomelo/message"
	"github.com/kudoochui/kudos/protocol/pomelo/pkg"
	"github.com/kudoochui/kudos/rpc"
	"github.com/kudoochui/kudos/service/msgService"
	"github.com/kudoochui/kudos/utils/timer"
	"reflect"
	"strings"
	"time"
)

const (
	CODE_OK = 200
	CODE_USE_ERROR = 500
	CODE_OLD_CLIENT = 501
)

type agentHandler struct {
	agent 	*agent
	timerHandler *timer.Timer
}

func NewAgentHandler(a *agent) *agentHandler {
	return &agentHandler{agent:a}
}

func (h *agentHandler) Handle(buffer *bytes.Buffer) {
	pkgType, body := pkg.Decode(buffer.Bytes())
 	switch pkgType {
	case pkg.TYPE_HANDSHAKE:
		h.handleHandshake(pkgType, body)
	case pkg.TYPE_HANDSHAKE_ACK:
		h.handleHandshakeAck(pkgType, body)
	case pkg.TYPE_HEARTBEAT:
		h.handleHeartbeat(pkgType, body)
	case pkg.TYPE_DATA:
		h.handleData(pkgType, body)
	}
}

func (h *agentHandler) handleHandshake(pkgType int, body []byte) {
	var message map[string]json.RawMessage
	err := json.Unmarshal(body, &message)
	if err != nil {
		log.Error("handshake decode error: %v", err)
		h.processError(CODE_USE_ERROR)
		return
	}

	if message["sys"] == nil {
		h.processError(CODE_USE_ERROR)
		return
	}

	// A handshake carries the player identity (sys.uid / user.uid). When the
	// same player handshakes again on a new connection, the stale connection
	// must be terminated explicitly and yield the session so pushes reach the
	// new connection.
	if uid, ok := handshakeUid(message); ok {
		h.takeoverUserSession(uid)
	}

	sys := make(map[string]interface{})
	res := make(map[string]interface{})
	res["code"] = CODE_OK
	res["sys"] = sys
	sys["heartbeat"] = h.agent.connector.opts.HeartbeatTimeout / time.Second
	sys["useDict"] = true
	sys["dict"] = msgService.GetMsgService().GetMsgMap()

	bin,_ := json.Marshal(res)
	buffer := pkg.Encode(pkg.TYPE_HANDSHAKE, bin)
	h.agent.Write(buffer)

	// Arm the heartbeat window right after the handshake: a client that
	// never sends an ack/heartbeat is disconnected once the configured
	// renewal window elapses.
	h.resetHeartbeatTimer()
}

// handshakeUid extracts the player identity from the handshake payload.
// It looks for "uid"/"userId" in both the "sys" and "user" sections and
// accepts JSON numbers as well as strings.
func handshakeUid(message map[string]json.RawMessage) (int64, bool) {
	for _, section := range []string{"sys", "user"} {
		raw := message[section]
		if raw == nil {
			continue
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			continue
		}
		for _, key := range []string{"uid", "userId"} {
			if v, ok := m[key]; ok {
				if uid, ok := toInt64(v); ok && uid != 0 {
					return uid, true
				}
			}
		}
	}
	return 0, false
}

func toInt64(raw json.RawMessage) (int64, bool) {
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		var n2 int64
		if err := json.Unmarshal(json.RawMessage(s), &n2); err == nil {
			return n2, true
		}
	}
	return 0, false
}

// takeoverUserSession binds the player identity to this connection and kicks
// the stale connection (if any) so it releases the session.
func (h *agentHandler) takeoverUserSession(uid int64) {
	h.agent.session.SetUserId(uid)
	if old, replaced := h.agent.connector.sessions.BindUser(uid, h.agent); replaced {
		log.Info("user %d re-handshaked, kick the stale connection", uid)
		old.KickMessage("duplicate login")
		old.Close()
	}
}

func (h *agentHandler) handleHandshakeAck(pkgType int, body []byte) {
	h.handleHeartbeat(pkgType, body)
}

func (h *agentHandler) handleHeartbeat(pkgType int, body []byte) {
	buffer := pkg.Encode(pkg.TYPE_HEARTBEAT, nil)
	h.agent.Write(buffer)

	h.resetHeartbeatTimer()
}

// resetHeartbeatTimer (re)arms the heartbeat timeout according to the
// configured renewal window: if no heartbeat/ack arrives within
// 2*HeartbeatTimeout the connection is closed, which in turn releases the
// session and decrements the session counter.
func (h *agentHandler) resetHeartbeatTimer() {
	if h.timerHandler != nil {
		h.agent.connector.timers.ClearTimeout(h.timerHandler)
		h.timerHandler = nil
	}

	timeout := 2 * h.agent.connector.opts.HeartbeatTimeout
	if timeout <= 0 {
		return
	}

	//heartbeat timeout close the socket
	h.timerHandler = h.agent.connector.timers.AfterFunc(timeout, func() {
		log.Debug("heart beat overtime")
		h.agent.Close()
	})
}

func (h *agentHandler) handleData(pkgType int, body []byte) {
	msgId, msgType, route, data := message.Decode(body)
	//_ = msgId
	_ = msgType

	msgInfo := msgService.GetMsgService().GetMsgByRouteId(uint32(route))
	if msgInfo == nil {
		log.Error("invalid route id")
		return
	}

	args := &rpc.Args{
		MsgId: msgId,
		MsgReq:  data,
	}

	msgResp := reflect.New(msgInfo.MsgRespType.Elem()).Interface()
	rr := strings.Split(msgInfo.Route, ".")
	if len(rr) < 3 {
		log.Error("route format error")
		return
	}
	nodeName := rr[0]
	servicePath := rr[1]
	serviceName := rr[2]

	if h.agent.connector.customerRoute != nil {
		var err error
		servicePath, err = h.agent.connector.customerRoute(h.agent.session, servicePath, serviceName)
		if err != nil {
			log.Error("customer route error: %v", err)
			reply := &rpc.Reply{
				Code:    CODE_USE_ERROR,
				ErrMsg:  err.Error(),
			}
			h.agent.WriteResponse(msgId, reply)
			return
		}
	}
	if h.agent.connector.handlerFilter != nil {
		h.agent.connector.handlerFilter.Before(servicePath+"."+serviceName, args)
	}
	if h.agent.connector.proxy == nil {
		log.Error("proxy component is not configured, drop message")
		return
	}
	h.agent.connector.proxy.Go(nodeName, servicePath, serviceName, h.agent.session, args, msgResp, h.agent.chanRet)
	//rpcClientService.GetRpcClientService().Go(nodeName, servicePath, serviceName, h.agent.session, args, msgResp, h.agent.chanRet)
}

func (h *agentHandler) processError(code int){
	r := make(map[string]int)
	r["code"] = code
	bin,_ := json.Marshal(r)
	buffer := pkg.Encode(pkg.TYPE_HANDSHAKE, bin)
	h.agent.Write(buffer)
}