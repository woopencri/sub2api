package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/tidwall/gjson"
)

type qualityFakeRepo struct {
	AccountRepository
	a      *Account
	writes int
}

func (r *qualityFakeRepo) GetByID(_ context.Context, id int64) (*Account, error) { return r.a, nil }
func (r *qualityFakeRepo) SetModelRateLimit(_ context.Context, id int64, scope string, t time.Time, reasons ...string) error {
	if id != r.a.ID || scope != QualityModel {
		panic("wrong account or scope")
	}
	r.writes++
	setAccountModelRateLimitSnapshot(r.a, scope, t, reasons[0], time.Now())
	return nil
}

func qualityAccount() *Account {
	return &Account{ID: 12, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Name: "test", Status: StatusActive, Schedulable: true, Credentials: map[string]any{"access_token": "dummy"}}
}

func TestQualityProbeEligibility(t *testing.T) {
	ctx := context.Background()
	future := time.Now().Add(time.Hour)
	past := time.Now().Add(-time.Hour)
	if !QualityEligible(ctx, qualityAccount()) {
		t.Fatal("eligible account rejected")
	}
	for name, change := range map[string]func(*Account){
		"error":    func(a *Account) { a.Status = StatusError },
		"disabled": func(a *Account) { a.Schedulable = false },
		"rate":     func(a *Account) { a.RateLimitResetAt = &future },
		"overload": func(a *Account) { a.OverloadUntil = &future },
		"temp":     func(a *Account) { a.TempUnschedulableUntil = &future },
		"expired":  func(a *Account) { a.ExpiresAt = &past },
		"mapped":   func(a *Account) { a.Credentials["model_mapping"] = map[string]any{QualityModel: QualityLuna} },
		"model":    func(a *Account) { setAccountModelRateLimitSnapshot(a, QualityModel, future, "test", time.Now()) },
	} {
		a := qualityAccount()
		change(a)
		if QualityEligible(ctx, a) {
			t.Error(name)
		}
	}
}

func TestQualityProbeCooldown(t *testing.T) {
	a := qualityAccount()
	r := &qualityFakeRepo{a: a}
	s := AccountTestService{accountRepo: r}
	ctx := context.Background()
	setAccountModelRateLimitSnapshot(a, "other", time.Now().Add(time.Hour), "abc", time.Now())
	x := s.QualityCooldown(ctx, a.ID)
	if x.State != "verified" || x.Until == nil || time.Until(*x.Until) < 23*time.Hour+59*time.Minute || time.Until(*x.Until) > 24*time.Hour || a.IsSchedulableForModel(QualityModel) || !a.IsSchedulableForModel(QualityLuna) || a.modelRateLimitReason("other") != "abc" {
		t.Fatal(x)
	}
	setAccountModelRateLimitSnapshot(a, QualityModel, time.Now().Add(48*time.Hour), "abc", time.Now())
	if s.QualityCooldown(ctx, a.ID).State != "preserved" || r.writes != 1 {
		t.Fatal("shortened cooldown")
	}
}

const qualityStream = `data: {"type":"response.output_text.delta","delta":"12 23"}

data: {"type":"response.completed","response":{"model":"gpt-6.3-astra","status":"completed"}}

`

type qualityTransport struct {
	HTTPUpstream
	calls int
	t     *testing.T
}

func (u *qualityTransport) DoWithTLS(req *http.Request, _ string, id int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	u.calls++
	b, _ := io.ReadAll(req.Body)
	if id != 12 || gjson.GetBytes(b, "model").String() != QualityModel || gjson.GetBytes(b, "input.0.content").String() != "sample" || gjson.GetBytes(b, "reasoning.effort").String() != "high" {
		u.t.Fatal("incorrect payload")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(qualityStream))}, nil
}

func TestQualityProbeSingleAccount(t *testing.T) {
	a := qualityAccount()
	r := &qualityFakeRepo{a: a}
	u := &qualityTransport{t: t}
	s := AccountTestService{accountRepo: r, httpUpstream: u, openaiGatewayService: &OpenAIGatewayService{concurrencyService: &ConcurrencyService{}}}
	ctx := context.Background()
	x := s.QualityProbe(ctx, a.ID, "sample", "high")
	if x.State != "ok" || x.Text != "12 23" || x.ResponseModel != QualityModel || u.calls != 1 {
		t.Fatal(x)
	}
	a.Schedulable = false
	if s.QualityProbe(ctx, a.ID, "sample", "high").State != "skipped" || u.calls != 1 {
		t.Fatal("sent to inactive account")
	}
}

func TestQualityProbeIncomplete(t *testing.T) {
	for _, body := range []string{"data: [DONE]\n", `data: {"type":"response.failed"}`, `data: {"type":"response.output_text.delta","delta":"1"}`, strings.Repeat("a", 600000) + qualityStream} {
		if _, _, err := readQualityStream(strings.NewReader(body)); err == nil {
			t.Fatal("accepted invalid stream")
		}
	}
}
