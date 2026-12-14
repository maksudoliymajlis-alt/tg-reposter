package ui

import (
	"context"
	"fmt"
	"html"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"tg-reposter/internal/config"
	"tg-reposter/internal/filter"
	"tg-reposter/internal/reader"
	"tg-reposter/internal/reposter"
	"tg-reposter/internal/telegram"
)

type inputMode string

const (
	modeNone               inputMode = ""
	modeAwaitSource        inputMode = "await_source"
	modeAwaitReplaceSource inputMode = "await_replace_source"
	modeAwaitTarget        inputMode = "await_target"
	modeAwaitFooter        inputMode = "await_footer"
	modeAwaitLogChat       inputMode = "await_log_chat"
	modeAwaitTest          inputMode = "await_test"
	modeAwaitKeyword       inputMode = "await_keyword"
	modeAwaitAdminAdd      inputMode = "await_admin_add"
	modeAwaitGeminiKey     inputMode = "await_gemini_key"
	modeAwaitExtraPrompt   inputMode = "await_extra_prompt"
	modeAwaitUBCreds inputMode = "await_ub_creds"
	modeAwaitUBHash  inputMode = "await_ub_hash"
	modeAwaitUBPhone inputMode = "await_ub_phone"
	modeAwaitUBCode  inputMode = "await_ub_code"
	modeAwaitUB2FA   inputMode = "await_ub_2fa"
)

type pendingState struct {
	mode     inputMode
	sourceID int64
	targetID int64
	appID    int
	aiIntent string // "filter" or "rewrite" to auto-enable right after saving a Gemini API key
}

// Handler manages Telegram admin UI messages, inline callbacks, and channel discovery.
type Handler struct {
	tg        *telegram.Client
	store     *config.Store
	clf       *filter.Classifier
	reposter  *reposter.Reposter
	reader    *reader.Manager
	botUser *telegram.User

	stateMu sync.Mutex
	states  map[int64]pendingState
}

// NewHandler creates a UI Handler.
func NewHandler(tg *telegram.Client, store *config.Store, clf *filter.Classifier, rep *reposter.Reposter, rdr *reader.Manager, botUser *telegram.User) *Handler {
	return &Handler{
		tg:       tg,
		store:    store,
		clf:      clf,
		reposter: rep,
		reader:   rdr,
		botUser:  botUser,
		states:   make(map[int64]pendingState),
	}
}

// HandleMessage processes private messages from the bot admin.
func (h *Handler) HandleMessage(ctx context.Context, msg *telegram.Message) {
	if msg == nil || msg.Chat == nil || msg.From == nil || msg.Chat.Type != "private" {
		return
	}

	ok, newlyBound, err := h.store.EnsureAdmin(msg.From.ID)
	if err != nil {
		return
	}
	if !ok {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID:    msg.Chat.ID,
			Text:      fmt.Sprintf("⛔ Доступ закрыт. Это приватный бот управления каналами.\n\nВаш Telegram ID: <code>%d</code>\nОтправьте этот ID главному администратору, чтобы он добавил вас в админы.", msg.From.ID),
			ParseMode: "HTML",
		})
		return
	}
	h.store.RecordAdminName(msg.From.ID, formatUserDisplayName(msg.From))
	if newlyBound {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID:    msg.Chat.ID,
			Text:      fmt.Sprintf("👑 Вы автоматически закреплены как главный администратор (владелец) бота (ID: <code>%d</code>).\nТеперь вы можете назначать других админов в разделе «👥 Админы».", msg.From.ID),
			ParseMode: "HTML",
		})
	}

	txt := strings.TrimSpace(msg.Text)
	if strings.HasPrefix(txt, "/start") || strings.HasPrefix(txt, "/menu") {
		h.clearState(msg.From.ID)
		h.sendHome(ctx, msg.Chat.ID, 0)
		return
	}
	if strings.HasPrefix(txt, "/cancel") {
		h.clearState(msg.From.ID)
		if h.reader != nil && h.reader.Status().AuthStep != reader.AuthIdle {
			h.reader.CancelAuth()
		}
		h.sendHome(ctx, msg.Chat.ID, 0)
		return
	}
	if strings.HasPrefix(txt, "/status") {
		h.sendHome(ctx, msg.Chat.ID, 0)
		return
	}

	st := h.getState(msg.From.ID)
	switch st.mode {
	case modeAwaitSource:
		h.handleBindSourceInput(ctx, msg)
	case modeAwaitReplaceSource:
		h.handleReplaceSourceInput(ctx, msg, st.sourceID)
	case modeAwaitTarget:
		h.handleAddTargetInput(ctx, msg, st.sourceID)
	case modeAwaitFooter:
		h.handleSetFooterInput(ctx, msg, st.sourceID, st.targetID)
	case modeAwaitLogChat:
		h.handleSetLogChatInput(ctx, msg)
	case modeAwaitTest:
		h.handleTestFilterInput(ctx, msg)
	case modeAwaitKeyword:
		h.handleAddKeywordInput(ctx, msg)
	case modeAwaitAdminAdd:
		h.handleAddAdminInput(ctx, msg)
	case modeAwaitGeminiKey:
		h.handleGeminiKeyInput(ctx, msg, st.aiIntent)
	case modeAwaitExtraPrompt:
		h.handleExtraPromptInput(ctx, msg)
	case modeAwaitUBCreds:
		h.handleUBCredsInput(ctx, msg)
	case modeAwaitUBHash:
		h.handleUBHashInput(ctx, msg, st.appID)
	case modeAwaitUBPhone:
		h.handleUBPhoneInput(ctx, msg)
	case modeAwaitUBCode:
		h.handleUBCodeInput(ctx, msg)
	case modeAwaitUB2FA:
		h.handleUBPassInput(ctx, msg)

	default:
		if h.reader != nil {
			switch h.reader.Status().AuthStep {
			case reader.AuthAwaitingCode:
				h.handleUBCodeInput(ctx, msg)
				return
			case reader.AuthAwaiting2FA:
				h.handleUBPassInput(ctx, msg)
				return
			}
		}
		h.sendHome(ctx, msg.Chat.ID, 0)
	}
}

