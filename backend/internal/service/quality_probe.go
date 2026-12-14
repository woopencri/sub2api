package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

const QualityModel = "gpt-6.3-astra"
const QualityLuna = "gpt-5.6-luna"

func ValidQualityCooldown(seconds int64) bool {
	return seconds >= 60 && seconds <= 365*24*60*60
}

type QualityResult struct {
	ID            int64      `json:"account_id"`
	Name          string     `json:"account_name"`
	Model         string     `json:"model"`
	State         string     `json:"state"`
	Text          string     `json:"text,omitempty"`
	ResponseModel string     `json:"response_model,omitempty"`
	Scope         string     `json:"scope,omitempty"`
	Until         *time.Time `json:"until,omitempty"`
}

// QualityEligible is also checked against a fresh account immediately before each request.
func QualityEligible(ctx context.Context, a *Account) bool {
	if a == nil || !a.IsOpenAI() || a.IsSyntheticUITest() || a.IsShadow() || a.IsOpenAIAgentIdentity() || (!a.IsOAuth() && a.Type != AccountTypeAPIKey) {
		return false
	}
	if a.ExpiresAt != nil && !a.ExpiresAt.After(time.Now()) {
		return false
	}
	if a.GetMappedModel(QualityModel) != QualityModel || canonicalOpenAIAccountSchedulingModel(a, QualityModel) != QualityModel {
		return false
	}
	return isOpenAICompatibleAccountEligibleForRequestBeforeProfit(ctx, a, PlatformOpenAI, QualityModel, false, OpenAIEndpointCapabilityResponses)
}

func (s *AccountTestService) QualityProbe(ctx context.Context, id int64, prompt, effort string) QualityResult {
	out := QualityResult{ID: id, Model: QualityModel, State: "skipped"}
	a, err := s.accountRepo.GetByID(ctx, id)
	if err != nil || a == nil || a.ID != id {
		out.State = "lookup_error"
		return out
	}
	out.Name = a.Name
	if !QualityEligible(ctx, a) {
		return out
	}
	gw := s.openaiGatewayService
	if gw == nil || gw.concurrencyService == nil {
		out.State = "service_unavailable"
		return out
	}
	if gw.isOpenAIAccountRequestRuntimeBlocked(a, QualityModel) || gw.isOpenAIProxyStreamQuarantined(ctx, a) || gw.isOpenAIAccountBlockedBySchedulingThreshold(ctx, a) {
		return out
	}
	slot, err := gw.concurrencyService.AcquireAccountSlot(ctx, id, a.Concurrency)
	if err != nil || slot == nil || !slot.Acquired {
		out.State = "busy"
		return out
	}
	defer slot.ReleaseFunc()
	out.State = "upstream_error"
	token, _, err := gw.GetAccessToken(ctx, a)
	if err != nil || token == "" {
		out.State = "credential_error"
		return out
	}
	url := chatgptCodexAPIURL
	if !a.IsOAuth() {
		base, err := s.validateUpstreamBaseURL(a.GetOpenAIBaseURL())
		if err != nil {
			return out
		}
		url = buildOpenAIResponsesURLForPlatform(a.Platform, base)
	}
	payload := createOpenAITestPayload(QualityModel, a.IsOAuth())
	payload["input"] = []map[string]string{{"role": "user", "content": prompt}}
	payload["store"] = false
	if effort != "" {
		payload["reasoning"] = map[string]string{"effort": effort}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return out
	}
	req, err := http.NewRequestWithContext(WithHTTPUpstreamProfile(ctx, HTTPUpstreamProfileOpenAI), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return out
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	if a.IsOAuth() {
		req.Host = "chatgpt.com"
		req.Header.Set("OpenAI-Beta", "responses=experimental")
		identity := resolveCodexOutboundIdentity("")
		req.Header.Set("Originator", identity.originator)
		req.Header.Set("User-Agent", identity.userAgent)
		setOpenAIChatGPTAccountHeaders(req.Header, a)
		enforceCodexIdentityHeadersWithUA(req.Header, a.GetOpenAIUserAgent())
	} else {
		applyOpenAICodexProbeHeaders(req.Header)
	}
	a.ApplyHeaderOverrides(req.Context(), req.Header)
	proxy := ""
	if a.ProxyID != nil {
		if a.Proxy == nil {
			return out
		}
		proxy = a.Proxy.URL()
	}
	resp, err := s.doOpenAIAccountTestUpstream(req, proxy, a, true)
	if err != nil {
		return out
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == 429 {
			out.State = "upstream_limited"
		}
		return out
	}
	text, model, err := readQualityStream(resp.Body)
	if err != nil {
		out.State = "invalid_stream"
		return out
	}
	out.Text = text
	out.ResponseModel = model
	out.State = "ok"
	return out
}

// Require a terminal event. Bound total bytes, individual events and accumulated output.
func readQualityStream(body io.Reader) (string, string, error) {
	invalid := errors.New("invalid quality stream")
	sc := bufio.NewScanner(io.LimitReader(body, 4<<20))
	sc.Buffer(make([]byte, 4096), 512<<10)
	var text strings.Builder
	var observer upstreamResponseModelObserver
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		b := bytes.TrimSpace(line[5:])
		if !gjson.ValidBytes(b) {
			return "", "", invalid
		}
		event := gjson.ParseBytes(b)
		typ := event.Get("type").String()
		observer.ObserveOpenAI(b, typ)
		switch typ {
		case "response.output_text.delta":
			_, _ = text.WriteString(event.Get("delta").String())
			if text.Len() > 65536 {
				return "", "", invalid
			}
		case "response.completed", "response.done":
			if st := event.Get("response.status").String(); st != "" && st != "completed" {
				return "", "", invalid
			}
			if text.Len() == 0 {
				for _, item := range event.Get("response.output").Array() {
					if item.Get("type").String() == "message" {
						for _, part := range item.Get("content").Array() {
							if part.Get("type").String() == "output_text" {
								_, _ = text.WriteString(part.Get("text").String())
							}
						}
					}
				}
			}
			if text.Len() > 65536 || observer.Conflict() {
				return "", "", invalid
			}
			return text.String(), observer.Model(), nil
		case "error", "response.failed", "response.incomplete":
			return "", "", invalid
		}
	}
	return "", "", invalid
}

