package filter

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"tg-reposter/internal/config"
	"tg-reposter/internal/telegram"
)

const defaultAttemptTimeout = 18 * time.Second

// Decision is the output of the hybrid (deterministic + optional free Gemini AI) ad filter and optional rewrite pipeline.
type Decision struct {
	IsAd          bool   `json:"is_ad"`
	Category      string `json:"category"`
	Reason        string `json:"reason"`
	Score         int    `json:"score,omitempty"`
	RewrittenText string `json:"rewritten_text,omitempty"`
	RewriteError  string `json:"rewrite_error,omitempty"`
	Model         string `json:"model,omitempty"`
	Stage         string `json:"stage"` // "rule", "score", "gemini", "fallback", "bypass"
	Errored       bool   `json:"errored,omitempty"`
}

// PostInput describes a cleaned Telegram channel post (or album) to classify and optionally rewrite.
type PostInput struct {
	Text           string
	Entities       []telegram.MessageEntity
	HasURLButtons  bool
	ForwardInfo    string
	SourceUsername string
	ImageBytes     []byte
	ImageMIME      string
	WantRewrite    bool
	IsMediaCaption bool
}

// Classifier implements a multi-signal local ad filter with optional free Gemini AI classification and basic rewrite.
type Classifier struct {
	envAPIKey         string
	genContentBaseURL string
	attemptTimeout    time.Duration
	httpClient        *http.Client
	cascade           []modelSpec
}

// NewClassifier creates a hybrid Classifier. envAPIKey is optional (can be left empty and configured later in the bot UI).
func NewClassifier(envAPIKey string) *Classifier {
	dialer := &net.Dialer{
		Timeout:   8 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", addr)
		},
		MaxIdleConns:          5,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: 14 * time.Second,
	}
	return &Classifier{
		envAPIKey:         strings.TrimSpace(envAPIKey),
		genContentBaseURL: defaultGenContentBaseURL,
		attemptTimeout:    defaultAttemptTimeout,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   25 * time.Second,
		},
		cascade: defaultFreeCascade,
	}
}

