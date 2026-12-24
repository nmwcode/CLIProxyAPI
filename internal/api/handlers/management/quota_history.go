package management

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/quotahistory"
)

// GetQuotaHistory returns recorded quota samples at or after the optional
// "since" query parameter (Unix seconds).
func (h *Handler) GetQuotaHistory(c *gin.Context) {
	var since int64
	if raw := c.Query("since"); raw != "" {
		parsed, errParse := strconv.ParseInt(raw, 10, 64)
		if errParse != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "since must be Unix seconds"})
			return
		}
		since = parsed
	}
	c.JSON(http.StatusOK, gin.H{"samples": quotahistory.Default.Since(time.Unix(since, 0))})
}
