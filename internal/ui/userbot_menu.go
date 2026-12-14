package ui

import (
	"context"
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"

	"tg-reposter/internal/config"
	"tg-reposter/internal/reader"
	"tg-reposter/internal/telegram"
)

var (
	reAppID   = regexp.MustCompile(`\b\d{5,12}\b`)
	reAppHash = regexp.MustCompile(`\b[0-9a-fA-F]{32}\b`)
)

func (h *Handler) userbotHomeLine(cfg config.Config) string {
	if cfg.Userbot.Mode == config.UserbotModeOff {
		return "⛔ выкл"
	}
	if h.reader == nil {
		return "⚪ не подключён"
	}
	st := h.reader.Status()
	switch {
	case st.AuthStep == reader.AuthAwaitingCode:
		return "📨 ждёт код входа"
	case st.AuthStep == reader.AuthAwaiting2FA:
		return "🔐 ждёт пароль 2FA"
	case st.Watching:
		return "🟢 активен (" + html.EscapeString(st.Phone) + ")"
	case st.Connected && st.Authorized:
		return "🟢 онлайн (резерв, бот сам админ)"
	case st.SessionExists && st.Configured:
		return "🟡 переподключение..."
	case st.Configured:
		return "🟠 задан API — нажмите «Войти»"
	default:
		return "⚪ не настроен"
	}
}

func (h *Handler) sourceReaderHint(cfg config.Config) string {
	if h.reader == nil || cfg.Userbot.Mode == config.UserbotModeOff {
		return "только Bot API (нужна админка бота)"
	}
	st := h.reader.Status()
	if st.Watching {
		return "📱 через юзербота (<code>" + html.EscapeString(st.Phone) + "</code>)"
	}
	if st.WatchingReason != "" {
		return html.EscapeString(st.WatchingReason)
	}
	return "Авто (Bot API / юзербот)"
}

func (h *Handler) sourceAccessSummary(ctx context.Context, chatID int64) string {
	m, err := h.tg.GetChatMember(ctx, chatID, h.botUser.ID)
	if err == nil && m != nil && (m.Status == "administrator" || m.Status == "creator") {
		cfg := h.store.Snapshot()
		if cfg.Userbot.Mode == config.UserbotModeAlways {
			return "🟢 Бот является администратором, но включён режим <b>«Всегда юзербот»</b> — посты пойдут через юзербота."
		}
		return "🟢 Права администратора бота подтверждены — чтение идёт напрямую через Bot API."
	}

	cfg := h.store.Snapshot()
	if h.reader != nil {
		st := h.reader.Status()
		if cfg.Userbot.Mode != config.UserbotModeOff && st.Authorized && st.Connected {
			return fmt.Sprintf("🟢 Бот не админ — посты будут читаться через юзербота (<code>%s</code>). Убедитесь, что этот аккаунт подписан на канал.", html.EscapeString(st.Phone))
		}
		if cfg.Userbot.Mode != config.UserbotModeOff && st.Configured {
			return "🟡 Бот не админ в этом канале. Юзербот настроен, но ещё не авторизован — откройте <b>📱 Юзербот</b> → <b>Войти / Получить код</b>."
		}
	}
	return "ℹ️ Бот не админ в этом канале.\nЧтобы читать посты без прав администратора, откройте /start → <b>📱 Юзербот</b> и подключите аккаунт-читатель."
}