// Classify evaluates whether a post should be blocked as an advertisement and optionally produces a basic AI rewrite.
func (c *Classifier) Classify(ctx context.Context, cfg config.FilterConfig, in PostInput) Decision {
	apiKey := c.EffectiveKey(cfg)
	wantRewrite := in.WantRewrite && cfg.RewriteEnabled && apiKey != "" && len([]rune(strings.TrimSpace(in.Text))) >= 20

	if !cfg.Enabled {
		dec := Decision{IsAd: false, Category: "news", Reason: "Фильтр выключен", Stage: "bypass"}
		if wantRewrite {
			if rw, model, err := c.rewriteWithGemini(ctx, apiKey, cfg.GeminiModel, in, cfg.ExtraPrompt); err == nil && rw != "" {
				dec.RewrittenText = rw
				dec.Model = model
			} else if err != nil {
				dec.RewriteError = err.Error()
			}
		}
		return dec
	}

	if cfg.BlockURLButtons && in.HasURLButtons {
		return Decision{
			IsAd:     true,
			Category: "url_button",
			Reason:   "Пост содержит URL-кнопку под сообщением",
			Stage:    "rule",
		}
	}

	rawText := strings.TrimSpace(in.Text)
	if rawText == "" && len(in.Entities) == 0 && len(in.ImageBytes) == 0 {
		return Decision{IsAd: false, Category: "media_no_text", Reason: "Медиа без текста", Stage: "bypass"}
	}
	lowerText := strings.ToLower(rawText)

	if kw := matchStopKeywords(lowerText, in.Entities, cfg.StopKeywords); kw != "" {
		return Decision{
			IsAd:     true,
			Category: "stop_keyword",
			Reason:   fmt.Sprintf("Совпадение со стоп-словом: %s", kw),
			Stage:    "rule",
		}
	}

	if dec, matched := matchHardAdRules(rawText, lowerText); matched {
		return dec
	}

	official := isOfficialNotice(lowerText, in.Entities)
	score, category, hits := scoreAdSignals(rawText, lowerText, in.Entities, in.SourceUsername)
	threshold := thresholdForStrictness(cfg.Strictness)

	// Optional free Gemini AI stage (runs only when explicitly enabled + API key is set).
	if cfg.AIEnabled && apiKey != "" {
		// Save free-tier quota: obvious multi-signal ads are blocked immediately without calling Gemini.
		if !official && score >= threshold+2 {
			return Decision{
				IsAd:     true,
				Category: category,
				Score:    score,
				Reason:   fmt.Sprintf("Явная реклама (%d/%d): %s", score, threshold, strings.Join(hits, ", ")),
				Stage:    "score",
			}
		}
		// Official government notices pass without spending AI quota unless rewrite is requested.
		if official && !wantRewrite {
			return Decision{IsAd: false, Category: "news", Reason: "Официальное сообщение", Stage: "rule"}
		}

		aiIn := in
		aiIn.WantRewrite = wantRewrite
		dec, err := c.classifyWithGemini(ctx, apiKey, cfg.GeminiModel, aiIn, cfg.ExtraPrompt)
		if err == nil {
			dec.Score = score
			return dec
		}

		// Graceful fallback to local deterministic scorer when Gemini free quota is exhausted or network fails.
		if !official && score >= threshold {
			return Decision{
				IsAd:     true,
				Category: category,
				Score:    score,
				Reason:   fmt.Sprintf("Реклама (%d/%d, локальный fallback): %s", score, threshold, strings.Join(hits, ", ")),
				Stage:    "fallback",
				Errored:  true,
			}
		}
		return Decision{
			IsAd:         false,
			Category:     "news",
			Score:        score,
			Reason:       "ИИ временно недоступен (" + err.Error() + ") — пропущено локальным фильтром",
			RewriteError: err.Error(),
			Stage:        "fallback",
			Errored:      true,
		}
	}

	// Pure local deterministic path (no AI filter active).
	if official {
		dec := Decision{IsAd: false, Category: "news", Reason: "Официальное сообщение", Stage: "rule"}
		if wantRewrite {
			if rw, model, err := c.rewriteWithGemini(ctx, apiKey, cfg.GeminiModel, in, cfg.ExtraPrompt); err == nil && rw != "" {
				dec.RewrittenText = rw
				dec.Model = model
			} else if err != nil {
				dec.RewriteError = err.Error()
			}
		}
		return dec
	}

	if score >= threshold {
		return Decision{
			IsAd:     true,
			Category: category,
			Score:    score,
			Reason:   fmt.Sprintf("Реклама (%d/%d): %s", score, threshold, strings.Join(hits, ", ")),
			Stage:    "score",
		}
	}

	dec := Decision{
		IsAd:     false,
		Category: "news",
		Score:    score,
		Reason:   "Признаков рекламы недостаточно — пропущено как новость",
		Stage:    "score",
	}
	if wantRewrite {
		if rw, model, err := c.rewriteWithGemini(ctx, apiKey, cfg.GeminiModel, in, cfg.ExtraPrompt); err == nil && rw != "" {
			dec.RewrittenText = rw
			dec.Model = model
		} else if err != nil {
			dec.RewriteError = err.Error()
		}
	}
	return dec
}

func thresholdForStrictness(s config.FilterStrictness) int {
	switch s {
	case config.FilterStrictnessStrict:
		return 2
	case config.FilterStrictnessLight:
		return 4
	default:
		return 3
	}
}

