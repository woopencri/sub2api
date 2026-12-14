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
	a         *Account
	writes    int
	noPersist bool
}

func (r *qualityFakeRepo) GetByID(_ context.Context, id int64) (*Account, error) { return r.a, nil }
func (r *qualityFakeRepo) SetTempUnschedulable(_ context.Context, id int64, until time.Time, reason string) error {
	if id != r.a.ID {
		panic("wrong account")
	}
	r.writes++
	if !r.noPersist {
		r.a.TempUnschedulableUntil = &until
		r.a.TempUnschedulableReason = reason
	}
	return nil
}

type qualityCache struct {
	TempUnschedCache
	id    int64
	state *TempUnschedState
}

func (c *qualityCache) SetTempUnsched(_ context.Context, id int64, state *TempUnschedState) error {
	c.id = id
	c.state = state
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
	cache := &qualityCache{}
	gateway := &OpenAIGatewayService{rateLimitService: &RateLimitService{tempUnschedCache: cache}}
	s := AccountTestService{accountRepo: r, openaiGatewayService: gateway}
	ctx := context.Background()
	setAccountModelRateLimitSnapshot(a, "other", time.Now().Add(48*time.Hour), "abc", time.Now())
	shorter := time.Now().Add(time.Hour)
	a.TempUnschedulableUntil = &shorter
	x := s.QualityCooldown(ctx, a.ID, 86400)
	if x.State != "verified" || x.Scope != TempUnschedScopeAccount || x.Until == nil || time.Until(*x.Until) < 23*time.Hour+59*time.Minute || time.Until(*x.Until) > 24*time.Hour {
		t.Fatal(x)
	}
	if a.IsSchedulable() || a.IsSchedulableForModel(QualityModel) || a.IsSchedulableForModel(QualityLuna) || QualityEligible(ctx, a) || !gateway.isOpenAIAccountRuntimeBlocked(a) {
		t.Fatal("account must be blocked across models")
	}
	if !a.Schedulable || !a.IsActive() || a.modelRateLimitResetAt(QualityModel) != nil || a.modelRateLimitReason("other") != "abc" {
		t.Fatal("unexpected change to permanent settings or model limits")
	}
	if cache.id != a.ID || cache.state == nil || cache.state.Scope != "account" || cache.state.UntilUnix != x.Until.Unix() || gjson.Get(a.TempUnschedulableReason, "scope").String() != "account" {
		t.Fatal("missing account state")
	}
	past := time.Now().Add(-time.Minute)
	a.TempUnschedulableUntil = &past
	if !a.IsSchedulableForModel(QualityModel) || !a.IsSchedulableForModel(QualityLuna) || a.IsSchedulableForModel("other") {
		t.Fatal("expiry must leave unrelated model restrictions in place")
	}
	longer := time.Now().Add(48 * time.Hour)
	a.TempUnschedulableUntil = &longer
	if got := s.QualityCooldown(ctx, a.ID, 86400); got.State != "preserved" || got.Until != &longer || r.writes != 1 {
		t.Fatal("shortened existing account pause")
	}
}

func TestQualityProbeCustomAccountCooldown(t *testing.T) {
	a := qualityAccount()
	r := &qualityFakeRepo{a: a}
	s := AccountTestService{accountRepo: r}
	ctx := context.Background()
	for _, seconds := range []int64{-1, 0, 59, 31536001} {
		if x := s.QualityCooldown(ctx, a.ID, seconds); x.State != "unconfirmed" || r.writes != 0 {
			t.Fatal(x)
		}
	}
	x := s.QualityCooldown(ctx, a.ID, 1800)
	if x.State != "verified" || x.Until == nil || time.Until(*x.Until) < 29*time.Minute || time.Until(*x.Until) > 30*time.Minute {
		t.Fatal(x)
	}
	if got := gjson.Get(a.TempUnschedulableReason, "until_unix").Int() - gjson.Get(a.TempUnschedulableReason, "triggered_at_unix").Int(); got != 1800 {
		t.Fatal(got)
	}
}

func TestQualityProbeCooldownRequiresAccountReadback(t *testing.T) {
	a := qualityAccount()
	setAccountModelRateLimitSnapshot(a, QualityModel, time.Now().Add(48*time.Hour), "old", time.Now())
	r := &qualityFakeRepo{a: a, noPersist: true}
	s := AccountTestService{accountRepo: r}
	if x := s.QualityCooldown(context.Background(), a.ID, 86400); x.State != "unconfirmed" || x.Until != nil || r.writes != 1 {
		t.Fatal(x)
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
