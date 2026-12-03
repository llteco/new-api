package controller

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
)

const maxDstackEventsPerBatch = 1000

// DstackEvents 接收 dstack-portal 推送的预约事件。鉴权与权限由路由层的
// AdminAuth + ChannelSensitiveWrite 完成，dstack 使用 robot admin 的 PAT。
func DstackEvents(c *gin.Context) {
	var batch struct {
		BatchId string              `json:"batchId"`
		Events  []model.DstackEvent `json:"events"`
	}
	if err := common.DecodeJson(c.Request.Body, &batch); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "invalid request body: " + err.Error()})
		return
	}
	if len(batch.Events) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "events is required"})
		return
	}
	if len(batch.Events) > maxDstackEventsPerBatch {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "too many events in one batch"})
		return
	}

	results, err := model.ApplyDstackEvents(batch.Events)
	if err != nil {
		common.SysError("failed to apply dstack events: " + err.Error())
		// 5xx 让 dstack 重试整批；eventId 保证已应用的事件幂等。
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": results})
}

func DstackStatus(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"success": true, "data": model.DstackStatus()})
}