var (
	rePhone          = regexp.MustCompile(`(?:\+?998[\s\-()]*(?:\d[\s\-()]*){9}|\+?[78][\s\-()]*(?:\d[\s\-()]*){10}|\b(?:9[0-9]|7[01]|88|33|55|77)[\s\-]?\d{3}[\s\-]?\d{2}[\s\-]?\d{2}\b)`)
	rePrice          = regexp.MustCompile(`(?i)(?:\$\s*\d[\d\s.,]*|\d[\d\s.,]*\s*(?:\$|usd|€|сўм|сум|so'm|so‘m|руб|₽|у\.е\.|млн\s*(?:сўм|сум|so'm)|минг\s*(?:сўм|сум|so'm)))`)
	rePercentOff     = regexp.MustCompile(`(?i)\b[1-9]\d?\s*%\s*(?:чегирма|chegirma|скидк|off|бонус|кэшбэк|кешбэк|cashback)`)
	reInviteInBody   = regexp.MustCompile(`(?i)(?:https?://)?(?:t\.me|telegram\.me|telegram\.dog)/(?:\+[A-Za-z0-9_-]+|joinchat/[A-Za-z0-9_-]+)`)
	rePromoShortLink = regexp.MustCompile(`(?i)(?:https?://|\b)(?:wa\.me|api\.whatsapp\.com|taplink\.cc|bit\.ly|clck\.ru|tinyurl\.com|forms\.gle|uzum\.uz|olx\.uz|avtoelon\.uz|wildberries\.ru|ozon\.ru)\b`)
	reBotMention     = regexp.MustCompile(`(?i)(?:@|t\.me/)[a-z0-9_]{3,}bot\b`)
	reAnyMention     = regexp.MustCompile(`@([A-Za-z0-9_]{4,})`)
	reAnyTgSlug      = regexp.MustCompile(`(?i)(?:https?://)?(?:t\.me|telegram\.me)/([A-Za-z0-9_]{4,})`)
	reAdManagerHandle = regexp.MustCompile(`(?i)@[a-z0-9_]*(?:admin|manager|menedjer|menejer|reklama|sales|shop|store|market|order|zakaz|savdo)[a-z0-9_]*\b`)
)

func matchStopKeywords(lowerText string, entities []telegram.MessageEntity, stopKeywords []string) string {
	for _, kw := range stopKeywords {
		kw = strings.TrimSpace(strings.ToLower(kw))
		if kw == "" {
			continue
		}
		if strings.Contains(lowerText, kw) {
			return kw
		}
		for _, e := range entities {
			if e.Type == "text_link" && e.URL != "" && strings.Contains(strings.ToLower(e.URL), kw) {
				return kw
			}
		}
	}
	return ""
}

type hardRule struct {
	category string
	label    string
	phrases  []string
}

var hardAdRules = []hardRule{
	{
		category: "commercial_ad",
		label:    "рекламный маркер",
		phrases: []string{
			"reklama uchun", "реклама учун",
			"reklama berish", "реклама бериш",
			"reklama xizmat", "реклама хизмат",
			"по вопросам рекламы", "для рекламы", "купить рекламу", "размещение рекламы",
			"tijoriy hamkorlik", "тижорий ҳамкорлик",
			"hamkorlik uchun", "ҳамкорлик учун",
			"по вопросам сотрудничества",
			"aksiya muddati cheklangan", "акция муддати чекланган",
			"chegirma shoshiling", "чегирма шошилинг",
			"промокод", "promokod", "promo code", "erid:",
		},
	},
	{
		category: "channel_promo",
		label:    "кликбейт / закрытый канал",
		phrases: []string{
			"toliq video yopiq", "to'liq video yopiq", "to‘liq video yopiq", "тўлиқ видео ёпиқ",
			"videoni to'lig'i yopiq", "videoni to‘lig‘i yopiq", "видеони тўлиғи ёпиқ",
			"davomi yopiq kanal", "давоми ёпиқ канал",
			"davomi bu yerda", "давоми бу ерда",
			"davomi shu yerda", "давоми шу ерда",
			"qolgani yopiq kanal", "қолгани ёпиқ канал",
			"to'liq qismi yopiq", "to‘liq qismi yopiq", "тўлиқ қисми ёпиқ",
			"продолжение в закрытом", "полное видео в закрытом",
			"подпишись чтобы увидеть", "обуна бўлиб кўринг",
		},
	},
	{
		category: "scam_betting",
		label:    "ставки / казино / скам",
		phrases: []string{
			"1xbet", "melbet", "mostbet", "linebet", "pin-up", "pinup casino",
			"казино онлайн", "онлайн казино", "ставки на спорт",
			"tez pul topish", "тез пул топиш",
			"pul ishlash usuli", "пул ишлаш усули",
			"investitsiya orqali daromad", "инвестиция орқали даромад",
			"криптосигнал", "сигналы крипт", "бинарные опцион",
			"легкий заработок", "лёгкий заработок", "быстрый заработок в телеграм",
		},
	},
}

