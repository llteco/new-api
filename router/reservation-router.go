package router

import (
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/service/authz"

	"github.com/gin-gonic/gin"
)

// registerReservationRoutes 挂载模型预约内部同步接口。只接受 robot admin 的 PAT，
// 不走 OIDC；ChannelSensitiveWrite 覆盖创建渠道、更新 key/base_url 和授权事件。
func registerReservationRoutes(apiRouter *gin.RouterGroup) {
	reservationRoute := apiRouter.Group("/internal/model-reservations")
	reservationRoute.Use(middleware.AdminAuth())
	{
		reservationRoute.POST("/events", middleware.RequirePermission(authz.ChannelSensitiveWrite), controller.ReservationEvents)
		reservationRoute.GET("/status", middleware.RequirePermission(authz.ChannelRead), controller.ReservationStatus)
	}
}
