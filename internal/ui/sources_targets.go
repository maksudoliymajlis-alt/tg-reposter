package ui

import (
	"context"
	"fmt"
	"html"
	"strconv"
	"strings"

	"tg-reposter/internal/config"
	"tg-reposter/internal/telegram"
)

func (h *Handler) handleSourceTargetCallback(ctx context.Context, cb *telegram.CallbackQuery, chatID, msgID int64, data string) bool {
	switch {
	case data == "m:srcs":
		h.clearState(cb.From.ID)
		h.sendSourcesMenu(ctx, chatID, msgID)
		return true

	case data == "src:add":
		h.setState(cb.From.ID, pendingState{mode: modeAwaitSource})
		h.sendPickChannelPrompt(
			ctx, chatID, msgID,
			"📡 <b>Добавление материнского канала</b>\n<i>После выбора бот сразу предложит добавить сюда ваши каналы-дубли.</i>",
			"sb:", "m:srcs",
		)
		return true

	case strings.HasPrefix(data, "sb:"):
		id, err := strconv.ParseInt(strings.TrimPrefix(data, "sb:"), 10, 64)
		if err == nil {
			h.clearState(cb.From.ID)
			h.bindSourceByID(ctx, cb.From.ID, chatID, id)
		}
		return true

	case strings.HasPrefix(data, "sv:"):
		srcID, _ := strconv.ParseInt(strings.TrimPrefix(data, "sv:"), 10, 64)
		h.clearState(cb.From.ID)
		h.sendSourceDetail(ctx, chatID, msgID, srcID)
		return true

	case strings.HasPrefix(data, "st:"):
		srcID, _ := strconv.ParseInt(strings.TrimPrefix(data, "st:"), 10, 64)
		_ = h.store.Update(func(c *config.Config) {
			for i := range c.SourceChannels {
				if c.SourceChannels[i].ID == srcID {
					c.SourceChannels[i].Enabled = !c.SourceChannels[i].Enabled
				}
			}
		})
		if h.reader != nil {
			h.reader.NotifyChanged(false)
		}
		h.sendSourceDetail(ctx, chatID, msgID, srcID)
		return true

	case strings.HasPrefix(data, "sr:"):
		srcID, _ := strconv.ParseInt(strings.TrimPrefix(data, "sr:"), 10, 64)
		h.setState(cb.From.ID, pendingState{mode: modeAwaitReplaceSource, sourceID: srcID})
		h.sendPickChannelPrompt(
			ctx, chatID, msgID,
			"🔄 <b>Замена материнского канала</b>\n<i>Все привязанные к нему каналы-дубли сохранятся.</i>",
			"srb:"+strconv.FormatInt(srcID, 10)+":",
			"sv:"+strconv.FormatInt(srcID, 10),
		)
		return true

	case strings.HasPrefix(data, "srb:"):
		oldID, newID, ok := parseTwoIDs(strings.TrimPrefix(data, "srb:"))
		if ok {
			h.clearState(cb.From.ID)
			h.replaceSourceByID(ctx, chatID, oldID, newID)
		}
		return true

	case strings.HasPrefix(data, "sc:"):
		srcID, _ := strconv.ParseInt(strings.TrimPrefix(data, "sc:"), 10, 64)
		cfg := h.store.Snapshot()
		src, ok := cfg.FindSource(srcID)
		if !ok {
			h.sendSourcesMenu(ctx, chatID, msgID)
			return true
		}
		status := h.sourceAccessSummary(ctx, src.ID)
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID:    chatID,
			Text:      fmt.Sprintf("🔍 <b>Проверка материнского канала</b>\n%s\n\n%s", html.EscapeString(src.DisplayName()), status),
			ParseMode: "HTML",
		})
		return true

	case strings.HasPrefix(data, "sd:"):
		srcID, _ := strconv.ParseInt(strings.TrimPrefix(data, "sd:"), 10, 64)
		h.render(ctx, chatID, msgID, "🗑 Точно удалить этот материнский канал и все его дубли?", &telegram.InlineKeyboardMarkup{
			InlineKeyboard: [][]telegram.InlineKeyboardButton{
				{
					{Text: "✅ Да, удалить", CallbackData: "sdok:" + strconv.FormatInt(srcID, 10)},
					{Text: "↩️ Отмена", CallbackData: "sv:" + strconv.FormatInt(srcID, 10)},
				},
			},
		})
		return true

	case strings.HasPrefix(data, "sdok:"):
		srcID, _ := strconv.ParseInt(strings.TrimPrefix(data, "sdok:"), 10, 64)
		_ = h.store.Update(func(c *config.Config) {
			out := c.SourceChannels[:0]
			for _, s := range c.SourceChannels {
				if s.ID != srcID {
					out = append(out, s)
				}
			}
			c.SourceChannels = out
		})
		if h.reader != nil {
			h.reader.NotifyChanged(false)
		}
		h.sendSourcesMenu(ctx, chatID, msgID)
		return true

	case strings.HasPrefix(data, "ta:"):
		srcID, _ := strconv.ParseInt(strings.TrimPrefix(data, "ta:"), 10, 64)
		h.setState(cb.From.ID, pendingState{mode: modeAwaitTarget, sourceID: srcID})
		cfg := h.store.Snapshot()
		srcLabel := ""
		if src, ok := cfg.FindSource(srcID); ok {
			srcLabel = "\n<b>Материнский:</b> " + html.EscapeString(src.DisplayName())
		}
		h.sendPickChannelPrompt(
			ctx, chatID, msgID,
			"🎯 <b>Добавление дублей в связку</b>"+srcLabel+"\n<i>Можно отправить сразу несколько ссылок/@username по одной в строке.</i>",
			"tb:"+strconv.FormatInt(srcID, 10)+":",
			"sv:"+strconv.FormatInt(srcID, 10),
		)
		return true

	case strings.HasPrefix(data, "tb:"):
		srcID, tgtID, ok := parseTwoIDs(strings.TrimPrefix(data, "tb:"))
		if ok {
			h.clearState(cb.From.ID)
			h.bindTargetByID(ctx, chatID, srcID, tgtID)
			h.sendSourceDetail(ctx, chatID, msgID, srcID)
		}
		return true

	case strings.HasPrefix(data, "tp:"):
		tgtID, err := strconv.ParseInt(strings.TrimPrefix(data, "tp:"), 10, 64)
		if err == nil {
			h.sendPickTargetSourcePrompt(ctx, chatID, msgID, tgtID)
		}
		return true

	case strings.HasPrefix(data, "tv:"):
		srcID, tgtID, ok := parseTwoIDs(strings.TrimPrefix(data, "tv:"))
		if ok {
			h.clearState(cb.From.ID)
			h.sendTargetDetail(ctx, chatID, msgID, srcID, tgtID)
		}
		return true

	case strings.HasPrefix(data, "tt:"):
		srcID, tgtID, ok := parseTwoIDs(strings.TrimPrefix(data, "tt:"))
		if ok {
			_ = h.store.Update(func(c *config.Config) {
				for si := range c.SourceChannels {
					if c.SourceChannels[si].ID != srcID {
						continue
					}
					for ti := range c.SourceChannels[si].Targets {
						if c.SourceChannels[si].Targets[ti].ID == tgtID {
							c.SourceChannels[si].Targets[ti].Enabled = !c.SourceChannels[si].Targets[ti].Enabled
						}
					}
				}
			})
			if h.reader != nil {
				h.reader.NotifyChanged(false)
			}
			h.sendTargetDetail(ctx, chatID, msgID, srcID, tgtID)
		}
		return true

	case strings.HasPrefix(data, "ts:"):
		srcID, tgtID, ok := parseTwoIDs(strings.TrimPrefix(data, "ts:"))
		if ok {
			_ = h.store.Update(func(c *config.Config) {
				for si := range c.SourceChannels {
					if c.SourceChannels[si].ID != srcID {
						continue
					}
					for ti := range c.SourceChannels[si].Targets {
						if c.SourceChannels[si].Targets[ti].ID == tgtID {
							c.SourceChannels[si].Targets[ti].StripSource = !c.SourceChannels[si].Targets[ti].StripSource
						}
					}
				}
			})
			h.sendTargetDetail(ctx, chatID, msgID, srcID, tgtID)
		}
		return true

	case strings.HasPrefix(data, "tf:"):
		srcID, tgtID, ok := parseTwoIDs(strings.TrimPrefix(data, "tf:"))
		if ok {
			h.setState(cb.From.ID, pendingState{mode: modeAwaitFooter, sourceID: srcID, targetID: tgtID})
			h.render(
				ctx, chatID, msgID,
				"✍️ Отправьте текст подписи (хвоста), который будет добавляться в конец каждого поста.\n\nНапример: <code>👉 @MoyToshkent</code>\nОтправьте <code>-</code> чтобы убрать подпись, или /cancel для отмены.",
				backMarkup(fmt.Sprintf("tv:%d:%d", srcID, tgtID)),
			)
		}
		return true

	case strings.HasPrefix(data, "tc:"):
		_, tgtID, ok := parseTwoIDs(strings.TrimPrefix(data, "tc:"))
		if ok {
			status := h.checkBotChannelAccess(ctx, tgtID, true)
			_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
				ChatID:    chatID,
				Text:      fmt.Sprintf("🔍 <b>Проверка прав в канале-дубле</b>\nID: <code>%d</code>\n\n%s", tgtID, status),
				ParseMode: "HTML",
			})
		}
		return true

	case strings.HasPrefix(data, "td:"):
		srcID, tgtID, ok := parseTwoIDs(strings.TrimPrefix(data, "td:"))
		if ok {
			h.render(ctx, chatID, msgID, "🗑 Точно отвязать этот канал-дубль от связки?", &telegram.InlineKeyboardMarkup{
				InlineKeyboard: [][]telegram.InlineKeyboardButton{
					{
						{Text: "✅ Да, отвязать", CallbackData: fmt.Sprintf("tdk:%d:%d", srcID, tgtID)},
						{Text: "↩️ Отмена", CallbackData: fmt.Sprintf("tv:%d:%d", srcID, tgtID)},
					},
				},
			})
		}
		return true

	case strings.HasPrefix(data, "tdk:"):
		srcID, tgtID, ok := parseTwoIDs(strings.TrimPrefix(data, "tdk:"))
		if ok {
			_ = h.store.Update(func(c *config.Config) {
				for si := range c.SourceChannels {
					if c.SourceChannels[si].ID != srcID {
						continue
					}
					out := c.SourceChannels[si].Targets[:0]
					for _, t := range c.SourceChannels[si].Targets {
						if t.ID != tgtID {
							out = append(out, t)
						}
					}
					c.SourceChannels[si].Targets = out
				}
			})
			if h.reader != nil {
				h.reader.NotifyChanged(false)
			}
			h.sendSourceDetail(ctx, chatID, msgID, srcID)
		}
		return true
	}

	return false
}