func (h *Handler) handleUserbotCallback(ctx context.Context, cb *telegram.CallbackQuery, chatID, msgID int64, data string) {
	switch {
	case data == "m:ub":
		h.clearState(cb.From.ID)
		h.sendUserbotMenu(ctx, chatID, msgID)

	case data == "ub:wizard":
		cfg := h.store.Snapshot()
		if cfg.Userbot.AppID == 0 || cfg.Userbot.AppHash == "" {
			h.setState(cb.From.ID, pendingState{mode: modeAwaitUBCreds})
			h.render(ctx, chatID, msgID,
				"📲 <b>Привязка Telegram-аккаунта — Шаг 1 из 3</b>\n\n"+
					"1. Откройте <a href=\"https://my.telegram.org\">my.telegram.org</a> и войдите под нужным аккаунтом.\n"+
					"2. Зайдите в <b>API development tools</b> и создайте приложение.\n"+
					"3. Отправьте сюда <b>App api_id</b> и <b>App api_hash</b> (одним сообщением или по очереди).",
				backMarkup("m:ub"),
			)
			return
		}
		if cfg.Userbot.Phone == "" {
			h.setState(cb.From.ID, pendingState{mode: modeAwaitUBPhone})
			h.render(ctx, chatID, msgID,
				"📲 <b>Привязка Telegram-аккаунта — Шаг 2 из 3</b>\n\n"+
					"Отправьте номер телефона аккаунта в международном формате, например: <code>+998901234567</code>",
				backMarkup("m:ub"),
			)
			return
		}
		if h.reader != nil {
			if err := h.reader.StartAuth(); err != nil {
				_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
					ChatID:    chatID,
					Text:      "❌ " + html.EscapeString(err.Error()),
					ParseMode: "HTML",
				})
				return
			}
			h.setState(cb.From.ID, pendingState{mode: modeAwaitUBCode})
		}
		h.sendUserbotMenu(ctx, chatID, msgID)

	case data == "ub:creds":
		h.setState(cb.From.ID, pendingState{mode: modeAwaitUBCreds})
		h.render(ctx, chatID, msgID,
			"🔑 <b>Настройка API ID и API Hash</b>\n\n"+
				"1. Откройте <a href=\"https://my.telegram.org\">my.telegram.org</a> и войдите с номера юзербота.\n"+
				"2. Откройте <b>API development tools</b> и создайте приложение.\n"+
				"3. Отправьте сюда <b>App api_id</b> и <b>App api_hash</b> (можно скопировать оба поля одним сообщением или сначала отправить только <code>api_id</code>).",
			backMarkup("m:ub"),
		)

	case data == "ub:phone":
		cfg := h.store.Snapshot()
		h.setState(cb.From.ID, pendingState{mode: modeAwaitUBPhone})
		h.render(ctx, chatID, msgID,
			fmt.Sprintf("📱 <b>Номер телефона юзербота</b>\n\nТекущий: <code>%s</code>\n\nОтправьте новый номер в международном формате, например: <code>+998901234567</code>", html.EscapeString(cfg.Userbot.Phone)),
			backMarkup("m:ub"),
		)

	case data == "ub:login":
		if h.reader == nil {
			h.sendUserbotMenu(ctx, chatID, msgID)
			return
		}
		if err := h.reader.StartAuth(); err != nil {
			_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
				ChatID:    chatID,
				Text:      "❌ " + html.EscapeString(err.Error()),
				ParseMode: "HTML",
			})
			return
		}
		h.setState(cb.From.ID, pendingState{mode: modeAwaitUBCode})
		h.sendUserbotMenu(ctx, chatID, msgID)

	case data == "ub:cancelauth":
		h.clearState(cb.From.ID)
		if h.reader != nil {
			h.reader.CancelAuth()
		}
		h.sendUserbotMenu(ctx, chatID, msgID)

	case data == "ub:logout":
		h.render(ctx, chatID, msgID,
			"🚪 <b>Сбросить сессию юзербота?</b>\n\nТекущий вход будет удалён с устройства; после сброса потребуется повторно войти по коду.",
			&telegram.InlineKeyboardMarkup{
				InlineKeyboard: [][]telegram.InlineKeyboardButton{
					{
						{Text: "🗑 Да, сбросить сессию", CallbackData: "ub:logoutok"},
						{Text: "⬅️ Отмена", CallbackData: "m:ub"},
					},
				},
			},
		)

	case data == "ub:logoutok":
		h.clearState(cb.From.ID)
		if h.reader != nil {
			_ = h.reader.Logout()
		}
		h.sendUserbotMenu(ctx, chatID, msgID)

	case strings.HasPrefix(data, "ub:mode:"):
		rawMode := strings.TrimPrefix(data, "ub:mode:")
		var mode config.UserbotMode
		switch config.UserbotMode(rawMode) {
		case config.UserbotModeAuto, config.UserbotModeAlways, config.UserbotModeOff:
			mode = config.UserbotMode(rawMode)
		default:
			return
		}
		prevMode := h.store.Snapshot().Userbot.Mode
		_ = h.store.Update(func(c *config.Config) {
			c.Userbot.Mode = mode
		})
		if h.reader != nil {
			reconnect := prevMode == config.UserbotModeOff || mode == config.UserbotModeOff
			h.reader.NotifyChanged(reconnect)
		}
		h.sendUserbotMenu(ctx, chatID, msgID)

	case strings.HasPrefix(data, "ub:dm:"):
		hrs, err := strconv.Atoi(strings.TrimPrefix(data, "ub:dm:"))
		if err == nil && hrs >= 0 {
			_ = h.store.Update(func(c *config.Config) {
				c.Userbot.AutoCleanDMHours = hrs
			})
		}
		h.sendUserbotMenu(ctx, chatID, msgID)

	case data == "ub:dmclean":
		if h.reader != nil {
			h.reader.CleanDMNow()
			_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
				ChatID: chatID,
				Text:   "🧹 Запустил очистку старых пересылок в тех. чате с ботом...",
			})
		}
	}
}

