package filter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tg-reposter/internal/config"
	"tg-reposter/internal/telegram"
)

func TestClassify_NonAIHardRulesAndScoring(t *testing.T) {
	c := NewClassifier("")
	cfg := config.DefaultConfig().Filter

	ads := []PostInput{
		{Text: "Yangi do'kon ochildi! #Reklama"},
		{Text: "Yangilik", HasURLButtons: true},
		{Text: "Янги хонадонлар сотилади! Мурожаат: +998 90 123 45 67"},
		{Text: "Реклама учун админга ёзинг: @manager"},
		{Text: "😱 Тўлиқ видео ёпиқ каналимизда, шошилинг!"},
		{Text: "1xBet бонус 500$ биринчи депозитга"},
		{Text: "🔥 Барча мебелларга 30% чегирма! Буюртма бериш учун @mebel_manager ёзинг, бепул етказиб бериш!"},
		{Text: "Янги курсларга рўйхатдан ўтиш очилди! Нархи 500 000 сўм, батафсил: https://taplink.cc/school"},
		{Text: "Умра сафари учун 20% скидка! Записаться: @umra_sales_uz, цена $1200"},
		{
			Text: "Батафсил маълумот шу ерда",
			Entities: []telegram.MessageEntity{
				{Type: "text_link", Offset: 0, Length: 8, URL: "https://t.me/test?utm_source=promo#reklama"},
			},
		},
	}

	for _, post := range ads {
		dec := c.Classify(context.Background(), cfg, post)
		if !dec.IsAd {
			t.Fatalf("expected ad block for %q, got %+v", post.Text, dec)
		}
	}

	legitNews := []PostInput{
		{Text: "Тошкентда бугун кучли ёмғир ёғиши кутилмоқда, ҳаво ҳарорати +14 даража."},
		{Text: "ИИВ огоҳлантиради: шубҳали қўнғироқлар бўлса +998 71 234 56 78 рақамига хабар беринг."},
		{Text: "Бугун 1 доллар нархи 12 850 сўмни ташкил этди."},
		{Text: "Тошкентда янги метро бекати очилди, йўловчилар бугундан фойдаланиши мумкин."},
		{Text: "Янги қонунга кўра, таълим тизимида ўзгаришлар киритилди (lex.uz)."},
	}

	for _, post := range legitNews {
		dec := c.Classify(context.Background(), cfg, post)
		if dec.IsAd {
			t.Fatalf("did not expect false positive block for %q, got %+v", post.Text, dec)
		}
	}
}

func TestClassify_StrictnessModesAndBypass(t *testing.T) {
	c := NewClassifier("")
	cfg := config.DefaultConfig().Filter

	borderline := PostInput{Text: "Янги мебель дўконида нархи 2 млн сўм."} // price (+1) + mebel (+1) = score 2

	cfg.Strictness = config.FilterStrictnessBalanced // threshold 3
	if dec := c.Classify(context.Background(), cfg, borderline); dec.IsAd {
		t.Fatalf("balanced should allow score 2, got %+v", dec)
	}

	cfg.Strictness = config.FilterStrictnessStrict // threshold 2
	if dec := c.Classify(context.Background(), cfg, borderline); !dec.IsAd {
		t.Fatalf("strict should block score 2, got %+v", dec)
	}

	cfg.Enabled = false
	if dec := c.Classify(context.Background(), cfg, PostInput{Text: "#reklama"}); dec.IsAd {
		t.Fatalf("disabled filter must allow all posts, got %+v", dec)
	}
}

func TestClassify_GeminiCascadeAndBasicRewrite(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("x-goog-api-key") != "AIzaTestFreeKey1234567890" {
			http.Error(w, "bad key", http.StatusUnauthorized)
			return
		}
		// Simulate first model rate-limited (429) -> cascade automatically moves to next free model!
		if strings.Contains(r.URL.Path, "gemini-3.5-flash-lite") {
			http.Error(w, "quota exceeded", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"is_ad\":false,\"category\":\"news\",\"reason\":\"Городская новость\",\"rewritten_text\":\"Сегодня в столице открылась новая станция метро, которой пассажиры уже могут пользоваться.\"}"}]}}]}`))
	}))
	defer srv.Close()

	c := NewClassifier("")
	c.genContentBaseURL = srv.URL

	cfg := config.DefaultConfig().Filter
	cfg.AIEnabled = true
	cfg.RewriteEnabled = true
	cfg.GeminiAPIKey = "AIzaTestFreeKey1234567890"

	dec := c.Classify(context.Background(), cfg, PostInput{
		Text:        "В Ташкенте сегодня официально открыли новую станцию метрополитена для всех пассажиров.",
		WantRewrite: true,
	})
	if dec.IsAd || dec.Stage != "gemini" || dec.Model != "gemini-3.1-flash-lite" {
		t.Fatalf("expected gemini cascade fallback to gemini-3.1-flash-lite, got %+v (calls=%d)", dec, calls)
	}
	if !strings.Contains(dec.RewrittenText, "новая станция метро") {
		t.Fatalf("expected rewritten_text populated, got %q", dec.RewrittenText)
	}

	// Test RewriteOnly path when AI filter is OFF but RewriteEnabled is ON.
	cfg.AIEnabled = false
	dec2 := c.Classify(context.Background(), cfg, PostInput{
		Text:        "В Ташкенте сегодня официально открыли новую станцию метрополитена для всех пассажиров.",
		WantRewrite: true,
	})
	if dec2.IsAd || dec2.Stage != "score" || !strings.Contains(dec2.RewrittenText, "новая станция метро") {
		t.Fatalf("expected local filter + rewrite-only via Gemini, got %+v", dec2)
	}
}
