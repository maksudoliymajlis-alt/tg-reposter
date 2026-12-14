package ui

import (
	"context"
	"fmt"
	"html"
	"strconv"
	"strings"

	"tg-reposter/internal/telegram"
)

func formatUserDisplayName(u *telegram.User) string {
	if u == nil {
		return ""
	}
	name := strings.TrimSpace(strings.TrimSpace(u.FirstName + " " + u.LastName))
	if u.Username != "" {
		if name != "" {
			return name + " (@" + u.Username + ")"
		}
		return "@" + u.Username
	}
	return name
}

func (h *Handler) handleAdminCallback(ctx context.Context, cb *telegram.CallbackQuery, chatID, msgID int64, data string) {
	isOwner := h.store.IsOwner(cb.From.ID)

	switch {
	case data == "m:adm":
		h.clearState(cb.From.ID)
		h.sendAdminsMenu(ctx, chatID, msgID, cb.From.ID)

	case data == "adm:add":
		if !isOwner {
			h.sendAdminsMenu(ctx, chatID, msgID, cb.From.ID)
			return
		}
		h.setState(cb.From.ID, pendingState{mode: modeAwaitAdminAdd})
		text := "➕ <b>Добавление администратора</b>\n\n" +
			"Выберите любой удобный способ:\n" +
			"1️⃣ <b>Перешлите</b> сюда любое сообщение от человека (если у него не скрыта пересылка).\n" +
			"2️⃣ Или отправьте его числовой <b>Telegram ID</b> (можно несколько через пробел или запятую).\n\n" +
			"💡 <i>Лайфхак: пусть человек просто нажмёт /start в этом боте — бот сам покажет ему его Telegram ID.</i>"
		h.render(ctx, chatID, msgID, text, backMarkup("m:adm"))

	case strings.HasPrefix(data, "adm:del:"):
		if !isOwner {
			h.sendAdminsMenu(ctx, chatID, msgID, cb.From.ID)
			return
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(data, "adm:del:"), 10, 64)
		if err == nil {
			_, _ = h.store.RemoveAdmin(id)
		}
		h.sendAdminsMenu(ctx, chatID, msgID, cb.From.ID)
	}
}

