package filter

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"tg-reposter/internal/config"
)

const (
	defaultGenContentBaseURL = "https://generativelanguage.googleapis.com/v1beta"
)

type modelSpec struct {
	Name          string
	ThinkingLevel string // Only set for Gemini 3.x models; leave empty for 2.5 / aliases
}

// defaultFreeCascade lists free-tier friendly Gemini Flash-Lite / Flash models in speed & quota priority order.
var defaultFreeCascade = []modelSpec{
	{Name: "gemini-3.5-flash-lite", ThinkingLevel: "minimal"},
	{Name: "gemini-3.1-flash-lite", ThinkingLevel: "minimal"},
	{Name: "gemini-2.5-flash-lite"},
	{Name: "gemini-3.6-flash", ThinkingLevel: "minimal"},
	{Name: "gemini-2.5-flash"},
	{Name: "gemini-flash-lite-latest"},
	{Name: "gemini-flash-latest"},
}

// SelectableFreeModels returns the preset model options shown in the Telegram UI.
func SelectableFreeModels() []string {
	return []string{
		"auto",
		"gemini-3.5-flash-lite",
		"gemini-2.5-flash-lite",
		"gemini-2.5-flash",
	}
}

func (c *Classifier) buildCascade(preferred string) []modelSpec {
	pref := strings.TrimSpace(preferred)
	if pref == "" || strings.EqualFold(pref, "auto") {
		return c.cascade
	}
	out := make([]modelSpec, 0, len(c.cascade)+1)
	found := false
	for _, m := range c.cascade {
		if m.Name == pref {
			out = append(out, m)
			found = true
			break
		}
	}
	if !found {
		tl := ""
		if strings.HasPrefix(pref, "gemini-3.") {
			tl = "minimal"
		}
		out = append(out, modelSpec{Name: pref, ThinkingLevel: tl})
	}
	for _, m := range c.cascade {
		if m.Name != pref {
			out = append(out, m)
		}
	}
	return out
}

// EffectiveKey returns the Gemini API key configured in UI (preferred) or via environment variable.
func (c *Classifier) EffectiveKey(cfg config.FilterConfig) string {
	if k := strings.TrimSpace(cfg.GeminiAPIKey); k != "" {
		return k
	}
	return c.envAPIKey
}

// HasKey reports whether a Gemini API key is configured in config or environment.
func (c *Classifier) HasKey(cfg config.FilterConfig) bool {
	return c.EffectiveKey(cfg) != ""
}

// Probe verifies live connectivity and API key validity against free Gemini models.
func (c *Classifier) Probe(ctx context.Context, cfg config.FilterConfig) (string, error) {
	key := c.EffectiveKey(cfg)
	if key == "" {
		return "", errors.New("Gemini API ключ не задан")
	}
	dec, err := c.classifyWithGemini(ctx, key, cfg.GeminiModel, PostInput{
		Text: "Сегодня в Ташкенте ожидается солнечная погода без осадков.",
	}, "")
	if err != nil {
		return "", err
	}
	return dec.Model, nil
}

var aiDecisionSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"is_ad": map[string]any{"type": "boolean"},
		"category": map[string]any{
			"type": "string",
			"enum": []string{"news", "commercial_ad", "channel_promo", "job_listing", "classifieds", "scam_betting"},
		},
		"reason": map[string]any{"type": "string"},
	},
	"required": []string{"is_ad", "category", "reason"},
}

var aiDecisionWithRewriteSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"is_ad": map[string]any{"type": "boolean"},
		"category": map[string]any{
			"type": "string",
			"enum": []string{"news", "commercial_ad", "channel_promo", "job_listing", "classifieds", "scam_betting"},
		},
		"reason":         map[string]any{"type": "string"},
		"rewritten_text": map[string]any{"type": "string"},
	},
	"required": []string{"is_ad", "category", "reason", "rewritten_text"},
}

var aiRewriteOnlySchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"rewritten_text": map[string]any{"type": "string"},
	},
	"required": []string{"rewritten_text"},
}