func matchHardAdRules(rawText, lowerText string) (Decision, bool) {
	for _, r := range hardAdRules {
		for _, p := range r.phrases {
			if strings.Contains(lowerText, p) {
				return Decision{
					IsAd:     true,
					Category: r.category,
					Reason:   fmt.Sprintf("Фильтр (%s): %s", r.label, p),
					Stage:    "rule",
				}, true
			}
		}
	}

	if rePhone.MatchString(rawText) && !isOfficialNotice(lowerText, nil) {
		classifiedsMarkers := []string{
			"sotiladi", "сотилади", "sotuvda", "сотувда", "продаётся", "продается", "продам",
			"ijaraga", "ижарага", "аренда", "сдается", "сдаётся",
			"chegirma", "чегирма", "скидк",
			"muddatli to'lov", "muddatli to‘lov", "муддатли тўлов", "рассрочк",
			"ishga taklif", "ишга таклиф", "ishga qabul", "ишга қабул", "vakansi", "ваканс", "требуются",
			"buyurtma", "буюртма", "заказать",
			"yetkazib berish", "етказиб бериш", "dastavka", "даставка", "доставка",
			"kreditga", "кредитга",
			"klinika", "клиника", "o'quv markaz", "ўқув марказ",
			"murojaat", "мурожаат", "обращаться",
		}
		for _, m := range classifiedsMarkers {
			if strings.Contains(lowerText, m) {
				return Decision{
					IsAd:     true,
					Category: "classifieds",
					Reason:   fmt.Sprintf("Объявление (телефон + %s)", m),
					Stage:    "rule",
				}, true
			}
		}
	}
	return Decision{}, false
}

func isOfficialNotice(lowerText string, entities []telegram.MessageEntity) bool {
	officialTokens := []string{
		".gov.uz", "lex.uz", "president.uz",
		"иив ", "иивнинг", "iiv ", "iivning",
		"фвв ", "мчс ", "прокуратур", "адлия вазирлиги",
		"ҳокимлиги", "hokimligi", "вазирлиги хабар", "vazirligi xabar",
		"ишонч телефони", "ishonch telefoni", "горячая линия",
	}
	for _, tok := range officialTokens {
		if strings.Contains(lowerText, tok) {
			return true
		}
	}
	for _, e := range entities {
		if e.Type == "text_link" && e.URL != "" {
			u := strings.ToLower(e.URL)
			if strings.Contains(u, ".gov.uz") || strings.Contains(u, "lex.uz") || strings.Contains(u, "president.uz") {
				return true
			}
		}
	}
	return false
}

