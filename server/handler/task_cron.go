package handler

import (
	"time"

	panelcron "daidai-panel/pkg/cron"
	"daidai-panel/pkg/response"

	"github.com/gin-gonic/gin"
)

func (h *TaskHandler) CronParse(c *gin.Context) {
	var req struct {
		Expression string `json:"expression" binding:"required"`
		// 可选：要预览的执行次数。不传或 ≤0 按 5 个（老前端和 APP 不带这个字段，行为不变）；
		// 「预览更多」最多给 100 个，超出按 100 截断，避免一次推算太多
		Count int `json:"count"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "请求参数错误")
		return
	}

	result := panelcron.Parse(req.Expression)
	if !result.Valid {
		response.Success(c, gin.H{
			"is_valid": false,
			"error":    result.Error,
		})
		return
	}

	count := req.Count
	if count <= 0 {
		count = 5
	} else if count > 100 {
		count = 100
	}
	// 低频表达式（如 2 月 29 日）凑不满 count 个时，NextRunTimes 会在 Next 返回零值时提前停，返回的条数可能更少
	nextTimes := panelcron.NextRunTimes(req.Expression, count)
	timeStrs := make([]string, len(nextTimes))
	for i, nextTime := range nextTimes {
		timeStrs[i] = nextTime.Format(time.RFC3339)
	}

	format := "标准格式 (5位)"
	if result.HasSecond {
		format = "扩展格式 (6位含秒)"
	}

	response.Success(c, gin.H{
		"is_valid":       true,
		"description":    result.Description,
		"next_run_times": timeStrs,
		"format":         format,
	})
}

func (h *TaskHandler) CronTemplates(c *gin.Context) {
	response.Success(c, panelcron.GetTemplates())
}