func (h *Handler) sendSourcesMenu(ctx context.Context, chatID, editMsgID int64) {
	cfg := h.store.Snapshot()
	var rows [][]telegram.InlineKeyboardButton
	for _, src := range cfg.SourceChannels {
		icon := "⏸"
		if src.Enabled {
			icon = "🟢"
		}
		label := fmt.Sprintf("%s %s (дублей: %d)", icon, src.DisplayName(), len(src.Targets))
		rows = append(rows, []telegram.InlineKeyboardButton{
			{Text: label, CallbackData: "sv:" + strconv.FormatInt(src.ID, 10)},
		})
	}
	rows = append(rows, []telegram.InlineKeyboardButton{{Text: "➕ Добавить материнский канал", CallbackData: "src:add"}})
	rows = append(rows, []telegram.InlineKeyboardButton{{Text: "📱 Юзербот-читатель", CallbackData: "m:ub"}})
	rows = append(rows, []telegram.InlineKeyboardButton{{Text: "🏠 Главное меню", CallbackData: "m:home"}})

	text := fmt.Sprintf(
		"📡 <b>Материнские каналы (%d)</b>\n\nУ каждого материнского канала — свой список дублей, куда отправляются его посты.\nВыберите канал, чтобы настроить его дубли:",
		len(cfg.SourceChannels),
	)
	if len(cfg.SourceChannels) == 0 {
		text = "📡 <b>Материнские каналы</b>\n\nПока нет ни одного канала.\nНажмите <b>«➕ Добавить материнский канал»</b> — после выбора бот сразу попросит добавить для него каналы-дубли."
	}
	h.render(ctx, chatID, editMsgID, text, &telegram.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func (h *Handler) sendSourceDetail(ctx context.Context, chatID, editMsgID, srcID int64) {
	cfg := h.store.Snapshot()
	src, ok := cfg.FindSource(srcID)
	if !ok {
		h.sendSourcesMenu(ctx, chatID, editMsgID)
		return
	}

	srcIDStr := strconv.FormatInt(src.ID, 10)
	stateStr := "⏸ На паузе"
	togLabel := "▶️ Включить связку"
	if src.Enabled {
		stateStr = "🟢 Активен"
		togLabel = "⏸ На паузу связку"
	}

	readMode := h.sourceReadBadge(cfg, src)
	var rows [][]telegram.InlineKeyboardButton
	var tgtList strings.Builder

	for _, t := range src.Targets {
		icon := "⏸"
		if t.Enabled {
			icon = "🟢"
		}
		if t.LastError != "" {
			icon = "⚠️"
		}
		tgtList.WriteString("\n  " + icon + " " + html.EscapeString(t.Ref().DisplayName()))
		rows = append(rows, []telegram.InlineKeyboardButton{
			{Text: icon + " " + t.Ref().DisplayName(), CallbackData: fmt.Sprintf("tv:%d:%d", src.ID, t.ID)},
		})
	}
	if len(src.Targets) == 0 {
		tgtList.WriteString("\n  <i>дубли ещё не добавлены</i>")
	}

	rows = append(rows,
		[]telegram.InlineKeyboardButton{{Text: "➕ Добавить дубли сюда", CallbackData: "ta:" + srcIDStr}},
		[]telegram.InlineKeyboardButton{
			{Text: togLabel, CallbackData: "st:" + srcIDStr},
			{Text: "🔄 Заменить источник", CallbackData: "sr:" + srcIDStr},
		},
		[]telegram.InlineKeyboardButton{
			{Text: "🔍 Проверить доступ", CallbackData: "sc:" + srcIDStr},
			{Text: "🗑 Удалить связку", CallbackData: "sd:" + srcIDStr},
		},
		[]telegram.InlineKeyboardButton{
			{Text: "⬅️ Все материнские", CallbackData: "m:srcs"},
			{Text: "🏠 Меню", CallbackData: "m:home"},
		},
	)

	text := fmt.Sprintf(
		"📡 <b>%s</b>\nID: <code>%d</code>\n<b>Статус:</b> %s\n<b>Чтение:</b> %s\n\n🎯 <b>Куда дублировать (%d):</b>%s",
		html.EscapeString(src.DisplayName()),
		src.ID,
		stateStr,
		readMode,
		len(src.Targets),
		tgtList.String(),
	)
	h.render(ctx, chatID, editMsgID, text, &telegram.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func (h *Handler) sendTargetDetail(ctx context.Context, chatID, editMsgID, srcID, tgtID int64) {
	cfg := h.store.Snapshot()
	src, ok := cfg.FindSource(srcID)
	if !ok {
		h.sendSourcesMenu(ctx, chatID, editMsgID)
		return
	}
	found, ok := src.FindTarget(tgtID)
	if !ok {
		h.sendSourceDetail(ctx, chatID, editMsgID, srcID)
		return
	}

	status := "⏸ На паузе"
	togText := "▶️ Включить"
	if found.Enabled {
		status = "🟢 Активен"
		togText = "⏸ На паузу"
	}
	stripText := "🧹 Вырезать @" + strings.TrimPrefix(src.Username, "@") + ": ВЫКЛ"
	if found.StripSource {
		stripText = "🧹 Вырезать @источник: ВКЛ"
	}
	footer := "<i>нет</i>"
	if found.Footer != "" {
		footer = "<code>" + html.EscapeString(found.Footer) + "</code>"
	}
	errLine := ""
	if found.LastError != "" {
		errLine = "\n⚠️ <b>Последняя ошибка:</b> <code>" + html.EscapeString(found.LastError) + "</code>\n"
	}

	pair := fmt.Sprintf("%d:%d", src.ID, found.ID)
	text := fmt.Sprintf(
		"🎯 <b>%s</b>\nID: <code>%d</code>\n<b>Из материнского:</b> %s\n<b>Статус:</b> %s\n<b>Подпись в конце:</b> %s\n%s",
		html.EscapeString(found.Ref().DisplayName()),
		found.ID,
		html.EscapeString(src.DisplayName()),
		status,
		footer,
		errLine,
	)

	rows := [][]telegram.InlineKeyboardButton{
		{
			{Text: togText, CallbackData: "tt:" + pair},
			{Text: "✍️ Подпись", CallbackData: "tf:" + pair},
		},
		{{Text: stripText, CallbackData: "ts:" + pair}},
	}
	rows = append(rows,
		[]telegram.InlineKeyboardButton{
			{Text: "🔍 Проверить права", CallbackData: "tc:" + pair},
			{Text: "🗑 Отвязать", CallbackData: "td:" + pair},
		},
		[]telegram.InlineKeyboardButton{
			{Text: "⬅️ Назад к связке", CallbackData: "sv:" + strconv.FormatInt(src.ID, 10)},
		},
	)
	markup := &telegram.InlineKeyboardMarkup{InlineKeyboard: rows}
	h.render(ctx, chatID, editMsgID, text, markup)
}

func (h *Handler) sendPickTargetSourcePrompt(ctx context.Context, chatID, editMsgID, tgtID int64) {
	cfg := h.store.Snapshot()
	if len(cfg.SourceChannels) == 0 {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID:    chatID,
			Text:      "ℹ️ Сначала добавьте хотя бы один материнский канал в /start → <b>📡 Мои материнские каналы</b>.",
			ParseMode: "HTML",
		})
		return
	}
	if len(cfg.SourceChannels) == 1 {
		srcID := cfg.SourceChannels[0].ID
		h.bindTargetByID(ctx, chatID, srcID, tgtID)
		h.sendSourceDetail(ctx, chatID, editMsgID, srcID)
		return
	}

	var rows [][]telegram.InlineKeyboardButton
	for _, s := range cfg.SourceChannels {
		if s.ID == tgtID {
			continue
		}
		rows = append(rows, []telegram.InlineKeyboardButton{
			{Text: "📡 " + s.DisplayName(), CallbackData: fmt.Sprintf("tb:%d:%d", s.ID, tgtID)},
		})
	}
	rows = append(rows, []telegram.InlineKeyboardButton{{Text: "🏠 Главное меню", CallbackData: "m:home"}})
	h.render(ctx, chatID, editMsgID, "🎯 <b>В какой материнский канал добавить этот дубль?</b>", &telegram.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func (h *Handler) handleBindSourceInput(ctx context.Context, msg *telegram.Message) {
	chats, errs := h.resolveInputChats(ctx, msg)
	if len(chats) == 0 {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID:    msg.Chat.ID,
			Text:      "❌ Не удалось найти канал: " + strings.Join(errs, "; ") + "\n\nПопробуйте переслать пост из канала или отправьте @username.",
			ParseMode: "HTML",
		})
		return
	}
	h.bindSourceChat(ctx, msg.From.ID, msg.Chat.ID, chats[0])
}

func (h *Handler) handleReplaceSourceInput(ctx context.Context, msg *telegram.Message, oldSourceID int64) {
	chats, errs := h.resolveInputChats(ctx, msg)
	if len(chats) == 0 {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID:    msg.Chat.ID,
			Text:      "❌ Не удалось найти канал: " + strings.Join(errs, "; "),
			ParseMode: "HTML",
		})
		return
	}
	h.clearState(msg.From.ID)
	h.replaceSourceChat(ctx, msg.Chat.ID, oldSourceID, chats[0])
}

