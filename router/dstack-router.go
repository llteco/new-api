package router

import (
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/service/authz"

	"github.com/gin-gonic/gin"
)

// registerDstackRoutes 挂载 dstack 内部同步接口。只接受 robot admin 的 PAT，
// 不走 OIDC；ChannelSensitiveWrite 覆盖创建渠道、更新 key/base_url 和授权事件。
func registerDstackRoutes(apiRouter *gin.RouterGroup) {
	dstackRoute := apiRouter.Group("/internal/dstack")
	dstackRoute.Use(middleware.AdminAuth())
	{
		dstackRoute.POST("/events", middleware.RequirePermission(authz.ChannelSensitiveWrite), controller.DstackEvents)
		dstackRoute.GET("/status", middleware.RequirePermission(authz.ChannelRead), controller.DstackStatus)
	}
}