// HandleCallback processes inline keyboard button clicks.
func (h *Handler) HandleCallback(ctx context.Context, cb *telegram.CallbackQuery) {
	if cb == nil || cb.From == nil {
		return
	}
	if !h.store.IsAdmin(cb.From.ID) {
		_ = h.tg.AnswerCallbackQuery(ctx, cb.ID, "⛔ Доступ запрещён", true)
		return
	}

	data := cb.Data
	chatID := cb.From.ID
	var msgID int64
	if cb.Message != nil && cb.Message.Chat != nil {
		chatID = cb.Message.Chat.ID
		msgID = cb.Message.MessageID
	}

	switch {
	case data == "dismiss":
		_ = h.tg.AnswerCallbackQuery(ctx, cb.ID, "", false)
		if msgID != 0 {
			_ = h.tg.DeleteMessage(ctx, chatID, msgID)
		}
		return

	case strings.HasPrefix(data, "pub:"):
		key := strings.TrimPrefix(data, "pub:")
		sent, err := h.reposter.ForcePublish(ctx, key)
		if err != nil {
			_ = h.tg.AnswerCallbackQuery(ctx, cb.ID, err.Error(), true)
			return
		}
		_ = h.tg.AnswerCallbackQuery(ctx, cb.ID, fmt.Sprintf("Опубликовано в %d канал(ов)", sent), false)
		if msgID != 0 {
			_ = h.tg.EditMessageReplyMarkup(ctx, chatID, msgID, &telegram.InlineKeyboardMarkup{
				InlineKeyboard: [][]telegram.InlineKeyboardButton{
					{{Text: fmt.Sprintf("✅ Опубликовано вручную (%d)", sent), CallbackData: "noop"}},
				},
			})
		}
		return

	case data == "noop":
		_ = h.tg.AnswerCallbackQuery(ctx, cb.ID, "", false)
		return
	}

	_ = h.tg.AnswerCallbackQuery(ctx, cb.ID, "", false)

	switch {
	case data == "m:home":
		h.clearState(cb.From.ID)
		h.sendHome(ctx, chatID, msgID)

	case data == "m:toggle":
		_ = h.store.Update(func(c *config.Config) { c.Enabled = !c.Enabled })
		if h.reader != nil {
			h.reader.NotifyChanged(false)
		}
		h.sendHome(ctx, chatID, msgID)

	case data == "m:ub" || strings.HasPrefix(data, "ub:"):
		h.handleUserbotCallback(ctx, cb, chatID, msgID, data)

	case data == "m:adm" || strings.HasPrefix(data, "adm:"):
		h.handleAdminCallback(ctx, cb, chatID, msgID, data)

	case h.handleSourceTargetCallback(ctx, cb, chatID, msgID, data):
		return

	case data == "m:flt":
		h.clearState(cb.From.ID)
		h.sendFilterMenu(ctx, chatID, msgID)

	case data == "flt:tog":
		_ = h.store.Update(func(c *config.Config) { c.Filter.Enabled = !c.Filter.Enabled })
		h.sendFilterMenu(ctx, chatID, msgID)

	case data == "flt:url":
		_ = h.store.Update(func(c *config.Config) { c.Filter.BlockURLButtons = !c.Filter.BlockURLButtons })
		h.sendFilterMenu(ctx, chatID, msgID)

	case data == "flt:ai":
		cfg := h.store.Snapshot()
		if !cfg.Filter.AIEnabled && !h.clf.HasKey(cfg.Filter) {
			h.promptGeminiKey(ctx, cb.From.ID, chatID, msgID, "filter")
			return
		}
		_ = h.store.Update(func(c *config.Config) { c.Filter.AIEnabled = !c.Filter.AIEnabled })
		h.sendFilterMenu(ctx, chatID, msgID)

	case data == "flt:rw":
		cfg := h.store.Snapshot()
		if !cfg.Filter.RewriteEnabled && !h.clf.HasKey(cfg.Filter) {
			h.promptGeminiKey(ctx, cb.From.ID, chatID, msgID, "rewrite")
			return
		}
		_ = h.store.Update(func(c *config.Config) { c.Filter.RewriteEnabled = !c.Filter.RewriteEnabled })
		h.sendFilterMenu(ctx, chatID, msgID)

	case data == "flt:key":
		h.promptGeminiKey(ctx, cb.From.ID, chatID, msgID, "")

	case data == "flt:keydel":
		h.clearState(cb.From.ID)
		_ = h.store.Update(func(c *config.Config) {
			c.Filter.GeminiAPIKey = ""
			if !h.clf.HasKey(c.Filter) {
				c.Filter.AIEnabled = false
				c.Filter.RewriteEnabled = false
			}
		})
		h.sendFilterMenu(ctx, chatID, msgID)

	case data == "flt:model":
		h.clearState(cb.From.ID)
		h.sendModelMenu(ctx, chatID, msgID)

	case strings.HasPrefix(data, "flt:mset:"):
		m := strings.TrimPrefix(data, "flt:mset:")
		if m == "auto" {
			m = ""
		}
		_ = h.store.Update(func(c *config.Config) { c.Filter.GeminiModel = m })
		h.sendModelMenu(ctx, chatID, msgID)

	case data == "flt:probe":
		cfg := h.store.Snapshot()
		h.render(ctx, chatID, msgID, "⏳ Проверяю бесплатный Gemini API ключ...", backMarkup("m:flt"))
		model, err := h.clf.Probe(ctx, cfg.Filter)
		if err != nil {
			h.render(ctx, chatID, msgID, fmt.Sprintf("❌ <b>Ошибка подключения к Gemini:</b>\n<code>%s</code>\n\nПроверьте API ключ или создайте новый бесплатный ключ на <code>aistudio.google.com/apikey</code>.", html.EscapeString(err.Error())), backMarkup("m:flt"))
			return
		}
		h.render(ctx, chatID, msgID, fmt.Sprintf("✅ <b>Gemini подключён и работает!</b>\n\nОтветила бесплатная модель: <code>%s</code>", html.EscapeString(model)), backMarkup("m:flt"))

	case data == "flt:prompt":
		h.setState(cb.From.ID, pendingState{mode: modeAwaitExtraPrompt})
		cur := strings.TrimSpace(h.store.Snapshot().Filter.ExtraPrompt)
		curBlock := "<i>не задано</i>"
		if cur != "" {
			curBlock = "<blockquote>" + html.EscapeString(cur) + "</blockquote>"
		}
		h.render(ctx, chatID, msgID, "📝 <b>Доп. инструкции для ИИ (фильтр и рерайт)</b>\n\n<b>Сейчас:</b> "+curBlock+"\n\nОтправьте текст с пожеланиями (например, стиль рерайта или особые темы для блокировки) или отправьте <code>-</code> чтобы очистить.", backMarkup("m:flt"))

	case strings.HasPrefix(data, "flt:str:"):
		raw := config.FilterStrictness(strings.TrimPrefix(data, "flt:str:"))
		switch raw {
		case config.FilterStrictnessLight, config.FilterStrictnessBalanced, config.FilterStrictnessStrict:
			_ = h.store.Update(func(c *config.Config) { c.Filter.Strictness = raw })
		}
		h.sendFilterMenu(ctx, chatID, msgID)

	case data == "flt:test":
		cfg := h.store.Snapshot()
		h.setState(cb.From.ID, pendingState{mode: modeAwaitTest})
		rwHint := "выкл (чтобы тестировать рерайт — включите «✍️ Базовый рерайт» и задайте Gemini ключ)"
		if cfg.Filter.RewriteEnabled && h.clf.HasKey(cfg.Filter) {
			rwHint = "ВКЛ (покажет готовый рерайт для не-рекламных постов)"
		} else if cfg.Filter.RewriteEnabled {
			rwHint = "вкл, но не задан Gemini API ключ"
		}
		h.render(ctx, chatID, msgID, fmt.Sprintf("🧪 <b>Тест фильтра и рерайта</b>\n\n• ИИ-фильтр: <b>%s</b>\n• Базовый рерайт: <b>%s</b>\n\nОтправьте или перешлите сюда любой пост (текст или фото с подписью) — бот покажет вердикт и результат рерайта.", boolWord(cfg.Filter.AIEnabled && h.clf.HasKey(cfg.Filter)), rwHint), backMarkup("m:flt"))

	case data == "flt:kw":
		h.sendKeywordsMenu(ctx, chatID, msgID)

	case data == "flt:kwadd":
		h.setState(cb.From.ID, pendingState{mode: modeAwaitKeyword})
		h.render(ctx, chatID, msgID, "➕ Отправьте стоп-слово или фразу (можно несколько через запятую или с новой строки).", backMarkup("flt:kw"))

	case strings.HasPrefix(data, "flt:kwdel:"):
		idx, err := strconv.Atoi(strings.TrimPrefix(data, "flt:kwdel:"))
		if err == nil {
			_ = h.store.Update(func(c *config.Config) {
				if idx >= 0 && idx < len(c.Filter.StopKeywords) {
					c.Filter.StopKeywords = append(c.Filter.StopKeywords[:idx], c.Filter.StopKeywords[idx+1:]...)
				}
			})
		}
		h.sendKeywordsMenu(ctx, chatID, msgID)

	case data == "flt:log":
		h.sendLogMenu(ctx, chatID, msgID)

	case data == "flt:logdm":
		_ = h.store.Update(func(c *config.Config) {
			c.LogDisabled = false
			c.LogChatID = 0
			c.LogChatTitle = ""
		})
		h.sendLogMenu(ctx, chatID, msgID)

	case data == "flt:logoff":
		_ = h.store.Update(func(c *config.Config) { c.LogDisabled = true })
		h.sendLogMenu(ctx, chatID, msgID)

	case data == "flt:logset":
		h.setState(cb.From.ID, pendingState{mode: modeAwaitLogChat})
		h.sendPickChannelPrompt(ctx, chatID, msgID, "📋 <b>Выбор отдельного лог-чата / канала</b>", "flt:logbind:", "flt:log")

	case strings.HasPrefix(data, "flt:logbind:"):
		id, err := strconv.ParseInt(strings.TrimPrefix(data, "flt:logbind:"), 10, 64)
		if err == nil {
			h.clearState(cb.From.ID)
			if ch, err := h.tg.GetChat(ctx, id); err == nil {
				_ = h.store.Update(func(c *config.Config) {
					c.LogDisabled = false
					c.LogChatID = ch.ID
					c.LogChatTitle = ch.Title
				})
			}
			h.sendLogMenu(ctx, chatID, msgID)
		}

	case data == "m:set":
		h.clearState(cb.From.ID)
		h.sendSettingsMenu(ctx, chatID, msgID)

	case data == "set:edits":
		_ = h.store.Update(func(c *config.Config) { c.SyncEdits = !c.SyncEdits })
		h.sendSettingsMenu(ctx, chatID, msgID)

	case strings.HasPrefix(data, "set:delay:"):
		sec, err := strconv.Atoi(strings.TrimPrefix(data, "set:delay:"))
		if err == nil && sec >= 0 {
			_ = h.store.Update(func(c *config.Config) { c.DelayBetweenTargetsSec = sec })
		}
		h.sendSettingsMenu(ctx, chatID, msgID)

	case strings.HasPrefix(data, "set:dedupe:"):
		hrs, err := strconv.Atoi(strings.TrimPrefix(data, "set:dedupe:"))
		if err == nil && hrs >= 0 {
			_ = h.store.Update(func(c *config.Config) { c.DedupeHours = hrs })
		}
		h.sendSettingsMenu(ctx, chatID, msgID)

	case strings.HasPrefix(data, "set:pace:"):
		sec, err := strconv.Atoi(strings.TrimPrefix(data, "set:pace:"))
		if err == nil && sec >= 0 {
			_ = h.store.Update(func(c *config.Config) { c.MinTargetIntervalSec = sec })
		}
		h.sendSettingsMenu(ctx, chatID, msgID)
	}
}

