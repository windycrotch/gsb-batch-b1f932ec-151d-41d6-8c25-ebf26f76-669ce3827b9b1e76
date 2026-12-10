package gateway

import (
	"github.com/joyparty/gokit"
	"github.com/oklog/ulid/v2"
)

// 有状态路由表
//
// 路由以账号ID（Session.ID）为键，每个账号下按服务代码记录当前命中的
// 有状态节点。同一账号重连（同一网关内的新会话或跨网关切换）后，
// 路由随账号生命周期迁移；只有会话世代（incarnation）确认失效后，
// 延迟清理才会回收对应账号的路由。
type stateTable struct {
	// sessionID => serviceCode => nodeID
	routes *gokit.MapOf[string, *gokit.MapOf[int32, ulid.ULID]]
}

func newStateTable() *stateTable {
	return &stateTable{
		routes: gokit.NewMapOf[string, *gokit.MapOf[int32, ulid.ULID]](),
	}
}

func (st *stateTable) Find(sessID string, serviceCode int32) (nodeID ulid.ULID, ok bool) {
	if nodes, ok := st.routes.Load(sessID); ok {
		return nodes.Load(serviceCode)
	}

	return
}

func (st *stateTable) Store(sessID string, serviceCode int32, nodeID ulid.ULID) {
	nodes, ok := st.routes.Load(sessID)
	if !ok {
		nodes, _ = st.routes.LoadOrStore(sessID, gokit.NewMapOf[int32, ulid.ULID]())
	}
	nodes.Store(serviceCode, nodeID)
}

func (st *stateTable) Remove(sessID string, serviceCode int32) {
	if nodes, ok := st.routes.Load(sessID); ok {
		nodes.Delete(serviceCode)
	}
}

// CleanSession 清除指定账号的全部路由记录
func (st *stateTable) CleanSession(sessID string) {
	st.routes.Delete(sessID)
}

// CleanAll 清除全部路由记录，用于网关关停
func (st *stateTable) CleanAll() {
	st.routes.Range(func(sessID string, _ *gokit.MapOf[int32, ulid.ULID]) bool {
		st.routes.Delete(sessID)
		return true
	})
}

// CleanNode 删除所有指向指定节点的路由。
//
// 一个账号可能有多个有状态服务路由到同一节点，因此需要遍历
// 该账号下的全部 serviceCode，而不能在命中第一条后停止。
func (st *stateTable) CleanNode(nodeID ulid.ULID) {
	st.routes.Range(func(sessID string, nodes *gokit.MapOf[int32, ulid.ULID]) bool {
		nodes.Range(func(serviceCode int32, id ulid.ULID) bool {
			if nodeID.Compare(id) == 0 {
				nodes.Delete(serviceCode)
			}
			return true
		})
		return true
	})
}

// ReplaceNode 把所有指向 oldID 的路由替换为 newID，
// 同样需要覆盖一个账号下的全部服务路由。
func (st *stateTable) ReplaceNode(oldID, newID ulid.ULID) {
	st.routes.Range(func(sessID string, nodes *gokit.MapOf[int32, ulid.ULID]) bool {
		nodes.Range(func(serviceCode int32, nodeID ulid.ULID) bool {
			if nodeID.Compare(oldID) == 0 {
				nodes.Store(serviceCode, newID)
			}
			return true
		})
		return true
	})
}