func scoreAdSignals(rawText, lowerText string, entities []telegram.MessageEntity, sourceUsername string) (score int, category string, hits []string) {
	category = "commercial_ad"

	// 1. Direct sales / contact CTA (+2)
	ctaPhrases := []string{
		"мурожаат учун", "murojaat uchun",
		"буюртма бериш", "buyurtma berish", "буюртма учун", "buyurtma uchun",
		"рўйхатдан ўтиш", "ro'yxatdan o'tish", "ro‘yxatdan o‘tish",
		"записаться", "оставить заявку", "оформить заказ",
		"пишите в лс", "в директ", "директга", "личкага ёзинг", "lichkaga yozing",
		"админга ёзинг", "adminga yozing", "менеджер:",
		"заказать сейчас", "купить со скидкой", "сотиб олиш учун", "sotib olish uchun",
	}
	if matchAny(lowerText, ctaPhrases) || reAdManagerHandle.MatchString(rawText) {
		score += 2
		hits = append(hits, "призыв к покупке/заявке")
	}

	// 2. Promo / discount / installment (+2)
	promoPhrases := []string{
		"чегирма", "chegirma", "скидка", "скидки",
		"рассрочка", "муддатли тўлов", "muddatli to'lov", "muddatli to‘lov",
		"кэшбэк", "кешбэк", "cashback",
		"бепул етказиб", "bepul yetkazib", "бесплатная доставка",
		"акция!", "aksiya!", "супер акция", "суперакция", "мега акция",
	}
	if matchAny(lowerText, promoPhrases) || rePercentOff.MatchString(rawText) {
		score += 2
		hits = append(hits, "скидка/акция/рассрочка")
	}

	// 3. Remaining external invite link, shop/shortlink, or bot link AFTER source tail cleaning (+2)
	hasExternalPromoLink := reInviteInBody.MatchString(rawText) || rePromoShortLink.MatchString(rawText) || reBotMention.MatchString(rawText)
	if !hasExternalPromoLink {
		for _, e := range entities {
			if e.Type == "text_link" && e.URL != "" {
				if reInviteInBody.MatchString(e.URL) || rePromoShortLink.MatchString(e.URL) || reBotMention.MatchString(e.URL) {
					hasExternalPromoLink = true
					break
				}
			}
		}
	}
	if hasExternalPromoLink {
		score += 2
		if reInviteInBody.MatchString(rawText) {
			category = "channel_promo"
		}
		hits = append(hits, "внешняя промо-ссылка/бот")
	}

	// 4. Foreign @mention or t.me/<slug> remaining in body (+1)
	if hasForeignTelegramHandle(rawText, entities, sourceUsername) {
		score++
		hits = append(hits, "чужой @канал/контакт")
	}

	// 5. Phone number (+1)
	if rePhone.MatchString(rawText) {
		score++
		hits = append(hits, "телефон")
	}

	// 6. Explicit price/currency (+1)
	if rePrice.MatchString(rawText) {
		score++
		hits = append(hits, "цена")
	}

	// 7. Commercial business / classifieds niche markers (+1)
	businessMarkers := []string{
		"ўқув марказ", "o'quv markaz", "o‘quv markaz",
		"клиника", "klinika", "стоматолог",
		"мебель", "mebel", "турфирма", "умра сафари", "umra safari",
		"автосалон", "avtosalon", "новостройк", "турар-жой", "turar-joy",
		"ишга таклиф", "ishga taklif", "вакансия", "vakansiya",
		"сотилади", "sotiladi", "ижарага", "ijaraga",
		"етказиб бериш", "yetkazib berish", "даставка", "dastavka", "доставка",
		"прайс", "каталог",
	}
	if matchAny(lowerText, businessMarkers) {
		score++
		hits = append(hits, "коммерческая тематика")
	}

	// 8. Promo emoji combo: phone + location/money/gift (+1)
	hasPhoneEmoji := strings.ContainsAny(rawText, "☎️📞📲")
	hasShopEmoji := strings.ContainsAny(rawText, "📍🗺💰💳🎁🛍🔥💥")
	if hasPhoneEmoji && hasShopEmoji {
		score++
		hits = append(hits, "рекламные эмодзи")
	}

	return score, category, hits
}

func hasForeignTelegramHandle(rawText string, entities []telegram.MessageEntity, sourceUsername string) bool {
	srcClean := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(sourceUsername), "@"))
	isAllowed := func(slug string) bool {
		s := strings.ToLower(strings.TrimPrefix(slug, "@"))
		if s == "" || s == srcClean {
			return true
		}
		// Official public channels/handles commonly cited in news
		for _, okPrefix := range []string{"iiv", "fvv", "uzb", "gov", "minzdrav", "kunuz", "daryo", "gazeta", "president"} {
			if strings.Contains(s, okPrefix) {
				return true
			}
		}
		return false
	}

	for _, m := range reAnyMention.FindAllStringSubmatch(rawText, -1) {
		if len(m) > 1 && !isAllowed(m[1]) {
			return true
		}
	}
	for _, m := range reAnyTgSlug.FindAllStringSubmatch(rawText, -1) {
		if len(m) > 1 && !isAllowed(m[1]) {
			return true
		}
	}
	for _, e := range entities {
		if e.Type == "text_link" && e.URL != "" {
			if m := reAnyTgSlug.FindStringSubmatch(e.URL); len(m) > 1 && !isAllowed(m[1]) {
				return true
			}
		}
	}
	return false
}

func matchAny(lower string, phrases []string) bool {
	for _, p := range phrases {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}
