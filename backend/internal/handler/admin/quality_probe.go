package admin

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

func allowQuality(c *gin.Context) bool {
	if adminaccess.RestrictedFromContext(c.Request.Context()) != nil {
		response.Error(c, 403, "full administrator required")
		return false
	}
	c.Header("Cache-Control", "no-store")
	return true
}

func (h *AccountHandler) QualityCandidates(c *gin.Context) {
	if !allowQuality(c) {
		return
	}
	page, size := response.ParsePagination(c)
	if size > 100 {
		size = 100
	}
	group, err := strconv.ParseInt(c.DefaultQuery("group", "0"), 10, 64)
	if err != nil || group < 0 {
		response.BadRequest(c, "invalid group")
		return
	}
	ctx := c.Request.Context()
	accounts, total, err := h.adminService.ListAccounts(ctx, page, size, service.PlatformOpenAI, "", service.StatusActive, "", group, "", "id", "asc")
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	items := make([]gin.H, 0, len(accounts))
	for i := range accounts {
		a := &accounts[i]
		if service.QualityEligible(ctx, a) {
			items = append(items, gin.H{"id": a.ID, "name": a.Name})
		}
	}
	// Pagination follows the unfiltered pages so even empty intermediate pages are traversable.
	response.Success(c, gin.H{"protocol": 2, "cooldown_scope": service.TempUnschedScopeAccount, "model": service.QualityModel, "items": items, "more": int64(page*size) < total})
}

func (h *AccountHandler) QualityProbe(c *gin.Context) {
	if !allowQuality(c) {
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	var in struct {
		Prompt string `json:"prompt"`
		Model  string `json:"model"`
		Effort string `json:"effort" binding:"omitempty,oneof=none minimal low medium high xhigh"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16384)
	if err != nil || id <= 0 || c.ShouldBindJSON(&in) != nil || in.Model != service.QualityModel || strings.TrimSpace(in.Prompt) == "" || len(in.Prompt) > 8192 {
		response.BadRequest(c, "invalid quality probe")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 180*time.Second)
	defer cancel()
	response.Success(c, h.accountTestService.QualityProbe(ctx, id, in.Prompt, in.Effort))
}

func (h *AccountHandler) QualityCooldown(c *gin.Context) {
	if !allowQuality(c) {
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	var in struct {
		Model      string `json:"model"`
		Prediction string `json:"prediction"`
		Scope      string `json:"scope"`
		Seconds    int64  `json:"cooldown_seconds"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1024)
	if err != nil || id <= 0 || c.ShouldBindJSON(&in) != nil || in.Model != service.QualityModel || in.Prediction != service.QualityLuna || in.Scope != service.TempUnschedScopeAccount || !service.ValidQualityCooldown(in.Seconds) {
		response.BadRequest(c, "invalid quality cooldown")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	response.Success(c, h.accountTestService.QualityCooldown(ctx, id, in.Seconds))
}
