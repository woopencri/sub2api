package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type qualityCandidateService struct{ service.AdminService }

func (*qualityCandidateService) ListAccounts(_ context.Context, page, size int, platform, kind, status, search string, group int64, privacy, sort, order string) ([]service.Account, int64, error) {
	return []service.Account{{ID: 42, Name: "eligible", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true}}, 1, nil
}

func TestQualityProbeCandidatesRoute(t *testing.T) {
	router := gin.New()
	accounts := adminhandler.NewAccountHandler(&qualityCandidateService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	registerAccountRoutes(router.Group("/api/v1/admin"), &handler.Handlers{Admin: &handler.AdminHandlers{Account: accounts}}, func(c *gin.Context) { c.Next() })
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/quality-candidates?page=1&page_size=100&group=0", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	data := gjson.GetBytes(w.Body.Bytes(), "data")
	require.Equal(t, int64(2), data.Get("protocol").Int())
	require.Equal(t, "account", data.Get("cooldown_scope").String())
	require.Equal(t, int64(42), data.Get("items.0.id").Int())
}