func (h *Handler) bindSourceByID(ctx context.Context, userID, replyChatID, channelID int64) {
	ch, err := h.tg.GetChat(ctx, channelID)
	if err != nil {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{ChatID: replyChatID, Text: "❌ Ошибка getChat: " + err.Error()})
		return
	}
	h.bindSourceChat(ctx, userID, replyChatID, ch)
}

func (h *Handler) bindSourceChat(ctx context.Context, userID, replyChatID int64, ch *telegram.Chat) {
	ref := config.ChannelRef{ID: ch.ID, Title: ch.Title, Username: ch.Username}
	_ = h.store.RecordKnownChat(ref)

	alreadyExists := false
	_ = h.store.Update(func(c *config.Config) {
		for i := range c.SourceChannels {
			if c.SourceChannels[i].ID == ch.ID {
				c.SourceChannels[i].Title = ch.Title
				c.SourceChannels[i].Username = ch.Username
				c.SourceChannels[i].Enabled = true
				alreadyExists = true
				return
			}
		}
		var initialTargets []config.TargetChannel
		if len(c.SourceChannels) == 0 && len(c.TargetChannels) > 0 {
			for _, lt := range c.TargetChannels {
				if lt.ID != ch.ID {
					initialTargets = append(initialTargets, lt)
				}
			}
			c.TargetChannels = nil
		}
		c.SourceChannels = append(c.SourceChannels, config.SourceChannel{
			ID:       ch.ID,
			Title:    ch.Title,
			Username: ch.Username,
			Enabled:  true,
			Targets:  initialTargets,
		})
	})

	if h.reader != nil {
		h.reader.NotifyChanged(false)
	}

	access := h.sourceAccessSummary(ctx, ch.ID)
	h.setState(userID, pendingState{mode: modeAwaitTarget, sourceID: ch.ID})

	verb := "добавлен"
	if alreadyExists {
		verb = "выбран"
	}

	cfg := h.store.Snapshot()
	var rows [][]telegram.InlineKeyboardButton
	for _, k := range cfg.KnownChats {
		if k.ID == ch.ID {
			continue
		}
		rows = append(rows, []telegram.InlineKeyboardButton{
			{Text: "🎯 + " + k.DisplayName(), CallbackData: fmt.Sprintf("tb:%d:%d", ch.ID, k.ID)},
		})
	}
	rows = append(rows, []telegram.InlineKeyboardButton{{Text: "✅ Готово / Открыть связку", CallbackData: "sv:" + strconv.FormatInt(ch.ID, 10)}})

	_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
		ChatID: replyChatID,
		Text: fmt.Sprintf(
			"✅ Материнский канал %s:\n<b>%s</b>\n%s\n\n🎯 <b>Теперь отправьте сюда каналы-дубли</b>, куда дублировать посты из этого канала (можно сразу списком по одной <code>@ссылке</code> в строке или кнопками ниже):",
			verb,
			html.EscapeString(ref.DisplayName()),
			access,
		),
		ParseMode:   "HTML",
		ReplyMarkup: &telegram.InlineKeyboardMarkup{InlineKeyboard: rows},
	})
}