func (h *Handler) sendAdminsMenu(ctx context.Context, chatID, editMsgID, viewerID int64) {
	cfg := h.store.Snapshot()
	isOwner := h.store.IsOwner(viewerID)

	var lines strings.Builder
	var rows [][]telegram.InlineKeyboardButton

	for i, id := range cfg.AdminIDs {
		role := "Админ"
		icon := "👤"
		if i == 0 {
			role = "Владелец"
			icon = "👑"
		}
		label := ""
		if cfg.AdminNames != nil {
			label = cfg.AdminNames[id]
		}
		if label != "" {
			fmt.Fprintf(&lines, "\n%d. %s <b>%s</b> — <code>%d</code> (%s)", i+1, icon, html.EscapeString(label), id, role)
		} else {
			fmt.Fprintf(&lines, "\n%d. %s <code>%d</code> (%s)", i+1, icon, id, role)
		}

		if isOwner && i > 0 {
			btnName := strconv.FormatInt(id, 10)
			if label != "" {
				btnName = label
				if runes := []rune(btnName); len(runes) > 28 {
					btnName = string(runes[:28]) + "…"
				}
			}
			rows = append(rows, []telegram.InlineKeyboardButton{
				{Text: "❌ Удалить: " + btnName, CallbackData: "adm:del:" + strconv.FormatInt(id, 10)},
			})
		}
	}

	note := "<i>Только главный администратор (владелец) может добавлять и удалять других админов.</i>"
	if isOwner {
		rows = append([][]telegram.InlineKeyboardButton{
			{{Text: "➕ Добавить администратора", CallbackData: "adm:add"}},
		}, rows...)
		note = "<i>Назначенные админы получают полный доступ к управлению каналами, фильтрами и рерайтом. Владельца удалить нельзя.</i>"
	}
	rows = append(rows, []telegram.InlineKeyboardButton{{Text: "🏠 Главное меню", CallbackData: "m:home"}})

	text := fmt.Sprintf(
		"👥 <b>Администраторы бота (%d)</b>\n%s\n\n%s",
		len(cfg.AdminIDs),
		lines.String(),
		note,
	)
	h.render(ctx, chatID, editMsgID, text, &telegram.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func (h *Handler) handleAddAdminInput(ctx context.Context, msg *telegram.Message) {
	if !h.store.IsOwner(msg.From.ID) {
		h.clearState(msg.From.ID)
		h.sendHome(ctx, msg.Chat.ID, 0)
		return
	}

	type candidate struct {
		id   int64
		name string
	}
	var cands []candidate

	// 1. Forwarded message from user (Bot API 7.0+ forward_origin)
	if msg.ForwardOrigin != nil {
		if msg.ForwardOrigin.SenderUser != nil {
			u := msg.ForwardOrigin.SenderUser
			if u.IsBot {
				_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
					ChatID: msg.Chat.ID,
					Text:   "❌ Бота нельзя назначить администратором. Перешлите сообщение от обычного пользователя или введите его числовой ID.",
				})
				return
			}
			cands = append(cands, candidate{id: u.ID, name: formatUserDisplayName(u)})
		} else if msg.ForwardOrigin.Type == "hidden_user" {
			_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
				ChatID:    msg.Chat.ID,
				Text:      "⚠️ У этого пользователя скрыт аккаунт при пересылке.\n\nПопросите его нажать /start в этом боте — бот покажет его числовой ID, затем отправьте этот ID сюда.",
				ParseMode: "HTML",
			})
			return
		}
	}

	// 2. Numeric Telegram user IDs in message text
	if len(cands) == 0 {
		raw := strings.Fields(strings.NewReplacer(",", " ", ";", " ", "\n", " ").Replace(msg.Text))
		for _, tok := range raw {
			id, err := strconv.ParseInt(strings.TrimSpace(tok), 10, 64)
			if err == nil && id > 0 {
				cands = append(cands, candidate{id: id})
			}
		}
	}

	if len(cands) == 0 {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID:    msg.Chat.ID,
			Text:      "❌ Не удалось определить Telegram ID.\n\nОтправьте числовой ID (например <code>123456789</code>) или перешлите сообщение от нужного пользователя.",
			ParseMode: "HTML",
		})
		return
	}

	h.clearState(msg.From.ID)

	var addedLines []string
	var existedLines []string
	for _, c := range cands {
		added, err := h.store.AddAdmin(c.id, c.name)
		if err != nil {
			continue
		}
		label := fmt.Sprintf("<code>%d</code>", c.id)
		if c.name != "" {
			label = fmt.Sprintf("%s (<code>%d</code>)", html.EscapeString(c.name), c.id)
		}
		if added {
			addedLines = append(addedLines, "• "+label)
			// Best-effort welcome ping to newly appointed admin (succeeds if they already pressed /start).
			_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
				ChatID:    c.id,
				Text:      "✅ <b>Вас назначили администратором бота!</b>\n\nНажмите /start, чтобы открыть панель управления.",
				ParseMode: "HTML",
			})
		} else {
			existedLines = append(existedLines, "• "+label)
		}
	}

	var report strings.Builder
	if len(addedLines) > 0 {
		report.WriteString("✅ <b>Добавлены администраторы:</b>\n")
		report.WriteString(strings.Join(addedLines, "\n"))
	}
	if len(existedLines) > 0 {
		if report.Len() > 0 {
			report.WriteString("\n\n")
		}
		report.WriteString("ℹ️ <b>Уже были в списке админов:</b>\n")
		report.WriteString(strings.Join(existedLines, "\n"))
	}
	if report.Len() > 0 {
		_, _ = h.tg.SendMessage(ctx, telegram.SendMessageParams{
			ChatID:    msg.Chat.ID,
			Text:      report.String(),
			ParseMode: "HTML",
		})
	}
	h.sendAdminsMenu(ctx, msg.Chat.ID, 0, msg.From.ID)
}