// HandleMyChatMember records channels where the bot was added or removed and notifies the admin.
func (h *Handler) HandleMyChatMember(ctx context.Context, m *telegram.ChatMemberUpdated) {
	if m == nil || m.Chat == nil || m.NewChatMember == nil {
		return
	}
	if m.Chat.Type != "channel" && m.Chat.Type != "supergroup" && m.Chat.Type != "group" {
		return
	}

	ref := config.ChannelRef{ID: m.Chat.ID, Title: m.Chat.Title, Username: m.Chat.Username}
	status := m.NewChatMember.Status
	adminID := h.store.PrimaryAdmin()

	if status == "administrator" || status == "creator" {
		_ = h.store.RecordKnownChat(ref)
		cfg := h.store.Snapshot()
		if adminID == 0 || isBoundElsewhere(cfg, ref.ID) {
			return
		}
		idStr := strconv.FormatInt(ref.ID, 10)
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID:    adminID,
			Text:      fmt.Sprintf("➕ <b>Бота добавили в канал:</b>\n%s\n\nКак использовать этот канал?", html.EscapeString(ref.DisplayName())),
			ParseMode: "HTML",
			ReplyMarkup: &telegram.InlineKeyboardMarkup{
				InlineKeyboard: [][]telegram.InlineKeyboardButton{
					{
						{Text: "📡 Добавить как материнский", CallbackData: "sb:" + idStr},
						{Text: "🎯 Добавить как дубль", CallbackData: "tp:" + idStr},
					},
					{
						{Text: "📋 Лог-чат", CallbackData: "flt:logbind:" + idStr},
						{Text: "✖️ Скрыть", CallbackData: "dismiss"},
					},
				},
			},
		})
		return
	}

	if status == "left" || status == "kicked" {
		_ = h.store.RemoveKnownChat(ref.ID)
		cfg := h.store.Snapshot()
		if adminID != 0 && isBoundElsewhere(cfg, ref.ID) {
			_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
				ChatID:    adminID,
				Text:      fmt.Sprintf("🚨 <b>Бота удалили из канала</b>\n%s\n\nОткройте /start и перевяжите канал.", html.EscapeString(ref.DisplayName())),
				ParseMode: "HTML",
			})
		}
	}
}