func (h *Handler) replaceSourceByID(ctx context.Context, replyChatID, oldSourceID, newChannelID int64) {
	ch, err := h.tg.GetChat(ctx, newChannelID)
	if err != nil {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{ChatID: replyChatID, Text: "❌ Ошибка getChat: " + err.Error()})
		return
	}
	h.replaceSourceChat(ctx, replyChatID, oldSourceID, ch)
}

func (h *Handler) replaceSourceChat(ctx context.Context, replyChatID, oldSourceID int64, ch *telegram.Chat) {
	ref := config.ChannelRef{ID: ch.ID, Title: ch.Title, Username: ch.Username}
	_ = h.store.RecordKnownChat(ref)

	_ = h.store.Update(func(c *config.Config) {
		for i := range c.SourceChannels {
			if c.SourceChannels[i].ID == oldSourceID {
				c.SourceChannels[i].ID = ch.ID
				c.SourceChannels[i].Title = ch.Title
				c.SourceChannels[i].Username = ch.Username
				filtered := c.SourceChannels[i].Targets[:0]
				for _, t := range c.SourceChannels[i].Targets {
					if t.ID != ch.ID {
						filtered = append(filtered, t)
					}
				}
				c.SourceChannels[i].Targets = filtered
				break
			}
		}
	})

	if h.reader != nil {
		h.reader.NotifyChanged(false)
	}
	access := h.sourceAccessSummary(ctx, ch.ID)
	_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
		ChatID:    replyChatID,
		Text:      fmt.Sprintf("🔄 Материнский канал заменён на <b>%s</b> (все дубли сохранены).\n\n%s", html.EscapeString(ref.DisplayName()), access),
		ParseMode: "HTML",
	})
	h.sendSourceDetail(ctx, replyChatID, 0, ch.ID)
}

