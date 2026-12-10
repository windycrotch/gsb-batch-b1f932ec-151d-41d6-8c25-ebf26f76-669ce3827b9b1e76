package protobuf

import (
	"github.com/kudoochui/kudos/log"
	"github.com/kudoochui/kudos/protocol/protobuf/pkg"
	"github.com/kudoochui/kudos/rpc"
	"github.com/kudoochui/kudos/service/msgService"
	"github.com/kudoochui/kudos/utils/timer"
	"reflect"
	"strings"
)

type agentHandler struct {
	agent 	*agent
	timerHandler *timer.Timer
}

func NewAgentHandler(a *agent) *agentHandler {
	return &agentHandler{agent:a}
}

func (h *agentHandler) Handle(pkgType uint32, body []byte) {
	switch pkgType {
	case uint32(pkg.EMsgType_TYPE_HEARTBEAT):
		h.handleHeartbeat(pkgType, body)
	default:
		h.handleData(pkgType, body)
	}
}

func (h *agentHandler) handleHeartbeat(pkgType uint32, body []byte) {
	buffer := pkg.Encode(uint32(pkg.EMsgType_TYPE_HEARTBEAT), nil)
	h.agent.Write(buffer)

	h.resetHeartbeatTimer()
}

// resetHeartbeatTimer (re)arms the heartbeat timeout according to the
// configured renewal window: if no heartbeat arrives within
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

func (h *agentHandler) handleData(pkgType uint32, body []byte) {
	msgId, data := pkgType, body

	msgInfo := msgService.GetMsgService().GetMsgByRouteId(msgId)
	if msgInfo == nil {
		log.Error("invalid route id")
		return
	}

	args := &rpc.Args{
		MsgId: int(msgInfo.RespId),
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
			reply := &pkg.RespResult{
				Code:    int32(pkg.EErrorCode_ERROR_ROUTE_ID),
				Msg:  err.Error(),
			}
			h.agent.WriteResponse(int(pkg.EMsgType_TYPE_COMMON_RESULT), reply)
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