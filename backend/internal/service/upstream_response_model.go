package service

import (
	"bytes"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	upstreamResponseModelObserverContextKey = "upstream_response_model_observer"
	upstreamResponseModelMaxLength          = 200
)

// upstreamResponseModelObserver tracks one forwarding attempt (or one WS turn).
// A terminal declaration wins over an earlier declaration; otherwise the first
// declaration is retained. Observation never affects the forwarding path.
//
// Billing normally ignores the observed model as well; the only exception is a
// channel explicitly configured with billing_model_source = response_model,
// where a conflict flag makes billing fall back to the baseline model
// (see responseModelBillingDeclaration).
//
// The same observer also records the service tier the upstream reports having
// used (OpenAI service_tier, Anthropic usage.speed). The observed tier stays
// separate from the final outbound request tier until usage recording resolves
// the billable tier for the selected credential protocol.
type upstreamResponseModelObserver struct {
	search         *nativeSearchObservation
	astraCompleted bool
	astraHasText   bool
	first          string
	terminal       string
	conflict       bool

	billingTier  upstreamServiceTierDeclaration
	reportedTier upstreamServiceTierDeclaration
}

// A terminal declaration wins; otherwise use the first declaration only when
// all non-terminal declarations agree.
type upstreamServiceTierDeclaration struct {
	first    string
	terminal string
	conflict bool
}

func (d *upstreamServiceTierDeclaration) observe(tier string, terminal bool) {
	if tier == "" {
		return
	}
	if terminal {
		d.terminal = tier
		return
	}
	if d.first == "" {
		d.first = tier
		return
	}
	if d.first != tier {
		d.conflict = true
	}
}

func (d *upstreamServiceTierDeclaration) value() string {
	if d.terminal != "" {
		return d.terminal
	}
	if d.conflict {
		return ""
	}
	return d.first
}

func (o *upstreamResponseModelObserver) Observe(model string, terminal bool) {
	model = normalizeObservedUpstreamResponseModel(model)
	if model == "" {
		return
	}
	current := o.Model()
	if current != "" && !strings.EqualFold(current, model) {
		o.conflict = true
	}
	if terminal {
		o.terminal = model
		return
	}
	if o.first == "" {
		o.first = model
	}
}

func normalizeObservedUpstreamResponseModel(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	runes := []rune(model)
	if len(runes) > upstreamResponseModelMaxLength {
		model = string(runes[:upstreamResponseModelMaxLength])
	}
	return model
}

func (o *upstreamResponseModelObserver) ObserveOpenAI(payload []byte, eventType string) {
	if o == nil {
		return
	}
	o.search.observeOpenAI(payload, eventType)
	switch eventType {
	case "response.output_text.delta":
		o.astraHasText = o.astraHasText || strings.TrimSpace(gjson.GetBytes(payload, "delta").String()) != ""
	case "response.completed", "response.done":
		r := gjson.ParseBytes(payload).Get("response")
		o.astraCompleted = codexAstraCompleted(r) || (o.astraHasText && r.Get("model").String() == "gpt-6-astra" && r.Get("status").String() == "completed" && !r.Get("error").IsObject())
	case "response.failed", "response.incomplete", "error":
		o.astraCompleted = false
	}
	terminal := isUpstreamResponseModelTerminalEvent(eventType)
	if jsonMayContain(payload, sseModelFieldBytes) {
		model := firstValidTrimmedGJSONString(payload, "response.model", "model")
		o.Observe(model, terminal)
	}
	// Compatible upstreams may declare the actual tier without repeating model
	// on the terminal event. Tier observation is independent of model presence.
	// Non-terminal Responses API events echo the requested tier rather than the
	// tier actually used. Only terminal events and untyped payloads (chat
	// completions chunks, non-streaming bodies) report the processing tier.
	if !terminal && strings.TrimSpace(eventType) != "" {
		return
	}
	tier := firstValidGJSONString(payload, "response.service_tier", "service_tier")
	o.ObserveServiceTier(normalizeObservedOpenAIServiceTier(tier), terminal)
	o.observeReportedOpenAIServiceTier(tier, terminal)
}

func (o *upstreamResponseModelObserver) ObserveAnthropic(payload []byte) {
	if o == nil {
		return
	}
	o.search.observeQwen(payload)
	model := firstValidTrimmedGJSONString(payload, "message.model", "model")
	o.Observe(model, false)
	// usage.speed travels with the message object (message_start in streams,
	// the top-level body otherwise), i.e. only in payloads that declare a model.
	if model == "" {
		return
	}
	tier := normalizeObservedAnthropicSpeed(firstValidTrimmedGJSONString(payload, "message.usage.speed", "usage.speed"))
	o.ObserveServiceTier(tier, false)
}

// ObserveServiceTier records a tier declared by the upstream response. A
// terminal declaration always wins; non-terminal declarations are only trusted
// when they agree with each other.
func (o *upstreamResponseModelObserver) ObserveServiceTier(tier string, terminal bool) {
	if o != nil {
		o.billingTier.observe(tier, terminal)
	}
}