func (h *Handler) sendUserbotMenu(ctx context.Context, chatID, editMsgID int64) {
	cfg := h.store.Snapshot()
	var st reader.Status
	if h.reader != nil {
		st = h.reader.Status()
	}

	phoneLabel := "<i>не указан</i>"
	if cfg.Userbot.Phone != "" {
		phoneLabel = "<code>" + html.EscapeString(cfg.Userbot.Phone) + "</code>"
	}

	credsLabel := "❌ <i>не заданы</i>"
	if cfg.Userbot.AppID > 0 && cfg.Userbot.AppHash != "" {
		credsLabel = fmt.Sprintf("✅ заданы (<code>%d</code>)", cfg.Userbot.AppID)
	} else if cfg.Userbot.AppID > 0 {
		credsLabel = fmt.Sprintf("⚠️ задан только API ID <code>%d</code>, нужен API Hash", cfg.Userbot.AppID)
	}

	accountLabel := "<i>не авторизован</i>"
	if st.Authorized || cfg.Userbot.UserID != 0 {
		if cfg.Userbot.Username != "" {
			accountLabel = fmt.Sprintf("@%s (<code>%d</code>)", html.EscapeString(cfg.Userbot.Username), cfg.Userbot.UserID)
		} else if cfg.Userbot.UserID != 0 {
			accountLabel = fmt.Sprintf("ID <code>%d</code>", cfg.Userbot.UserID)
		} else {
			accountLabel = "авторизован"
		}
	}

	stateLine := "⚪ Ожидает настройки"
	switch {
	case cfg.Userbot.Mode == config.UserbotModeOff:
		stateLine = "⛔ Отключён"
	case st.AuthStep == reader.AuthConnecting:
		stateLine = "🔄 Подключение и отправка кода..."
	case st.AuthStep == reader.AuthAwaitingCode:
		stateLine = "📨 Ожидает код входа (отправьте с дефисом: <code>1-2-3-4-5</code>)"
	case st.AuthStep == reader.AuthAwaiting2FA:
		stateLine = "🔐 Ожидает облачный пароль 2FA"
	case st.Watching:
		stateLine = "🟢 Активно читает канал (" + html.EscapeString(st.WatchingReason) + ")"
	case st.Connected && st.Authorized:
		stateLine = "🟢 Подключён (" + html.EscapeString(st.WatchingReason) + ")"
	case st.Authorized || st.SessionExists:
		stateLine = "🟡 Сессия есть, подключение..."
	case st.Configured:
		stateLine = "🟠 Данные заданы — нажмите «Войти / Получить код»"
	}

	extra := ""
	if !st.LastForwardAt.IsZero() {
		extra += fmt.Sprintf("\n• Последний пост через юзербота: <b>%s</b>", st.LastForwardAt.Format("15:04:05"))
	}
	if st.LastError != "" {
		extra += "\n• Ошибка: <code>" + html.EscapeString(st.LastError) + "</code>"
	}

	dmCleanLabel := "Выкл"
	if cfg.Userbot.AutoCleanDMHours > 0 {
		dmCleanLabel = fmt.Sprintf("старше %d ч", cfg.Userbot.AutoCleanDMHours)
	}

	text := fmt.Sprintf(
		"📱 <b>Юзербот-читатель (MTProto)</b>\n\n"+
			"Позволяет копировать посты из материнского канала <b>без прав администратора</b> — достаточно подписки запасного аккаунта на канал.\n\n"+
			"• <b>Статус:</b> %s\n"+
			"• <b>Режим:</b> <b>%s</b>\n"+
			"• <b>Телефон:</b> %s\n"+
			"• <b>API ID / Hash:</b> %s\n"+
			"• <b>Аккаунт:</b> %s\n"+
			"• <b>Авточистка тех. чата:</b> <b>%s</b>%s",
		stateLine,
		userbotModeLabel(cfg.Userbot.Mode),
		phoneLabel,
		credsLabel,
		accountLabel,
		dmCleanLabel,
		extra,
	)

	var rows [][]telegram.InlineKeyboardButton
	if st.AuthStep == reader.AuthConnecting || st.AuthStep == reader.AuthAwaitingCode || st.AuthStep == reader.AuthAwaiting2FA {
		rows = append(rows, []telegram.InlineKeyboardButton{{Text: "❌ Отменить вход", CallbackData: "ub:cancelauth"}})
	} else {
		if !st.Configured {
			rows = append(rows, []telegram.InlineKeyboardButton{{Text: "➕ Привязать Telegram-аккаунт (пошагово)", CallbackData: "ub:wizard"}})
		} else {
			loginLabel := "📲 Войти / Получить код"
			if st.Authorized || st.SessionExists {
				loginLabel = "🔄 Переподключить / Проверить вход"
			}
			rows = append(rows, []telegram.InlineKeyboardButton{{Text: loginLabel, CallbackData: "ub:login"}})
		}
	}

	rows = append(rows,
		[]telegram.InlineKeyboardButton{
			{Text: "🔑 Задать API ID и Hash", CallbackData: "ub:creds"},
			{Text: "📱 Сменить телефон", CallbackData: "ub:phone"},
		},
		[]telegram.InlineKeyboardButton{
			{Text: ubModeBtn("Авто", config.UserbotModeAuto, cfg.Userbot.Mode), CallbackData: "ub:mode:auto"},
			{Text: ubModeBtn("Всегда", config.UserbotModeAlways, cfg.Userbot.Mode), CallbackData: "ub:mode:always"},
			{Text: ubModeBtn("Выкл", config.UserbotModeOff, cfg.Userbot.Mode), CallbackData: "ub:mode:off"},
		},
		[]telegram.InlineKeyboardButton{
			{Text: dedupeBtn("Чистка 12ч", 12, cfg.Userbot.AutoCleanDMHours), CallbackData: "ub:dm:12"},
			{Text: dedupeBtn("24ч", 24, cfg.Userbot.AutoCleanDMHours), CallbackData: "ub:dm:24"},
			{Text: dedupeBtn("Выкл", 0, cfg.Userbot.AutoCleanDMHours), CallbackData: "ub:dm:0"},
		},
	)
	if st.Connected && st.Authorized {
		rows = append(rows, []telegram.InlineKeyboardButton{{Text: "🧹 Очистить тех. чат сейчас", CallbackData: "ub:dmclean"}})
	}
	if st.SessionExists || cfg.Userbot.UserID != 0 {
		rows = append(rows, []telegram.InlineKeyboardButton{{Text: "🚪 Сбросить сессию", CallbackData: "ub:logout"}})
	}
	rows = append(rows, []telegram.InlineKeyboardButton{{Text: "🏠 Главное меню", CallbackData: "m:home"}})

	h.render(ctx, chatID, editMsgID, text, &telegram.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func (h *Handler) handleUBCredsInput(ctx context.Context, msg *telegram.Message) {
	appID, appHash, partial, err := parseAPICredentials(msg.Text)
	if err != nil {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID: msg.Chat.ID,
			Text:   "❌ " + err.Error() + "\n\nПример: <code>12345678 0123456789abcdef0123456789abcdef</code>",
			ParseMode: "HTML",
		})
		return
	}
	if partial {
		h.setState(msg.From.ID, pendingState{mode: modeAwaitUBHash, appID: appID})
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID:    msg.Chat.ID,
			Text:      fmt.Sprintf("✅ API ID <code>%d</code> принят.\nТеперь отправьте <b>App api_hash</b> (32 символа):", appID),
			ParseMode: "HTML",
		})
		return
	}

	h.clearState(msg.From.ID)
	_ = h.store.Update(func(c *config.Config) {
		c.Userbot.AppID = appID
		c.Userbot.AppHash = appHash
	})
	if h.reader != nil {
		h.reader.NotifyChanged(true)
	}
	if h.store.Snapshot().Userbot.Phone == "" {
		h.setState(msg.From.ID, pendingState{mode: modeAwaitUBPhone})
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID:    msg.Chat.ID,
			Text:      fmt.Sprintf("✅ API ID (<code>%d</code>) и API Hash сохранены.\n\n📱 <b>Шаг 2 из 3:</b> отправьте номер телефона Telegram-аккаунта в международном формате (например <code>+998901234567</code>):", appID),
			ParseMode: "HTML",
			ReplyMarkup: backMarkup("m:ub"),
		})
		return
	}
	_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
		ChatID:    msg.Chat.ID,
		Text:      fmt.Sprintf("✅ API ID (<code>%d</code>) и API Hash сохранены.\nНажмите <b>📲 Войти / Получить код</b> ниже.", appID),
		ParseMode: "HTML",
	})
	h.sendUserbotMenu(ctx, msg.Chat.ID, 0)
}

