package handlers

import (
	"net"
	"net/http"
	"net/netip"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/appstate"
)

// AdminCancelActiveRequest 中断一个正在转发的请求。ID 已失效时什么都不做，因为
// 控制台手里的快照可能落后一个轮询周期。
func AdminCancelActiveRequest(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if id <= 0 {
			apperr.WriteError(w, apperr.BadRequest("id must be positive"))
			return
		}

		// 实时流里的行可能比请求晚一个轮询间隔才消失，所以取消已结束的 ID 是幂
		// 等的，什么都不做。
		state.ActiveRequests.Cancel(id)
		w.WriteHeader(http.StatusNoContent)
	}
}

// ActiveCount 返回正在转发的请求数，部署脚本据此等到空闲时再换容器。
//
// 只答复本机的调用方（部署脚本在容器内查询），其他人一律得到 404。同一台主机
// 上的反向代理也会算作本机，经它泄露的只是一个数字。
func ActiveCount(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !fromLoopback(r) {
			http.NotFound(w, r)
			return
		}
		apperr.WriteJSON(w, http.StatusOK, map[string]int{"active": state.ActiveRequests.Len()})
	}
}

// fromLoopback 判断连接本身是否来自本机。不看转发类请求头，因为任何调用方都能
// 自己写。
func fromLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Unmap().IsLoopback()
}