// ServiceTier retains the upstream declaration as interpreted by the existing
// billing path. It never reads the admin observation.
func (o *upstreamResponseModelObserver) ServiceTier() string {
	if o == nil {
		return ""
	}
	return o.billingTier.value()
}

func (o *upstreamResponseModelObserver) observeReportedOpenAIServiceTier(tier string, terminal bool) {
	if tier != "" {
		o.reportedTier.observe(validReportedOpenAIServiceTier(tier), terminal)
	}
}

func (o *upstreamResponseModelObserver) reportedOpenAIServiceTier() string {
	if o == nil {
		return ""
	}
	return o.reportedTier.value()
}

func validReportedOpenAIServiceTier(value string) string {
	const maxChars = 64
	tier := strings.TrimSpace(value)
	if len(tier) > maxChars*utf8.UTFMax ||
		(len(tier) > maxChars && utf8.RuneCountInString(tier) > maxChars) ||
		!utf8.ValidString(tier) || strings.ContainsFunc(value, unicode.IsControl) {
		return ""
	}
	return tier
}

// normalizeObservedOpenAIServiceTier maps a tier reported by an OpenAI response
// onto the billing vocabulary. "auto" never describes a processing tier and
// unknown values are ignored rather than guessed at.
func normalizeObservedOpenAIServiceTier(raw string) string {
	switch value := strings.ToLower(strings.TrimSpace(raw)); value {
	case "priority", "fast":
		return OpenAIFastTierPriority
	case "default", "flex", "scale", OpenAIFastTierUltrafast:
		return value
	default:
		return ""
	}
}

// normalizeObservedAnthropicSpeed maps Anthropic usage.speed onto the billing
// vocabulary: "fast" is the billable fast-mode tier, "standard" the base rate.
func normalizeObservedAnthropicSpeed(raw string) string {
	switch value := strings.ToLower(strings.TrimSpace(raw)); value {
	case "fast", "standard":
		return value
	default:
		return ""
	}
}

func (o *upstreamResponseModelObserver) ObserveGemini(payload []byte) {
	if o == nil {
		return
	}
	model := firstValidTrimmedGJSONString(
		payload,
		"modelVersion",
		"response.modelVersion",
		"response.response.modelVersion",
	)
	if o.search != nil && model != "" {
		o.search.family = geminiSearchFamily(model)
	}
	o.search.observeGemini(payload)
	// Gemini streaming has no universal terminal event carrying modelVersion;
	// treating each declaration as terminal retains the latest chunk.
	o.Observe(model, true)
}

func (o *upstreamResponseModelObserver) Model() string {
	if o == nil {
		return ""
	}
	if o.terminal != "" {
		return o.terminal
	}
	return o.first
}

func (o *upstreamResponseModelObserver) Conflict() bool {
	return o != nil && o.conflict
}

func beginUpstreamResponseModelObservation(c *gin.Context) *upstreamResponseModelObserver {
	observer := &upstreamResponseModelObserver{}
	if c != nil {
		c.Set(upstreamResponseModelObserverContextKey, observer)
	}
	return observer
}

func upstreamResponseModelObserverFromContext(c *gin.Context) *upstreamResponseModelObserver {
	if c == nil {
		return nil
	}
	value, ok := c.Get(upstreamResponseModelObserverContextKey)
	if !ok {
		return nil
	}
	observer, _ := value.(*upstreamResponseModelObserver)
	return observer
}

func observedUpstreamResponseModel(c *gin.Context) string {
	return upstreamResponseModelObserverFromContext(c).Model()
}

