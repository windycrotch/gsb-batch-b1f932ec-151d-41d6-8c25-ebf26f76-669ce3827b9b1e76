package gateway

import (
	"github.com/joyparty/nodehub/cluster"
	"github.com/oklog/ulid/v2"
	"google.golang.org/grpc"
)

// NodeRouter 网关转发有状态/无状态请求时依赖的节点发现与连接能力。
//
// *cluster.Registry 天然实现该接口。将其抽象为接口后，网关的路由
// 决策可以在测试中使用替身，而不必依赖 etcd 与真实的服务注册中心。
type NodeRouter interface {
	// GetGRPCDesc 获取服务描述
	GetGRPCDesc(serviceCode int32) (cluster.GRPCServiceDesc, bool)

	// AllocGRPCNode 按负载均衡策略为会话分配一个可接受新请求的节点
	AllocGRPCNode(serviceCode int32, sess cluster.Session) (nodeID ulid.ULID, err error)

	// GetGRPCConn 获取指定节点的 gRPC 连接；节点下线或不存在时返回错误
	GetGRPCConn(nodeID ulid.ULID) (conn *grpc.ClientConn, err error)
}

// router 返回当前使用的节点路由实现：优先使用显式注入的 Router，
// 否则使用生产环境的服务注册中心。
func (p *Proxy) router() NodeRouter {
	if p.opts.Router != nil {
		return p.opts.Router
	}
	return p.opts.Registry
}