func (h *Handler) handleAddTargetInput(ctx context.Context, msg *telegram.Message, sourceID int64) {
	chats, errs := h.resolveInputChats(ctx, msg)
	if len(chats) == 0 {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID:    msg.Chat.ID,
			Text:      "❌ Не удалось найти канал(ы): " + strings.Join(errs, "; "),
			ParseMode: "HTML",
		})
		return
	}
	h.clearState(msg.From.ID)

	var report []string
	for _, ch := range chats {
		report = append(report, h.addTargetToSource(ctx, sourceID, ch))
	}
	if len(errs) > 0 {
		report = append(report, "⚠️ Ошибки: "+strings.Join(errs, "; "))
	}
	_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
		ChatID:    msg.Chat.ID,
		Text:      strings.Join(report, "\n\n"),
		ParseMode: "HTML",
	})
	h.sendSourceDetail(ctx, msg.Chat.ID, 0, sourceID)
}

func (h *Handler) bindTargetByID(ctx context.Context, replyChatID, sourceID, targetID int64) {
	ch, err := h.tg.GetChat(ctx, targetID)
	if err != nil {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{ChatID: replyChatID, Text: "❌ Ошибка getChat: " + err.Error()})
		return
	}
	msg := h.addTargetToSource(ctx, sourceID, ch)
	_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{ChatID: replyChatID, Text: msg, ParseMode: "HTML"})
}

