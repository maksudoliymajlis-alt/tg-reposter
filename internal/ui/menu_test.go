package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"tg-reposter/internal/config"
	"tg-reposter/internal/filter"
	"tg-reposter/internal/reposter"
	"tg-reposter/internal/telegram"
)

func TestParseChatTokenAndCredentials(t *testing.T) {
	cases := []struct {
		in   string
		want any
		ok   bool
	}{
		{"@Gulistonliklarl", "@Gulistonliklarl", true},
		{"https://t.me/Gulistonliklarl", "@Gulistonliklarl", true},
		{"https://t.me/c/1987654321/42", int64(-1001987654321), true},
		{"-1001234567890", int64(-1001234567890), true},
		{"https://t.me/+invitehash", nil, false},
	}
	for _, tc := range cases {
		got, ok := parseChatToken(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("parseChatToken(%q) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	id, hash, partial, err := parseAPICredentials("App api_id: 24681357\nApp api_hash: 0123456789ABCDEF0123456789abcdef")
	if err != nil || partial || id != 24681357 || hash != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("unexpected parse result: id=%d hash=%q partial=%v err=%v", id, hash, partial, err)
	}

	p, err := normalizePhone("+998 90 123 45 67")
	if err != nil || p != "+998901234567" {
		t.Fatalf("normalizePhone = %q, err=%v", p, err)
	}
}

func TestUI_AccountBindingWizardAndFilterControls(t *testing.T) {
	var lastText string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		method := strings.TrimPrefix(r.URL.Path, "/botTEST/")
		switch method {
		case "answerCallbackQuery":
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case "editMessageText", "sendMessage":
			var p struct {
				Text string `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&p)
			lastText = p.Text
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":42,"chat":{"id":101,"type":"private"}}}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
		}
	}))
	defer srv.Close()

	store, err := config.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"), 101)
	if err != nil {
		t.Fatal(err)
	}
	tg := telegram.NewTestClient("TEST", srv.URL)
	clf := filter.NewClassifier("")
	rep := reposter.New(tg, store, clf)
	h := NewHandler(tg, store, clf, rep, nil, &telegram.User{ID: 999, IsBot: true})

	// 1. Start guided Telegram account binding wizard -> asks for Step 1 (API ID/Hash).
	h.HandleCallback(context.Background(), &telegram.CallbackQuery{
		ID: "c1", From: &telegram.User{ID: 101},
		Message: &telegram.Message{MessageID: 1, Chat: &telegram.Chat{ID: 101, Type: "private"}},
		Data:    "ub:wizard",
	})
	if !strings.Contains(lastText, "Шаг 1 из 3") {
		t.Fatalf("expected wizard step 1 prompt, got %q", lastText)
	}

	// 2. Submit API credentials -> auto-advances to Step 2 (Phone)!
	h.HandleMessage(context.Background(), &telegram.Message{
		MessageID: 2,
		From:      &telegram.User{ID: 101},
		Chat:      &telegram.Chat{ID: 101, Type: "private"},
		Text:      "24681357 0123456789abcdef0123456789abcdef",
	})
	if !strings.Contains(lastText, "Шаг 2 из 3") || h.getState(101).mode != modeAwaitUBPhone {
		t.Fatalf("expected auto-advance to phone step, state=%+v text=%q", h.getState(101), lastText)
	}

	// 3. Submit phone -> persisted cleanly in config.
	h.HandleMessage(context.Background(), &telegram.Message{
		MessageID: 3,
		From:      &telegram.User{ID: 101},
		Chat:      &telegram.Chat{ID: 101, Type: "private"},
		Text:      "+998 90 123 45 67",
	})
	if ub := store.Snapshot().Userbot; ub.Phone != "+998901234567" || ub.AppID != 24681357 {
		t.Fatalf("expected userbot phone and creds persisted, got %+v", ub)
	}

	// 4. Filter strictness toggle works cleanly without AI/SMM.
	h.HandleCallback(context.Background(), &telegram.CallbackQuery{
		ID: "c2", From: &telegram.User{ID: 101},
		Message: &telegram.Message{MessageID: 1, Chat: &telegram.Chat{ID: 101, Type: "private"}},
		Data:    "flt:str:strict",
	})
	if store.Snapshot().Filter.Strictness != config.FilterStrictnessStrict {
		t.Fatalf("expected strict filter mode, got %q", store.Snapshot().Filter.Strictness)
	}

	// 5. Clicking AI filter without a key prompts for free Gemini API key.
	h.HandleCallback(context.Background(), &telegram.CallbackQuery{
		ID: "c3", From: &telegram.User{ID: 101},
		Message: &telegram.Message{MessageID: 1, Chat: &telegram.Chat{ID: 101, Type: "private"}},
		Data:    "flt:ai",
	})
	if h.getState(101).mode != modeAwaitGeminiKey || !strings.Contains(lastText, "aistudio.google.com/apikey") {
		t.Fatalf("expected Gemini key prompt, state=%+v text=%q", h.getState(101), lastText)
	}

	// 6. Owner appoints a second admin via Telegram User ID; non-owner cannot add admins.
	h.HandleCallback(context.Background(), &telegram.CallbackQuery{
		ID: "c4", From: &telegram.User{ID: 101},
		Message: &telegram.Message{MessageID: 1, Chat: &telegram.Chat{ID: 101, Type: "private"}},
		Data:    "adm:add",
	})
	h.HandleMessage(context.Background(), &telegram.Message{
		MessageID: 10,
		From:      &telegram.User{ID: 101},
		Chat:      &telegram.Chat{ID: 101, Type: "private"},
		Text:      "202",
	})
	if !store.IsAdmin(202) || store.IsOwner(202) {
		t.Fatalf("expected 202 to be appointed as non-owner admin, admins=%v", store.Snapshot().AdminIDs)
	}
	// Stranger 303 gets denied and shown their own ID so they can send it to owner.
	h.HandleMessage(context.Background(), &telegram.Message{
		MessageID: 11,
		From:      &telegram.User{ID: 303},
		Chat:      &telegram.Chat{ID: 303, Type: "private"},
		Text:      "/start",
	})
	if !strings.Contains(lastText, "303") || !strings.Contains(lastText, "Доступ закрыт") {
		t.Fatalf("expected denied message with user ID 303, got %q", lastText)
	}
}