// QualityCooldown pauses the entire account. QualityModel identifies the probe only.
func (s *AccountTestService) QualityCooldown(ctx context.Context, id, seconds int64) QualityResult {
	out := QualityResult{ID: id, Model: QualityModel, Scope: TempUnschedScopeAccount, State: "unconfirmed"}
	if !ValidQualityCooldown(seconds) {
		return out
	}
	a, err := s.accountRepo.GetByID(ctx, id)
	if err != nil || a == nil || a.ID != id || !a.IsOpenAI() || a.IsShadow() || a.GetMappedModel(QualityModel) != QualityModel || canonicalOpenAIAccountSchedulingModel(a, QualityModel) != QualityModel {
		return out
	}
	out.Name = a.Name
	now := time.Now().UTC().Truncate(time.Second)
	until := now.Add(time.Duration(seconds) * time.Second)
	if prev := a.TempUnschedulableUntil; prev != nil && !prev.Before(until) {
		out.State = "preserved"
		out.Until = prev
		return out
	}
	state := &TempUnschedState{
		Scope: TempUnschedScopeAccount, UntilUnix: until.Unix(), TriggeredAtUnix: now.Unix(),
		MatchedKeyword: QualityLuna, RuleIndex: -1,
		ErrorMessage: "Dubias single sample: " + QualityModel + " -> " + QualityLuna,
	}
	reason, err := json.Marshal(state)
	if err != nil {
		return out
	}
	// The repository conditionally extends the deadline and refreshes the scheduler snapshot.
	if err := s.accountRepo.SetTempUnschedulable(ctx, id, until, string(reason)); err != nil {
		return out
	}
	fresh, err := s.accountRepo.GetByID(ctx, id)
	if err != nil || fresh == nil || fresh.ID != id || fresh.TempUnschedulableUntil == nil || fresh.TempUnschedulableUntil.Before(until) {
		return out
	}
	out.Until = fresh.TempUnschedulableUntil
	out.State = "verified"
	if out.Until.After(until) {
		out.State = "preserved"
	}
	if gw := s.openaiGatewayService; gw != nil {
		gw.BlockAccountScheduling(fresh, *out.Until, "temp_unschedulable")
		// Another writer may have established a longer pause. Do not cache our reason in its place.
		if rl := gw.rateLimitService; rl != nil && rl.tempUnschedCache != nil && fresh.TempUnschedulableReason == string(reason) {
			if err := rl.tempUnschedCache.SetTempUnsched(ctx, id, state); err != nil {
				slog.Warn("quality_temp_unsched_cache_failed", "account_id", id, "error", err)
			}
		}
	}
	return out
}