func (h *Handler) addTargetToSource(ctx context.Context, sourceID int64, ch *telegram.Chat) string {
	if ch.ID == sourceID {
		return fmt.Sprintf("⚠️ %s — это сам материнский канал этой связки.", html.EscapeString(ch.Title))
	}

	ref := config.ChannelRef{ID: ch.ID, Title: ch.Title, Username: ch.Username}
	_ = h.store.RecordKnownChat(ref)

	defaultFooter := ""
	if ch.Username != "" {
		defaultFooter = "👉 @" + strings.TrimPrefix(ch.Username, "@")
	}

	alreadyExists := false
	foundSource := false
	_ = h.store.Update(func(c *config.Config) {
		for si := range c.SourceChannels {
			if c.SourceChannels[si].ID != sourceID {
				continue
			}
			foundSource = true
			for ti := range c.SourceChannels[si].Targets {
				if c.SourceChannels[si].Targets[ti].ID == ch.ID {
					c.SourceChannels[si].Targets[ti].Title = ch.Title
					c.SourceChannels[si].Targets[ti].Username = ch.Username
					c.SourceChannels[si].Targets[ti].LastError = ""
					alreadyExists = true
					return
				}
			}
			c.SourceChannels[si].Targets = append(c.SourceChannels[si].Targets, config.TargetChannel{
				ID:          ch.ID,
				Title:       ch.Title,
				Username:    ch.Username,
				Enabled:     true,
				Footer:      defaultFooter,
				StripSource: true,
			})
			return
		}
	})
	if !foundSource {
		return "❌ Материнский канал связки не найден."
	}

	if h.reader != nil {
		h.reader.NotifyChanged(false)
	}

	access := h.checkBotChannelAccess(ctx, ch.ID, true)
	verb := "добавлен"
	if alreadyExists {
		verb = "обновлён"
	}
	return fmt.Sprintf("✅ Дубль %s: <b>%s</b>\n%s", verb, html.EscapeString(ref.DisplayName()), access)
}