func (h *Handler) handleUBHashInput(ctx context.Context, msg *telegram.Message, appID int) {
	match := reAppHash.FindString(strings.TrimSpace(msg.Text))
	if match == "" {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID: msg.Chat.ID,
			Text:   "❌ Нужен корректный 32-символьный App api_hash (буквы a-f и цифры 0-9).",
		})
		return
	}
	h.clearState(msg.From.ID)
	_ = h.store.Update(func(c *config.Config) {
		c.Userbot.AppID = appID
		c.Userbot.AppHash = strings.ToLower(match)
	})
	if h.reader != nil {
		h.reader.NotifyChanged(true)
	}
	if h.store.Snapshot().Userbot.Phone == "" {
		h.setState(msg.From.ID, pendingState{mode: modeAwaitUBPhone})
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID:    msg.Chat.ID,
			Text:      fmt.Sprintf("✅ API ID (<code>%d</code>) и API Hash сохранены.\n\n📱 <b>Шаг 2 из 3:</b> отправьте номер телефона Telegram-аккаунта (например <code>+998901234567</code>):", appID),
			ParseMode: "HTML",
			ReplyMarkup: backMarkup("m:ub"),
		})
		return
	}
	_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
		ChatID:    msg.Chat.ID,
		Text:      fmt.Sprintf("✅ API ID (<code>%d</code>) и API Hash сохранены.\nТеперь нажмите <b>📲 Войти / Получить код</b>.", appID),
		ParseMode: "HTML",
	})
	h.sendUserbotMenu(ctx, msg.Chat.ID, 0)
}