func isBoundElsewhere(cfg config.Config, chatID int64) bool {
	if _, ok := cfg.FindSource(chatID); ok {
		return true
	}
	if cfg.HasTargetAnywhere(chatID) {
		return true
	}
	if cfg.LogChatID == chatID {
		return true
	}
	return false
}

func (h *Handler) sendHome(ctx context.Context, chatID, editMsgID int64) {
	cfg := h.store.Snapshot()
	st := h.reposter.Stats()

	var routeLines strings.Builder
	activeRoutes := 0
	for i, src := range cfg.SourceChannels {
		srcIcon := "⏸"
		if src.Enabled {
			srcIcon = "🟢"
			activeRoutes++
		}
		fmt.Fprintf(&routeLines, "\n%d. %s <b>%s</b>", i+1, srcIcon, html.EscapeString(src.DisplayName()))
		if len(src.Targets) == 0 {
			routeLines.WriteString("\n   ↳ <i>дубли не добавлены</i>")
			continue
		}
		for _, t := range src.Targets {
			tIcon := "⏸"
			if t.Enabled {
				tIcon = "🟢"
			}
			if t.LastError != "" {
				tIcon = "⚠️"
			}
			routeLines.WriteString("\n   ↳ " + tIcon + " " + html.EscapeString(t.Ref().DisplayName()))
		}
	}
	if len(cfg.SourceChannels) == 0 {
		routeLines.WriteString("\n  <i>нет связок — нажмите «➕ Добавить материнский канал»</i>")
	}

	globalState := "⏸ <b>ПАУЗА</b>"
	toggleLabel := "▶️ Запустить пересылку"
	if cfg.Enabled {
		globalState = "🟢 <b>РАБОТАЕТ 24/7</b>"
		toggleLabel = "⏸ Поставить на паузу"
	}

	fltState := "⚪ выкл"
	if cfg.Filter.Enabled {
		fltState = "🟢 ВКЛ (" + strictnessLabel(cfg.Filter.Strictness) + ")"
		if cfg.Filter.AIEnabled && h.clf.HasKey(cfg.Filter) {
			fltState += " + 🤖 Gemini"
		}
	}
	rwState := "⚪ выкл"
	if cfg.Filter.RewriteEnabled && h.clf.HasKey(cfg.Filter) {
		rwState = "🟢 ВКЛ (Gemini)"
	} else if cfg.Filter.RewriteEnabled {
		rwState = "⚠️ нужен Gemini ключ"
	}
	ubBadge := h.userbotHomeLine(cfg)
	ubBtnLabel := "📱 Привязать ТГ-аккаунт"
	if cfg.Userbot.UserID != 0 {
		ubBtnLabel = "📱 ТГ-аккаунт (Юзербот)"
	}

	text := fmt.Sprintf(
		"🤖 <b>Панель автопостинга</b>\n\n"+
			"<b>Статус:</b> %s\n"+
			"<b>Фильтр рекламы:</b> %s\n"+
			"<b>Базовый ИИ-рерайт:</b> %s\n"+
			"<b>ТГ-аккаунт (Юзербот):</b> %s\n"+
			"<b>Администраторов:</b> %d\n\n"+
			"📡 <b>Связки (Материнский → Дубли) [%d/%d акт.]:</b>%s\n\n"+
			"📊 <b>За сессию:</b> постов <b>%d</b> · рекламы отбито <b>%d</b> · дублей сбито <b>%d</b> · ошибок <b>%d</b>",
		globalState, fltState, rwState,
		ubBadge, len(cfg.AdminIDs),
		activeRoutes, len(cfg.SourceChannels), routeLines.String(),
		st.Published, st.Blocked, st.Duplicates, st.Errors,
	)

	markup := &telegram.InlineKeyboardMarkup{
		InlineKeyboard: [][]telegram.InlineKeyboardButton{
			{{Text: fmt.Sprintf("📡 Мои материнские каналы (%d)", len(cfg.SourceChannels)), CallbackData: "m:srcs"}},
			{{Text: "➕ Добавить материнский канал", CallbackData: "src:add"}},
			{
				{Text: ubBtnLabel, CallbackData: "m:ub"},
				{Text: fmt.Sprintf("👥 Админы (%d)", len(cfg.AdminIDs)), CallbackData: "m:adm"},
			},
			{
				{Text: "🛡 Фильтр и ИИ", CallbackData: "m:flt"},
				{Text: "⚙️ Настройки", CallbackData: "m:set"},
			},
			{
				{Text: toggleLabel, CallbackData: "m:toggle"},
				{Text: "🔄 Обновить", CallbackData: "m:home"},
			},
		},
	}
	h.render(ctx, chatID, editMsgID, text, markup)
}

func strictnessLabel(s config.FilterStrictness) string {
	switch s {
	case config.FilterStrictnessLight:
		return "мягкий"
	case config.FilterStrictnessStrict:
		return "строгий"
	default:
		return "баланс"
	}
}

func strictBtn(label string, target, cur config.FilterStrictness) string {
	if cur == "" {
		cur = config.FilterStrictnessBalanced
	}
	if cur == target {
		return "• " + label + " •"
	}
	return label
}

func maskSecret(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 8 {
		if s == "" {
			return "не задан"
		}
		return "****"
	}
	return s[:4] + "…" + s[len(s)-4:]
}

func modelDisplayLabel(m string) string {
	m = strings.TrimSpace(m)
	if m == "" || strings.EqualFold(m, "auto") {
		return "Авто (бесплатный каскад)"
	}
	return m
}