type genContentPart struct {
	Text       string               `json:"text,omitempty"`
	Thought    bool                 `json:"thought,omitempty"`
	InlineData *genContentInlineRef `json:"inlineData,omitempty"`
}

type genContentInlineRef struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type genContentReq struct {
	SystemInstruction *genContentBlock `json:"systemInstruction,omitempty"`
	Contents          []genContentTurn `json:"contents"`
	GenerationConfig  genContentConfig `json:"generationConfig"`
}

type genContentBlock struct {
	Parts []genContentPart `json:"parts"`
}

type genContentTurn struct {
	Role  string           `json:"role"`
	Parts []genContentPart `json:"parts"`
}

type genContentConfig struct {
	ResponseMimeType   string          `json:"responseMimeType"`
	ResponseJsonSchema map[string]any  `json:"responseJsonSchema"`
	MaxOutputTokens    int             `json:"maxOutputTokens,omitempty"`
	ThinkingConfig     *genThinkingCfg `json:"thinkingConfig,omitempty"`
}

type genThinkingCfg struct {
	ThinkingLevel string `json:"thinkingLevel,omitempty"`
}

type genContentResp struct {
	Candidates []struct {
		Content struct {
			Parts []genContentPart `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func buildClassifySystemPrompt(wantRewrite, isMediaCaption bool, extraPrompt string) string {
	var b strings.Builder
	b.WriteString("You are a strict Telegram news channel moderator.\n")
	b.WriteString("Classify whether the post is an advertisement / promo / classifieds / scam (is_ad=true) or genuine news / informational / entertainment content (is_ad=false).\n")
	b.WriteString("Block as is_ad=true:\n")
	b.WriteString("- commercial ads, discounts, installments, promo codes, product/service promotions, courses, clinics, shops, real estate sales;\n")
	b.WriteString("- Telegram channel/bot/group promotions, clickbait inviting to closed channels;\n")
	b.WriteString("- job vacancies, private classifieds with prices/phones to buy/sell/rent;\n")
	b.WriteString("- betting, casinos, crypto signals, fast money scams.\n")
	b.WriteString("Allow as is_ad=false:\n")
	b.WriteString("- local/world news, weather, traffic, official government/emergency notices (even if they contain hotline phone numbers or .gov links), sports, viral videos, memes, everyday stories.\n")
	b.WriteString("Write `reason` briefly in Russian (max 12 words).\n")
	if wantRewrite {
		b.WriteString("\nBASIC REWRITE RULE:\n")
		b.WriteString("- If is_ad=true, set `rewritten_text` to an empty string \"\".\n")
		b.WriteString("- If is_ad=false and the post has text, produce a clean basic rewrite in `rewritten_text`:\n")
		b.WriteString("  * Keep the EXACT same language and script as the original post (Russian stays Russian, Uzbek Cyrillic stays Uzbek Cyrillic, Uzbek Latin stays Uzbek Latin).\n")
		b.WriteString("  * Rephrase naturally in your own words without changing ANY facts, numbers, dates, names, locations, or meaning.\n")
		b.WriteString("  * Keep a concise, clean Telegram news style with clear paragraphs; do NOT add watermarks, hashtags, links, or invented details.\n")
		if isMediaCaption {
			b.WriteString("  * Keep rewritten_text under 850 characters so it fits a Telegram media caption.\n")
		}
	}
	if ep := strings.TrimSpace(extraPrompt); ep != "" {
		b.WriteString("\nAdditional admin instructions:\n")
		b.WriteString(ep)
		b.WriteString("\n")
	}
	return b.String()
}

func buildRewriteOnlySystemPrompt(isMediaCaption bool, extraPrompt string) string {
	var b strings.Builder
	b.WriteString("You are a Telegram news editor performing a clean basic rewrite.\n")
	b.WriteString("Rules:\n")
	b.WriteString("- Keep the EXACT same language and script as the input (Russian -> Russian, Uzbek Cyrillic -> Uzbek Cyrillic, Uzbek Latin -> Uzbek Latin).\n")
	b.WriteString("- Rephrase naturally in fresh wording while preserving 100% of facts, numbers, dates, names, quotes, and meaning.\n")
	b.WriteString("- Keep concise Telegram news formatting (short paragraphs, relevant emojis only if appropriate).\n")
	b.WriteString("- Do NOT invent information, do NOT add foreign links, @usernames, or promotional calls to action.\n")
	if isMediaCaption {
		b.WriteString("- Keep rewritten_text strictly under 850 characters so it fits a Telegram media caption.\n")
	}
	if ep := strings.TrimSpace(extraPrompt); ep != "" {
		b.WriteString("\nAdditional admin instructions:\n")
		b.WriteString(ep)
		b.WriteString("\n")
	}
	return b.String()
}

func buildUserPostPrompt(in PostInput) string {
	var b strings.Builder
	if in.ForwardInfo != "" {
		b.WriteString("Forwarded from: ")
		b.WriteString(in.ForwardInfo)
		b.WriteString("\n")
	}
	var hiddenLinks []string
	for _, e := range in.Entities {
		if e.Type == "text_link" && e.URL != "" {
			hiddenLinks = append(hiddenLinks, e.URL)
		}
	}
	if len(hiddenLinks) > 0 {
		b.WriteString("Embedded links: ")
		b.WriteString(strings.Join(hiddenLinks, ", "))
		b.WriteString("\n")
	}
	txt := strings.TrimSpace(in.Text)
	if txt == "" {
		b.WriteString("Post text: <empty caption; inspect attached image if provided>")
	} else {
		if len(txt) > 3500 {
			txt = txt[:2200] + "\n...\n" + txt[len(txt)-1000:]
		}
		b.WriteString("Post text:\n")
		b.WriteString(txt)
	}
	return b.String()
}

func (c *Classifier) classifyWithGemini(ctx context.Context, apiKey, preferredModel string, in PostInput, extraPrompt string) (Decision, error) {
	wantRewrite := in.WantRewrite && len([]rune(strings.TrimSpace(in.Text))) >= 20
	sysPrompt := buildClassifySystemPrompt(wantRewrite, in.IsMediaCaption, extraPrompt)
	userPrompt := buildUserPostPrompt(in)

	schema := aiDecisionSchema
	maxTok := 256
	if wantRewrite {
		schema = aiDecisionWithRewriteSchema
		maxTok = 1200
	}

	var lastErr error
	for _, m := range c.buildCascade(preferredModel) {
		rawText, retryable, err := c.callGenerateContent(ctx, apiKey, m, sysPrompt, userPrompt, in.ImageBytes, in.ImageMIME, schema, maxTok)
		if err != nil {
			lastErr = err
			if !retryable {
				return Decision{}, err
			}
			continue
		}
		dec, parseRetry, perr := parseDecisionJSON(m.Name, rawText)
		if perr != nil {
			lastErr = perr
			if !parseRetry {
				return Decision{}, perr
			}
			continue
		}
		dec.Model = m.Name
		dec.Stage = "gemini"
		if dec.Category == "" {
			if dec.IsAd {
				dec.Category = "commercial_ad"
			} else {
				dec.Category = "news"
			}
		}
		return dec, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no Gemini models available")
	}
	return Decision{}, lastErr
}

func (c *Classifier) rewriteWithGemini(ctx context.Context, apiKey, preferredModel string, in PostInput, extraPrompt string) (string, string, error) {
	txt := strings.TrimSpace(in.Text)
	if len([]rune(txt)) < 20 {
		return "", "", nil
	}
	sysPrompt := buildRewriteOnlySystemPrompt(in.IsMediaCaption, extraPrompt)
	userPrompt := "Original post:\n" + txt
	if len(userPrompt) > 3600 {
		userPrompt = userPrompt[:3600]
	}

	var lastErr error
	for _, m := range c.buildCascade(preferredModel) {
		rawText, retryable, err := c.callGenerateContent(ctx, apiKey, m, sysPrompt, userPrompt, nil, "", aiRewriteOnlySchema, 1200)
		if err != nil {
			lastErr = err
			if !retryable {
				return "", "", err
			}
			continue
		}
		s := stripCodeFence(rawText)
		var out struct {
			RewrittenText string `json:"rewritten_text"`
		}
		if err := json.Unmarshal([]byte(s), &out); err != nil {
			lastErr = fmt.Errorf("%s parse rewrite json: %w", m.Name, err)
			continue
		}
		if strings.TrimSpace(out.RewrittenText) == "" {
			lastErr = fmt.Errorf("%s returned empty rewrite", m.Name)
			continue
		}
		return strings.TrimSpace(out.RewrittenText), m.Name, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no Gemini models available")
	}
	return "", "", lastErr
}

func (c *Classifier) callGenerateContent(
	ctx context.Context,
	apiKey string,
	m modelSpec,
	sysPrompt, userPrompt string,
	imgBytes []byte,
	imgMIME string,
	schema map[string]any,
	maxTok int,
) (string, bool, error) {
	parts := make([]genContentPart, 0, 2)
	if len(imgBytes) > 0 {
		if imgMIME == "" {
			imgMIME = "image/jpeg"
		}
		parts = append(parts, genContentPart{
			InlineData: &genContentInlineRef{
				MimeType: imgMIME,
				Data:     base64.StdEncoding.EncodeToString(imgBytes),
			},
		})
	}
	parts = append(parts, genContentPart{Text: userPrompt})

	gcfg := genContentConfig{
		ResponseMimeType:   "application/json",
		ResponseJsonSchema: schema,
		MaxOutputTokens:    maxTok,
	}
	if m.ThinkingLevel != "" {
		gcfg.ThinkingConfig = &genThinkingCfg{ThinkingLevel: m.ThinkingLevel}
	}

	reqBody := genContentReq{
		SystemInstruction: &genContentBlock{Parts: []genContentPart{{Text: sysPrompt}}},
		Contents:          []genContentTurn{{Role: "user", Parts: parts}},
		GenerationConfig:  gcfg,
	}

	rawReq, err := json.Marshal(reqBody)
	if err != nil {
		return "", false, err
	}

	reqCtx := ctx
	var cancel context.CancelFunc
	if c.attemptTimeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, c.attemptTimeout)
		defer cancel()
	}

	url := strings.TrimRight(c.genContentBaseURL, "/") + "/models/" + m.Name + ":generateContent"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(rawReq))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", true, err
	}
	rawResp, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	resp.Body.Close()
	if readErr != nil {
		return "", true, readErr
	}

	if resp.StatusCode == 429 || resp.StatusCode >= 500 || resp.StatusCode == 404 {
		return "", true, fmt.Errorf("%s HTTP %d: %s", m.Name, resp.StatusCode, compactBody(rawResp))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", false, fmt.Errorf("%s HTTP %d: %s", m.Name, resp.StatusCode, compactBody(rawResp))
	}

	var gr genContentResp
	if err := json.Unmarshal(rawResp, &gr); err != nil {
		return "", true, fmt.Errorf("%s decode generateContent: %w", m.Name, err)
	}
	if gr.Error != nil && gr.Error.Message != "" {
		return "", true, fmt.Errorf("%s api error: %s", m.Name, gr.Error.Message)
	}

	var jsonText string
	for _, cand := range gr.Candidates {
		for _, pt := range cand.Content.Parts {
			if !pt.Thought && strings.TrimSpace(pt.Text) != "" {
				jsonText = pt.Text
				break
			}
		}
		if jsonText != "" {
			break
		}
	}
	if jsonText == "" {
		return "", true, fmt.Errorf("%s returned empty candidate output", m.Name)
	}
	return jsonText, false, nil
}

func stripCodeFence(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	return strings.TrimSpace(s)
}

func parseDecisionJSON(modelName, raw string) (Decision, bool, error) {
	s := stripCodeFence(raw)
	var dec Decision
	if err := json.Unmarshal([]byte(s), &dec); err != nil {
		return Decision{}, true, fmt.Errorf("%s parse decision json: %w", modelName, err)
	}
	return dec, false, nil
}

func compactBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 220 {
		return s[:220] + "..."
	}
	return s
}
