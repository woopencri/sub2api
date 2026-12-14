package admin

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/gin-gonic/gin"
)

func TestQualityProbeRefusesScopedAndInvalid(t *testing.T) {
	h := &AccountHandler{}
	for _, tc := range []struct {
		body       string
		restricted bool
		expected   int
	}{{`{}`, false, 400}, {`{"model":"other","prompt":"abc"}`, false, 400}, {`{"model":"gpt-6.3-astra","prompt":"abc"}`, true, 403}} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: "42"}}
		ctx := context.Background()
		if tc.restricted {
			ctx = adminaccess.WithPrincipal(ctx, &adminaccess.Principal{})
		}
		c.Request = httptest.NewRequest("POST", "/", strings.NewReader(tc.body)).WithContext(ctx)
		h.QualityProbe(c)
		if w.Code != tc.expected {
			t.Fatal(w.Code)
		}
	}
}

func TestQualityProbeCooldownRequiresAccountScope(t *testing.T) {
	h := &AccountHandler{}
	for _, scope := range []string{`,"cooldown_seconds":1800`, `,"scope":"model","cooldown_seconds":1800`, `,"scope":"account"`, `,"scope":"account","cooldown_seconds":0`} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: "42"}}
		c.Request = httptest.NewRequest("POST", "/", strings.NewReader(`{"model":"gpt-6.3-astra","prediction":"gpt-5.6-luna"`+scope+`}`))
		h.QualityCooldown(c)
		if w.Code != 400 {
			t.Fatal(w.Code)
		}
	}
}