func (h *Handler) handleUBPhoneInput(ctx context.Context, msg *telegram.Message) {
	phone, err := normalizePhone(msg.Text)
	if err != nil {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID: msg.Chat.ID,
			Text:   "❌ " + err.Error(),
		})
		return
	}
	prevCfg := h.store.Snapshot().Userbot
	h.clearState(msg.From.ID)
	if prevCfg.Phone != "" && prevCfg.Phone != phone && h.reader != nil {
		_ = h.reader.Logout()
	}
	_ = h.store.Update(func(c *config.Config) {
		c.Userbot.Phone = phone
	})
	if h.reader != nil {
		h.reader.NotifyChanged(true)
		if h.store.Snapshot().Userbot.IsConfigured() {
			if err := h.reader.StartAuth(); err == nil {
				h.setState(msg.From.ID, pendingState{mode: modeAwaitUBCode})
				_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
					ChatID:    msg.Chat.ID,
					Text:      fmt.Sprintf("✅ Номер <code>%s</code> сохранён.\n\n📨 <b>Шаг 3 из 3:</b> отправляю код входа в Telegram. Когда придёт код, напишите его сюда с дефисом (например <code>1-2-3-4-5</code>).", html.EscapeString(phone)),
					ParseMode: "HTML",
				})
				h.sendUserbotMenu(ctx, msg.Chat.ID, 0)
				return
			}
		}
	}
	h.sendUserbotMenu(ctx, msg.Chat.ID, 0)
}

