package sessionService

import (
	"github.com/kudoochui/kudos/rpc"
	"github.com/kudoochui/kudos/service/rpcClientService"
	"sync"
)

var service *SessionService
var once sync.Once

func GetSessionService() *SessionService {
	once.Do(func() {
		service = &SessionService{
		}
	})
	return service
}

type SessionService struct {

}

func (s *SessionService) KickBySid(nodeId string, sid int64, reason string) {
	args := &rpc.Args{
		MsgReq: reason,
	}
	reply := &rpc.Reply{}
	session := rpc.NewSessionFromRpc(nodeId, sid, 0)
	rpcClientService.GetRpcClientService().Call(nodeId+".SessionRemote.KickBySid", session, args, reply)
}