func (h *Handler) handleSetFooterInput(ctx context.Context, msg *telegram.Message, sourceID, targetID int64) {
	val := strings.TrimSpace(msg.Text)
	if val == "-" {
		val = ""
	}
	h.clearState(msg.From.ID)
	_ = h.store.Update(func(c *config.Config) {
		for si := range c.SourceChannels {
			if c.SourceChannels[si].ID != sourceID {
				continue
			}
			for ti := range c.SourceChannels[si].Targets {
				if c.SourceChannels[si].Targets[ti].ID == targetID {
					c.SourceChannels[si].Targets[ti].Footer = val
				}
			}
		}
	})
	h.sendTargetDetail(ctx, msg.Chat.ID, 0, sourceID, targetID)
}

func (h *Handler) sourceReadBadge(cfg config.Config, src config.SourceChannel) string {
	if !src.Enabled {
		return "⏸ на паузе"
	}
	if h.reader != nil && h.reader.IsWatchingChannel(src.ID) {
		return "📱 юзербот (<code>" + html.EscapeString(cfg.Userbot.Phone) + "</code>)"
	}
	if cfg.Userbot.Mode == config.UserbotModeAlways {
		return "📱 юзербот (режим «Всегда»)"
	}
	if h.reader != nil && !h.reader.Status().Authorized && cfg.Userbot.Mode != config.UserbotModeOff {
		return "🤖 Bot API или 📱 Юзербот"
	}
	return "🤖 Bot API"
}

func parseTwoIDs(rest string) (int64, int64, bool) {
	a, b, ok := strings.Cut(rest, ":")
	if !ok {
		return 0, 0, false
	}
	v1, err1 := strconv.ParseInt(a, 10, 64)
	v2, err2 := strconv.ParseInt(b, 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return v1, v2, true
}
