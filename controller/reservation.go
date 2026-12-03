package controller

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
)

const maxReservationEventsPerBatch = 1000

// ReservationEvents 接收外部预约调度器推送的事件。鉴权与权限由路由层的
// AdminAuth + ChannelSensitiveWrite 完成，调用方使用 robot admin 的 PAT。
func ReservationEvents(c *gin.Context) {
	var batch struct {
		BatchId string                   `json:"batchId"`
		Events  []model.ReservationEvent `json:"events"`
	}
	if err := common.DecodeJson(c.Request.Body, &batch); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "invalid request body: " + err.Error()})
		return
	}
	if len(batch.Events) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "events is required"})
		return
	}
	if len(batch.Events) > maxReservationEventsPerBatch {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "too many events in one batch"})
		return
	}

	results, err := model.ApplyReservationEvents(batch.Events)
	if err != nil {
		common.SysError("failed to apply reservation events: " + err.Error())
		// 5xx 让调用方重试整批；eventId 保证已应用的事件幂等。
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": results})
}

func ReservationStatus(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"success": true, "data": model.ReservationStatus()})
}