// observeAnthropicUpstreamResponseModel records the model declared by a raw
// Anthropic response body or SSE event. Protocol converters must call this on
// the upstream payload before they rewrite the client-facing model.
func observeAnthropicUpstreamResponseModel(c *gin.Context, payload []byte) {
	if c == nil || len(bytes.TrimSpace(payload)) == 0 {
		return
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	observer.ObserveAnthropic(payload)
}

func applyObservedUpstreamResponseModel(c *gin.Context, result *OpenAIForwardResult) {
	if result == nil {
		return
	}
	result.UpstreamResponseModel = observedUpstreamResponseModel(c)
	result.UpstreamResponseModelConflict = observedUpstreamResponseModelConflict(c)
}

func applyObservedGatewayResponseModel(c *gin.Context, result *ForwardResult) {
	if result == nil {
		return
	}
	result.UpstreamResponseModel = observedUpstreamResponseModel(c)
	result.UpstreamResponseModelConflict = observedUpstreamResponseModelConflict(c)
}

func observedUpstreamResponseModelConflict(c *gin.Context) bool {
	return upstreamResponseModelObserverFromContext(c).Conflict()
}

func observedUpstreamResponseServiceTier(c *gin.Context) string {
	return upstreamResponseModelObserverFromContext(c).ServiceTier()
}

// openAIServiceTierEvidence holds one sent request and its paired response.
// A nil outbound tier with captured=true means the final request omitted it.
type openAIServiceTierEvidence struct {
	outbound *string
	response string
	captured bool
}

func (o *upstreamResponseModelObserver) openAIServiceTierEvidence(outbound *string) openAIServiceTierEvidence {
	return openAIServiceTierEvidence{outbound: outbound, response: o.reportedOpenAIServiceTier(), captured: true}
}

func openAIServiceTierEvidenceFromContext(c *gin.Context, outbound *string) openAIServiceTierEvidence {
	return upstreamResponseModelObserverFromContext(c).openAIServiceTierEvidence(outbound)
}

func resetReportedOpenAIServiceTier(c *gin.Context) {
	if observer := upstreamResponseModelObserverFromContext(c); observer != nil {
		observer.reportedTier = upstreamServiceTierDeclaration{}
	}
}

func observeOpenAISSEBody(observer *upstreamResponseModelObserver, body string) {
	if observer == nil || strings.TrimSpace(body) == "" {
		return
	}
	forEachOpenAISSEFrame(body, func(eventType string, payload []byte) {
		observer.ObserveOpenAI(payload, eventType)
	})
}

func firstValidTrimmedGJSONString(payload []byte, paths ...string) string {
	return strings.TrimSpace(firstValidGJSONString(payload, paths...))
}

func firstValidGJSONString(payload []byte, paths ...string) string {
	if len(payload) == 0 {
		return ""
	}
	for _, path := range paths {
		value := gjson.GetBytes(payload, path)
		if !value.Exists() || value.Type != gjson.String {
			continue
		}
		if text := value.String(); strings.TrimSpace(text) != "" {
			// Validate only after finding a candidate. This avoids a full validation
			// pass on the common model-free delta path while still rejecting malformed
			// payloads that appear to declare a value.
			if !gjson.ValidBytes(payload) {
				return ""
			}
			return text
		}
	}
	return ""
}

func isUpstreamResponseModelTerminalEvent(eventType string) bool {
	switch strings.TrimSpace(eventType) {
	case "response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		return true
	default:
		return false
	}
}

func upstreamModelMismatch(sentModel, responseModel string) *bool {
	responseModel = strings.TrimSpace(responseModel)
	if responseModel == "" {
		return nil
	}
	sentModel = strings.TrimSpace(sentModel)
	mismatch := sentModel == "" || !upstreamModelsMatchForAudit(sentModel, responseModel)
	return &mismatch
}

func upstreamModelsMatchForAudit(sentModel, responseModel string) bool {
	if strings.EqualFold(sentModel, responseModel) {
		return true
	}

	// Gemini thinking-tier IDs (gemini-4-neon-high, gemini-3.8-flash-low, ...)
	// select the reasoning level by name, but Antigravity reports the base
	// model in modelVersion (gemini-4-neon). Treat that exact base declaration
	// as the same model for auditing only; raw names stay recorded.
	if isGeminiThinkingTierBaseResponse(sentModel, responseModel) {
		return true
	}

	// xAI reports the runtime build ID for these supported public aliases.
	// Canonicalize only for mismatch auditing; keep the raw response model for
	// observability and for the separate response-model billing safeguards.
	sentGrokModel := canonicalGrokBuildRuntimeModel(sentModel)
	return sentGrokModel != "" && sentGrokModel == canonicalGrokBuildRuntimeModel(responseModel)
}

// isGeminiThinkingTierBaseResponse reports whether responseModel is exactly
// the base model of the Gemini thinking-tier variant sentModel. Only the
// direction "sent tier variant -> reported base" is accepted: a different
// tier (gemini-4-neon-high -> gemini-4-neon-low), a different family, or a
// suffixed response for a bare request still count as mismatches.
func isGeminiThinkingTierBaseResponse(sentModel, responseModel string) bool {
	sent := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(sentModel)), "models/")
	if !strings.HasPrefix(sent, "gemini-") {
		return false
	}
	base, ok := trimGeminiThinkingTierSuffix(sent)
	if !ok || base == "gemini" {
		return false
	}
	response := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(responseModel)), "models/")
	return response == base
}

func canonicalGrokBuildRuntimeModel(model string) string {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "grok-4.5", "grok-4.5-latest", "grok-4.5-build":
		return "grok-4.5-build"
	case "grok-4.6", "grok-4.6-latest", "grok-4.6-build":
		return "grok-4.6-build"
	case "grok-4.7", "grok-4.7-latest", "grok-4.7-build":
		return "grok-4.7-build"
	default:
		return ""
	}
}

func upstreamSentModel(requestedModel, upstreamModel string) string {
	sentModel := strings.TrimSpace(upstreamModel)
	if sentModel == "" {
		sentModel = strings.TrimSpace(requestedModel)
	}
	return sentModel
}
