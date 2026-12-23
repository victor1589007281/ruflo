package sessionapi

import (
	"net/http"
)

// RCHost 是 sessionapi.Host 的可选扩展（仿 WorkersHost 模式，不进入 Host 接口
// 以免破坏既有 Host 假实现与测试桩）。
//
// 挂载路径：handleSessionItem 的 switch sub[0] 中 case "rc":
//   - sessionID = URL 中的 {id}；
//   - sub 为 sessionID 之后、去掉 "rc" 之后的剩余段，例如
//     POST /api/sessions/s1/rc/messages → sessionID="s1", sub=[]string{"messages"}，
//     GET  /api/sessions/s1/rc/events  → sessionID="s1", sub=[]string{"events"}，
//     GET  /api/sessions/s1/rc        → sessionID="s1", sub=[]string{}。
//
// 不新注册 http.ServeMux pattern（"/api/sessions/" 前缀已由 Mount 独占注册）。
type RCHost interface {
	HandleRC(w http.ResponseWriter, r *http.Request, sessionID string, sub []string)
}
