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