func (h *Handler) handleUBCodeInput(ctx context.Context, msg *telegram.Message) {
	if h.reader == nil {
		h.clearState(msg.From.ID)
		return
	}
	if err := h.reader.SubmitCode(msg.Text); err != nil {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID: msg.Chat.ID,
			Text:   "❌ " + err.Error(),
		})
		return
	}
	h.clearState(msg.From.ID)
	_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
		ChatID: msg.Chat.ID,
		Text:   "⏳ Код передан в Telegram, проверяю...",
	})
}

func (h *Handler) handleUBPassInput(ctx context.Context, msg *telegram.Message) {
	if h.reader == nil {
		h.clearState(msg.From.ID)
		return
	}
	if err := h.reader.SubmitPassword(msg.Text); err != nil {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID: msg.Chat.ID,
			Text:   "❌ " + err.Error(),
		})
		return
	}
	h.clearState(msg.From.ID)
	_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
		ChatID: msg.Chat.ID,
		Text:   "⏳ Пароль 2FA передан на проверку. (Рекомендуем вручную удалить сообщение с паролем из истории чата.)",
	})
}

func parseAPICredentials(raw string) (appID int, appHash string, partial bool, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, "", false, fmt.Errorf("отправьте App api_id и App api_hash")
	}

	hash := reAppHash.FindString(trimmed)
	// Strip the 32-char hex hash before scanning numeric api_id so digits inside hash aren't misread.
	withoutHash := trimmed
	if hash != "" {
		withoutHash = strings.ReplaceAll(trimmed, hash, " ")
	}
	idStr := reAppID.FindString(withoutHash)
	if idStr == "" {
		return 0, "", false, fmt.Errorf("не найден числовой App api_id")
	}
	v, convErr := strconv.Atoi(idStr)
	if convErr != nil || v <= 0 {
		return 0, "", false, fmt.Errorf("некорректный App api_id")
	}
	if hash == "" {
		return v, "", true, nil
	}
	return v, strings.ToLower(hash), false, nil
}

func normalizePhone(raw string) (string, error) {
	var b strings.Builder
	for _, r := range raw {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	digits := b.String()
	if len(digits) < 9 || len(digits) > 15 {
		return "", fmt.Errorf("некорректный номер телефона — введите от 9 до 15 цифр с кодом страны (например +998901234567)")
	}
	return "+" + digits, nil
}

func userbotModeLabel(mode config.UserbotMode) string {
	switch mode {
	case config.UserbotModeAlways:
		return "Всегда юзербот"
	case config.UserbotModeOff:
		return "Выкл"
	default:
		return "Авто (если бот не админ)"
	}
}

func ubModeBtn(label string, btn, cur config.UserbotMode) string {
	if btn == cur {
		return "• " + label + " •"
	}
	return label
}