func (h *Handler) sendFilterMenu(ctx context.Context, chatID, editMsgID int64) {
	cfg := h.store.Snapshot()
	f := cfg.Filter

	fltBtn := toggleLabel("🛡 Фильтр", f.Enabled)
	urlBtn := toggleLabel("🔗 URL-кнопки", f.BlockURLButtons)
	aiBtn := toggleLabel("🤖 ИИ-фильтр", f.AIEnabled)
	rwBtn := toggleLabel("✍️ Базовый рерайт", f.RewriteEnabled)

	logMode := "в ЛС (с проверкой)"
	if cfg.LogDisabled {
		logMode = "выкл (тихий режим)"
	} else if cfg.LogChatID != 0 {
		logMode = html.EscapeString(cfg.LogChatTitle)
	}

	effKey := h.clf.EffectiveKey(f)
	keyStatus := "<i>не задан (бесплатно на aistudio.google.com/apikey)</i>"
	if effKey != "" {
		src := "из меню бота"
		if strings.TrimSpace(f.GeminiAPIKey) == "" {
			src = "из .env"
		}
		keyStatus = fmt.Sprintf("<code>%s</code> (%s)", html.EscapeString(maskSecret(effKey)), src)
	}

	text := fmt.Sprintf(
		"🛡 <b>Фильтр рекламы и ИИ (Gemini Free)</b>\n\n"+
			"• Локальный фильтр: <b>%s</b> (режим: <b>%s</b>)\n"+
			"• Блок URL-кнопок: <b>%s</b> · Стоп-слов: <b>%d</b>\n"+
			"• Уведомления о блокировках: <b>%s</b>\n\n"+
			"🤖 <b>ИИ-модуль (бесплатный Gemini API):</b>\n"+
			"• ИИ-фильтр рекламы: <b>%s</b>\n"+
			"• Базовый ИИ-рерайт постов: <b>%s</b>\n"+
			"• Модель: <code>%s</code>\n"+
			"• Gemini API ключ: %s\n\n"+
			"<i>Явная реклама режется локально до ИИ (экономит квоту). При ошибке/лимите ИИ автоматически работает локальный фильтр без спама в ЛС.</i>",
		boolWord(f.Enabled),
		strictnessLabel(f.Strictness),
		boolWord(f.BlockURLButtons),
		len(f.StopKeywords),
		logMode,
		boolWord(f.AIEnabled),
		boolWord(f.RewriteEnabled),
		html.EscapeString(modelDisplayLabel(f.GeminiModel)),
		keyStatus,
	)

	rows := [][]telegram.InlineKeyboardButton{
		{
			{Text: fltBtn, CallbackData: "flt:tog"},
			{Text: urlBtn, CallbackData: "flt:url"},
		},
		{
			{Text: aiBtn, CallbackData: "flt:ai"},
			{Text: rwBtn, CallbackData: "flt:rw"},
		},
		{
			{Text: "🔑 Gemini API ключ", CallbackData: "flt:key"},
			{Text: "🧠 Модель ИИ", CallbackData: "flt:model"},
		},
	}
	if effKey != "" {
		rows = append(rows, []telegram.InlineKeyboardButton{
			{Text: "🔌 Проверить ИИ", CallbackData: "flt:probe"},
			{Text: "📝 Доп. правила ИИ", CallbackData: "flt:prompt"},
		})
	}
	rows = append(rows,
		[]telegram.InlineKeyboardButton{
			{Text: strictBtn("Мягкий", config.FilterStrictnessLight, f.Strictness), CallbackData: "flt:str:light"},
			{Text: strictBtn("Баланс", config.FilterStrictnessBalanced, f.Strictness), CallbackData: "flt:str:balanced"},
			{Text: strictBtn("Строгий", config.FilterStrictnessStrict, f.Strictness), CallbackData: "flt:str:strict"},
		},
		[]telegram.InlineKeyboardButton{
			{Text: fmt.Sprintf("🚫 Стоп-слова (%d)", len(f.StopKeywords)), CallbackData: "flt:kw"},
			{Text: "📋 Уведомления", CallbackData: "flt:log"},
		},
		[]telegram.InlineKeyboardButton{{Text: "🧪 Тест фильтра и рерайта", CallbackData: "flt:test"}},
		[]telegram.InlineKeyboardButton{{Text: "🏠 Главное меню", CallbackData: "m:home"}},
	)
	h.render(ctx, chatID, editMsgID, text, &telegram.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func (h *Handler) promptGeminiKey(ctx context.Context, userID, chatID, editMsgID int64, aiIntent string) {
	cfg := h.store.Snapshot()
	h.setState(userID, pendingState{mode: modeAwaitGeminiKey, aiIntent: aiIntent})

	intro := "🔑 <b>Подключение бесплатного Gemini API</b>\n\n"
	if aiIntent == "filter" {
		intro += "Чтобы включить <b>ИИ-фильтр</b>, укажите бесплатный Gemini API ключ.\n\n"
	} else if aiIntent == "rewrite" {
		intro += "Чтобы включить <b>базовый ИИ-рерайт</b>, укажите бесплатный Gemini API ключ.\n\n"
	}

	text := intro +
		"<b>Как получить бесплатно за 30 секунд (без привязки к чужому аккаунту):</b>\n" +
		"1️⃣ Откройте <code>https://aistudio.google.com/apikey</code> под своим Google-аккаунтом.\n" +
		"2️⃣ Нажмите <b>Create API key</b> и скопируйте ключ (начинается с <code>AIza...</code>).\n" +
		"3️⃣ Отправьте ключ в этот чат — бот сохранит его локально и удалит ваше сообщение из чата."

	var rows [][]telegram.InlineKeyboardButton
	if strings.TrimSpace(cfg.Filter.GeminiAPIKey) != "" {
		rows = append(rows, []telegram.InlineKeyboardButton{{Text: "🗑 Удалить сохранённый ключ", CallbackData: "flt:keydel"}})
	}
	rows = append(rows, []telegram.InlineKeyboardButton{{Text: "⬅️ Назад", CallbackData: "m:flt"}})
	h.render(ctx, chatID, editMsgID, text, &telegram.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func (h *Handler) sendModelMenu(ctx context.Context, chatID, editMsgID int64) {
	cfg := h.store.Snapshot()
	cur := strings.TrimSpace(cfg.Filter.GeminiModel)
	if cur == "" {
		cur = "auto"
	}

	var rows [][]telegram.InlineKeyboardButton
	for _, m := range filter.SelectableFreeModels() {
		label := m
		if m == "auto" {
			label = "Авто (бесплатный каскад, реком.)"
		}
		if cur == m {
			label = "• " + label + " •"
		}
		rows = append(rows, []telegram.InlineKeyboardButton{
			{Text: label, CallbackData: "flt:mset:" + m},
		})
	}
	rows = append(rows, []telegram.InlineKeyboardButton{{Text: "⬅️ Назад", CallbackData: "m:flt"}})

	text := "🧠 <b>Выбор бесплатной модели Gemini</b>\n\n" +
		"<b>Сейчас:</b> <code>" + html.EscapeString(modelDisplayLabel(cfg.Filter.GeminiModel)) + "</code>\n\n" +
		"<i>В режиме «Авто» бот сначала использует самую быструю бесплатную Flash-Lite модель, а при дневном лимите автоматически переключается на следующую бесплатную модель из каскада.</i>"
	h.render(ctx, chatID, editMsgID, text, &telegram.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func (h *Handler) handleGeminiKeyInput(ctx context.Context, msg *telegram.Message, aiIntent string) {
	key := strings.TrimSpace(msg.Text)
	// Best-effort delete user's message with API key from chat history.
	_ = h.tg.DeleteMessage(ctx, msg.Chat.ID, msg.MessageID)

	if len(key) < 20 || strings.ContainsAny(key, " \t\n\r") {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID:    msg.Chat.ID,
			Text:      "❌ Непохоже на Gemini API ключ. Ключ обычно начинается с <code>AIza...</code> и не содержит пробелов. Попробуйте ещё раз или нажмите /cancel.",
			ParseMode: "HTML",
		})
		return
	}

	h.clearState(msg.From.ID)
	_ = h.store.Update(func(c *config.Config) {
		c.Filter.GeminiAPIKey = key
		switch aiIntent {
		case "filter":
			c.Filter.AIEnabled = true
		case "rewrite":
			c.Filter.RewriteEnabled = true
		}
	})

	cfg := h.store.Snapshot()
	statusMsg := fmt.Sprintf("✅ <b>Gemini API ключ сохранён</b> (<code>%s</code>).", html.EscapeString(maskSecret(key)))
	if model, err := h.clf.Probe(ctx, cfg.Filter); err == nil {
		statusMsg += fmt.Sprintf("\n🟢 Проверка пройдена! Ответила бесплатная модель: <code>%s</code>", html.EscapeString(model))
	} else {
		statusMsg += fmt.Sprintf("\n⚠️ Ключ сохранён, но тестовый запрос вернул ошибку: <code>%s</code>", html.EscapeString(err.Error()))
	}
	_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
		ChatID:    msg.Chat.ID,
		Text:      statusMsg,
		ParseMode: "HTML",
	})
	h.sendFilterMenu(ctx, msg.Chat.ID, 0)
}

func (h *Handler) handleExtraPromptInput(ctx context.Context, msg *telegram.Message) {
	txt := strings.TrimSpace(msg.Text)
	h.clearState(msg.From.ID)
	_ = h.store.Update(func(c *config.Config) {
		if txt == "-" || strings.EqualFold(txt, "очистить") {
			c.Filter.ExtraPrompt = ""
		} else {
			c.Filter.ExtraPrompt = txt
		}
	})
	h.sendFilterMenu(ctx, msg.Chat.ID, 0)
}

func (h *Handler) sendKeywordsMenu(ctx context.Context, chatID, editMsgID int64) {
	cfg := h.store.Snapshot()
	var rows [][]telegram.InlineKeyboardButton
	for i, kw := range cfg.Filter.StopKeywords {
		rows = append(rows, []telegram.InlineKeyboardButton{
			{Text: "❌ " + kw, CallbackData: "flt:kwdel:" + strconv.Itoa(i)},
		})
	}
	rows = append(rows, []telegram.InlineKeyboardButton{{Text: "➕ Добавить стоп-слово", CallbackData: "flt:kwadd"}})
	rows = append(rows, []telegram.InlineKeyboardButton{{Text: "⬅️ Назад", CallbackData: "m:flt"}})
	h.render(ctx, chatID, editMsgID, "🚫 <b>Стоп-слова</b>\n\nНажмите на слово чтобы удалить:", &telegram.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func (h *Handler) sendLogMenu(ctx context.Context, chatID, editMsgID int64) {
	cfg := h.store.Snapshot()
	cur := "Личка с ботом (по умолчанию)"
	if cfg.LogDisabled {
		cur = "Выключен"
	} else if cfg.LogChatID != 0 {
		cur = fmt.Sprintf("%s (<code>%d</code>)", html.EscapeString(cfg.LogChatTitle), cfg.LogChatID)
	}
	text := "📋 <b>Лог отклонённой рекламы</b>\n\nКуда слать отчёты с кнопкой «✅ Опубликовать»:\n<b>Сейчас:</b> " + cur
	markup := &telegram.InlineKeyboardMarkup{
		InlineKeyboard: [][]telegram.InlineKeyboardButton{
			{{Text: "👤 В личку с ботом", CallbackData: "flt:logdm"}},
			{{Text: "📢 Выбрать другой чат/канал", CallbackData: "flt:logset"}},
			{{Text: "🔇 Выключить уведомления", CallbackData: "flt:logoff"}},
			{{Text: "⬅️ Назад", CallbackData: "m:flt"}},
		},
	}
	h.render(ctx, chatID, editMsgID, text, markup)
}

func (h *Handler) sendSettingsMenu(ctx context.Context, chatID, editMsgID int64) {
	cfg := h.store.Snapshot()
	dedupeLabel := "Выкл"
	if cfg.DedupeHours > 0 {
		dedupeLabel = fmt.Sprintf("%d ч", cfg.DedupeHours)
	}
	paceLabel := "без задержки"
	if cfg.MinTargetIntervalSec > 0 {
		paceLabel = fmt.Sprintf("%d сек", cfg.MinTargetIntervalSec)
	}
	text := fmt.Sprintf(
		"⚙️ <b>Настройки пересылки</b>\n\n"+
			"• Синхронизация правок постов: <b>%s</b>\n"+
			"• Пауза между каналами-дублями: <b>%d сек</b>\n"+
			"• Антидубликат новостей в канал: <b>%s</b>\n"+
			"• Мин. интервал в один дубль (антифлуд): <b>%s</b>\n\n"+
			"<i>Нижние кнопки задают паузу между дублями, интервал в один канал и окно антидубликата:</i>",
		boolWord(cfg.SyncEdits),
		cfg.DelayBetweenTargetsSec,
		dedupeLabel,
		paceLabel,
	)
	markup := &telegram.InlineKeyboardMarkup{
		InlineKeyboard: [][]telegram.InlineKeyboardButton{
			{{Text: toggleLabel("✏️ Синхронизация правок", cfg.SyncEdits), CallbackData: "set:edits"}},
			{
				{Text: delayBtn(0, cfg.DelayBetweenTargetsSec), CallbackData: "set:delay:0"},
				{Text: delayBtn(3, cfg.DelayBetweenTargetsSec), CallbackData: "set:delay:3"},
				{Text: delayBtn(10, cfg.DelayBetweenTargetsSec), CallbackData: "set:delay:10"},
				{Text: delayBtn(30, cfg.DelayBetweenTargetsSec), CallbackData: "set:delay:30"},
			},
			{
				{Text: dedupeBtn("Антидубль Выкл", 0, cfg.DedupeHours), CallbackData: "set:dedupe:0"},
				{Text: dedupeBtn("Антидубль 12ч", 12, cfg.DedupeHours), CallbackData: "set:dedupe:12"},
				{Text: dedupeBtn("Антидубль 24ч", 24, cfg.DedupeHours), CallbackData: "set:dedupe:24"},
			},
			{
				{Text: paceBtn("Интервал 0с", 0, cfg.MinTargetIntervalSec), CallbackData: "set:pace:0"},
				{Text: paceBtn("30с", 30, cfg.MinTargetIntervalSec), CallbackData: "set:pace:30"},
				{Text: paceBtn("60с", 60, cfg.MinTargetIntervalSec), CallbackData: "set:pace:60"},
				{Text: paceBtn("180с", 180, cfg.MinTargetIntervalSec), CallbackData: "set:pace:180"},
			},
			{{Text: "🏠 Главное меню", CallbackData: "m:home"}},
		},
	}
	h.render(ctx, chatID, editMsgID, text, markup)
}

func (h *Handler) sendPickChannelPrompt(ctx context.Context, chatID, editMsgID int64, title, bindPrefix, backCB string) {
	cfg := h.store.Snapshot()
	var rows [][]telegram.InlineKeyboardButton
	for _, k := range cfg.KnownChats {
		rows = append(rows, []telegram.InlineKeyboardButton{
			{Text: "📌 " + k.DisplayName(), CallbackData: bindPrefix + strconv.FormatInt(k.ID, 10)},
		})
	}
	rows = append(rows, []telegram.InlineKeyboardButton{{Text: "⬅️ Назад", CallbackData: backCB}})

	hint := title + "\n\n" +
		"1️⃣ Перешлите сюда любой пост из нужного канала,\n" +
		"2️⃣ Или отправьте <code>@username</code>, ссылку <code>t.me/...</code> или ID <code>-100...</code>"
	if len(cfg.KnownChats) > 0 {
		hint += "\n3️⃣ Или выберите канал ниже (где бот уже админ):"
	}
	h.render(ctx, chatID, editMsgID, hint, &telegram.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func (h *Handler) handleSetLogChatInput(ctx context.Context, msg *telegram.Message) {
	chats, errs := h.resolveInputChats(ctx, msg)
	if len(chats) == 0 {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID: msg.Chat.ID,
			Text:   "❌ Не удалось найти чат: " + strings.Join(errs, "; "),
		})
		return
	}
	h.clearState(msg.From.ID)
	ch := chats[0]
	_ = h.store.Update(func(c *config.Config) {
		c.LogDisabled = false
		c.LogChatID = ch.ID
		c.LogChatTitle = ch.Title
	})
	h.sendLogMenu(ctx, msg.Chat.ID, 0)
}

func (h *Handler) handleTestFilterInput(ctx context.Context, msg *telegram.Message) {
	cfg := h.store.Snapshot()
	rawText := msg.Text
	rawEnt := msg.Entities
	if rawText == "" {
		rawText = msg.Caption
		rawEnt = msg.CaptionEntities
	}
	srcUser := ""
	if msg.ForwardOrigin != nil {
		if msg.ForwardOrigin.Chat != nil {
			srcUser = msg.ForwardOrigin.Chat.Username
		} else if msg.ForwardOrigin.SenderChat != nil {
			srcUser = msg.ForwardOrigin.SenderChat.Username
		}
	} else if msg.ForwardFromChat != nil {
		srcUser = msg.ForwardFromChat.Username
	}

	cleanText, cleanEnt := telegram.CleanSourcePost(rawText, rawEnt, srcUser)
	hasMedia := len(msg.Photo) > 0 || msg.Video != nil || msg.Animation != nil || msg.Document != nil || msg.Audio != nil || msg.Voice != nil || msg.VideoNote != nil
	tailNote := ""
	cleanedPreview := ""
	if !hasMedia && strings.TrimSpace(cleanText) == "" && strings.TrimSpace(rawText) != "" {
		cleanText = rawText
		cleanEnt = rawEnt
	} else if cleanText != rawText {
		tailNote = "\n🧹 <i>Нижние ссылки, инвайты и соцсети вырезаны</i>"
		if strings.TrimSpace(cleanText) != "" {
			pv := strings.TrimSpace(cleanText)
			if r := []rune(pv); len(r) > 500 {
				pv = string(r[:500]) + "…"
			}
			cleanedPreview = "\n\n🧹 <b>Текст после очистки ссылок:</b>\n<blockquote>" + html.EscapeString(pv) + "</blockquote>"
		}
	}

	in := filter.PostInput{
		Text:           cleanText,
		Entities:       cleanEnt,
		SourceUsername: srcUser,
		WantRewrite:    cfg.Filter.RewriteEnabled && len([]rune(strings.TrimSpace(cleanText))) >= 20,
		IsMediaCaption: hasMedia,
	}
	if cfg.Filter.AIEnabled && len(msg.Photo) > 0 {
		fid := msg.Photo[len(msg.Photo)/2].FileID
		if img, mime, err := h.tg.DownloadFileBytes(ctx, fid, 1<<20); err == nil && len(img) > 0 {
			in.ImageBytes = img
			in.ImageMIME = mime
		}
	}

	dec := h.clf.Classify(ctx, cfg.Filter, in)
	verdict := "✅ <b>НЕ РЕКЛАМА (будет перепощен)</b>"
	if dec.IsAd {
		verdict = "🚫 <b>РЕКЛАМА (будет заблокирован)</b>"
	}
	stageInfo := html.EscapeString(dec.Stage)
	if dec.Model != "" {
		stageInfo += " / " + html.EscapeString(dec.Model)
	}
	rwBlock := ""
	if !dec.IsAd {
		switch {
		case strings.TrimSpace(dec.RewrittenText) != "":
			rwBlock = "\n\n✍️ <b>Базовый ИИ-рерайт:</b>\n<blockquote>" + html.EscapeString(dec.RewrittenText) + "</blockquote>"
		case !cfg.Filter.RewriteEnabled:
			rwBlock = "\n\n✍️ <b>Базовый рерайт:</b> <i>выключен (включите в «🛡 Фильтр и ИИ» → «✍️ Базовый рерайт»)</i>"
		case !h.clf.HasKey(cfg.Filter):
			rwBlock = "\n\n✍️ <b>Базовый рерайт:</b> <i>не задан бесплатный Gemini API ключ</i>"
		case len([]rune(strings.TrimSpace(cleanText))) < 20:
			rwBlock = "\n\n✍️ <b>Базовый рерайт:</b> <i>текст короче 20 символов — рерайт пропущен</i>"
		case dec.RewriteError != "":
			rwBlock = "\n\n✍️ <b>Ошибка ИИ-рерайта:</b> <code>" + html.EscapeString(dec.RewriteError) + "</code>"
		}
	}
	_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
		ChatID:    msg.Chat.ID,
		Text:      fmt.Sprintf("%s%s\n<b>Этап:</b> <code>%s</code> (баллы: %d)\n<b>Категория:</b> %s\n<b>Причина:</b> %s%s%s\n\n<i>Отправьте ещё пост для теста или нажмите /start.</i>", verdict, tailNote, stageInfo, dec.Score, html.EscapeString(dec.Category), html.EscapeString(dec.Reason), cleanedPreview, rwBlock),
		ParseMode: "HTML",
	})
}

func (h *Handler) handleAddKeywordInput(ctx context.Context, msg *telegram.Message) {
	raw := strings.NewReplacer(",", "\n", ";", "\n").Replace(msg.Text)
	lines := strings.Split(raw, "\n")
	h.clearState(msg.From.ID)
	_ = h.store.Update(func(c *config.Config) {
		for _, line := range lines {
			kw := strings.TrimSpace(strings.ToLower(line))
			if kw == "" {
				continue
			}
			exists := false
			for _, ex := range c.Filter.StopKeywords {
				if strings.EqualFold(ex, kw) {
					exists = true
					break
				}
			}
			if !exists {
				c.Filter.StopKeywords = append(c.Filter.StopKeywords, kw)
			}
		}
	})
	h.sendKeywordsMenu(ctx, msg.Chat.ID, 0)
}

func (h *Handler) resolveInputChats(ctx context.Context, msg *telegram.Message) ([]*telegram.Chat, []string) {
	if msg.ForwardOrigin != nil {
		if msg.ForwardOrigin.Chat != nil {
			return []*telegram.Chat{msg.ForwardOrigin.Chat}, nil
		}
		if msg.ForwardOrigin.SenderChat != nil {
			return []*telegram.Chat{msg.ForwardOrigin.SenderChat}, nil
		}
	}
	if msg.ForwardFromChat != nil {
		return []*telegram.Chat{msg.ForwardFromChat}, nil
	}

	raw := strings.Fields(strings.NewReplacer(",", " ", ";", " ").Replace(msg.Text))
	var chats []*telegram.Chat
	var errs []string
	seen := make(map[int64]bool)

	for _, token := range raw {
		ref, ok := parseChatToken(token)
		if !ok {
			errs = append(errs, "неверный формат: "+token)
			continue
		}
		ch, err := h.tg.GetChat(ctx, ref)
		if err != nil {
			errs = append(errs, token+": "+err.Error())
			continue
		}
		if !seen[ch.ID] {
			seen[ch.ID] = true
			chats = append(chats, ch)
		}
	}
	return chats, errs
}

func parseChatToken(token string) (any, bool) {
	t := strings.TrimSpace(token)
	if t == "" {
		return nil, false
	}
	if id, err := strconv.ParseInt(t, 10, 64); err == nil {
		return id, true
	}
	if strings.HasPrefix(t, "http://") || strings.HasPrefix(t, "https://") || strings.HasPrefix(strings.ToLower(t), "t.me/") {
		if !strings.Contains(t, "://") {
			t = "https://" + t
		}
		if u, err := url.Parse(t); err == nil {
			path := strings.Trim(u.Path, "/")
			if path != "" && !strings.HasPrefix(path, "+") && !strings.HasPrefix(path, "joinchat") {
				parts := strings.Split(path, "/")
				if parts[0] == "c" && len(parts) >= 2 {
					if cid, err := strconv.ParseInt("-100"+parts[1], 10, 64); err == nil {
						return cid, true
					}
				}
				return "@" + strings.TrimPrefix(parts[0], "@"), true
			}
		}
		return nil, false
	}
	t = strings.TrimPrefix(t, "@")
	if t == "" || strings.ContainsAny(t, " /\\") {
		return nil, false
	}
	return "@" + t, true
}

func (h *Handler) checkBotChannelAccess(ctx context.Context, chatID int64, requirePost bool) string {
	m, err := h.tg.GetChatMember(ctx, chatID, h.botUser.ID)
	if err != nil {
		return "⚠️ <i>Бот не состоит в канале или нет прав администратора</i> (" + html.EscapeString(err.Error()) + ")"
	}
	if m.Status != "administrator" && m.Status != "creator" {
		return "⚠️ <b>Внимание:</b> бот не является администратором (статус: <code>" + html.EscapeString(m.Status) + "</code>). Добавьте его в администраторы канала!"
	}
	if requirePost && m.CanPostMessages != nil && !*m.CanPostMessages {
		return "⚠️ <b>Внимание:</b> у бота отключено право <i>«Публикация сообщений»</i>!"
	}
	return "🟢 Права администратора подтверждены."
}

func (h *Handler) render(ctx context.Context, chatID, editMsgID int64, text string, markup *telegram.InlineKeyboardMarkup) {
	if editMsgID != 0 {
		_, err := h.tg.EditMessageText(ctx, telegram.EditMessageTextParams{
			ChatID:             chatID,
			MessageID:          editMsgID,
			Text:               text,
			ParseMode:          "HTML",
			LinkPreviewOptions: &telegram.LinkPreviewOptions{IsDisabled: true},
			ReplyMarkup:        markup,
		})
		if err == nil {
			return
		}
		// Ignore "message is not modified" without re-sending duplicate menu.
		if strings.Contains(err.Error(), "message is not modified") {
			return
		}
	}
	_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
		ChatID:             chatID,
		Text:               text,
		ParseMode:          "HTML",
		LinkPreviewOptions: &telegram.LinkPreviewOptions{IsDisabled: true},
		ReplyMarkup:        markup,
	})
}

func (h *Handler) getState(userID int64) pendingState {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.states[userID]
}

func (h *Handler) setState(userID int64, st pendingState) {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	h.states[userID] = st
}

func (h *Handler) clearState(userID int64) {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	delete(h.states, userID)
}

func backMarkup(cb string) *telegram.InlineKeyboardMarkup {
	return &telegram.InlineKeyboardMarkup{
		InlineKeyboard: [][]telegram.InlineKeyboardButton{
			{{Text: "⬅️ Назад", CallbackData: cb}},
		},
	}
}

func toggleLabel(label string, on bool) string {
	if on {
		return label + ": ВКЛ"
	}
	return label + ": ВЫКЛ"
}

func boolWord(on bool) string {
	if on {
		return "ВКЛ"
	}
	return "ВЫКЛ"
}

func delayBtn(sec, cur int) string {
	if sec == cur {
		return fmt.Sprintf("• %dс •", sec)
	}
	return fmt.Sprintf("%dс", sec)
}

func dedupeBtn(label string, hrs, cur int) string {
	if hrs == cur {
		return "• " + label + " •"
	}
	return label
}

func paceBtn(label string, sec, cur int) string {
	if sec == cur {
		return "• " + label + " •"
	}
	return label
}
