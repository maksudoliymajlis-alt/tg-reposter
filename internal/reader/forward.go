package reader

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/gotd/td/constant"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"tg-reposter/internal/config"
)

// ToMTProtoChannelID converts a Bot API channel ID (-100...) into a raw MTProto channel ID.
func ToMTProtoChannelID(botChatID int64) (int64, bool) {
	p := constant.TDLibPeerID(botChatID)
	if !p.IsChannel() {
		return 0, false
	}
	return p.ToPlain(), true
}

// ToBotAPIChannelID converts a raw MTProto channel ID into a Bot API channel ID (-100...).
func ToBotAPIChannelID(mtprotoChannelID int64) int64 {
	if mtprotoChannelID <= 0 {
		return 0
	}
	var p constant.TDLibPeerID
	p.Channel(mtprotoChannelID)
	return int64(p)
}

func (m *Manager) resetSessionState() {
	m.clearTargets()

	m.peerMu.Lock()
	m.botPeer = nil
	m.botUser = nil
	m.botStarted = false
	m.channelPeers = make(map[int64]resolvedChannel)
	m.joinedOnce = make(map[int64]bool)
	m.initializedCh = make(map[int64]bool)
	m.restrictedChErr = make(map[int64]bool)
	m.peerMu.Unlock()

	m.msgMu.Lock()
	for _, buf := range m.albums {
		if buf.timer != nil {
			buf.timer.Stop()
		}
	}
	m.albums = make(map[string]*albumPending)
	m.seenIDs = make(map[int64]map[int]struct{})
	m.msgMu.Unlock()

	for {
		select {
		case <-m.forwardCh:
		default:
			return
		}
	}
}

func (m *Manager) clearTargets() {
	m.targetMu.Lock()
	m.mtprotoToBot = make(map[int64]int64)
	m.watchedBotIDs = make(map[int64]bool)
	m.targetMu.Unlock()
}

func (m *Manager) lookupWatchedMTProto(mtprotoID int64) (int64, bool) {
	m.targetMu.RLock()
	defer m.targetMu.RUnlock()
	id, ok := m.mtprotoToBot[mtprotoID]
	return id, ok
}

func (m *Manager) isBotChannelWatched(botChatID int64) bool {
	m.targetMu.RLock()
	defer m.targetMu.RUnlock()
	return m.watchedBotIDs[botChatID]
}

func (m *Manager) watchLoop(ctx context.Context, api *tg.Client) error {
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		m.forwardWorker(ctx, api)
	}()
	defer func() {
		<-workerDone
	}()

	syncOnce := func() {
		cfg := m.store.Snapshot()
		needed, reason := m.collectNeededSources(ctx, cfg)
		if len(needed) == 0 {
			m.clearTargets()
			m.updateWatchState(false, reason)
			return
		}

		if err := m.ensureBotStarted(ctx, api); err != nil {
			m.clearTargets()
			m.updateWatchState(false, "ошибка диалога с ботом")
			m.setLastError("бот DM: " + err.Error())
			log.Printf("userbot ensureBotStarted failed: %v", err)
			return
		}

		newMTProto := make(map[int64]int64, len(needed))
		newWatched := make(map[int64]bool, len(needed))
		type resolvedTarget struct {
			src config.SourceChannel
			rc  resolvedChannel
		}
		ready := make([]resolvedTarget, 0, len(needed))
		var firstErr string

		for _, src := range needed {
			rc, err := m.ensureSourcePeer(ctx, api, src.Ref())
			if err != nil {
				if firstErr == "" {
					firstErr = src.DisplayName() + ": " + err.Error()
				}
				log.Printf("userbot ensureSourcePeer(%d %q) failed: %v", src.ID, src.Username, err)
				m.maybeAlertSourceError(src, err)
				continue
			}
			newMTProto[rc.mtprotoID] = src.ID
			newWatched[src.ID] = true
			ready = append(ready, resolvedTarget{src: src, rc: rc})
		}

		m.targetMu.Lock()
		m.mtprotoToBot = newMTProto
		m.watchedBotIDs = newWatched
		m.targetMu.Unlock()

		if len(ready) == 0 {
			m.updateWatchState(false, "не найдены материнские каналы")
			if firstErr != "" {
				m.setLastError(firstErr)
			}
			return
		}

		watchReason := fmt.Sprintf("читает %d канал(ов)", len(ready))
		if len(needed) == 1 {
			watchReason = reason
		}
		m.updateWatchState(true, watchReason)

		for i, item := range ready {
			if ctx.Err() != nil {
				return
			}
			if i > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(150 * time.Millisecond):
				}
			}
			if err := m.pollChannelHistory(ctx, api, item.src.Ref(), item.rc); err != nil {
				if wait, fErr := tgerr.FloodWait(ctx, err); wait {
					if fErr != nil {
						return
					}
				} else {
					if firstErr == "" {
						firstErr = item.src.DisplayName() + ": " + err.Error()
					}
					log.Printf("userbot pollChannelHistory(%s) failed: %v", item.src.DisplayName(), err)
				}
			}
		}
		m.setLastError(firstErr)
	}

	syncOnce()

	ticker := time.NewTicker(22 * time.Second)
	defer ticker.Stop()

	cleanInitTimer := time.NewTimer(90 * time.Second)
	defer cleanInitTimer.Stop()
	cleanTicker := time.NewTicker(1 * time.Hour)
	defer cleanTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-m.syncWakeCh:
			syncOnce()
		case <-ticker.C:
			syncOnce()
		case <-cleanInitTimer.C:
			m.cleanOldBotDMMessages(ctx, api, false)
		case <-cleanTicker.C:
			m.cleanOldBotDMMessages(ctx, api, false)
		case <-m.cleanDMCh:
			m.cleanOldBotDMMessages(ctx, api, true)
		}
	}
}

func (m *Manager) collectNeededSources(ctx context.Context, cfg config.Config) ([]config.SourceChannel, string) {
	if !cfg.Enabled {
		return nil, "репост на паузе"
	}
	active := cfg.ActiveSources()
	if len(active) == 0 {
		return nil, "нет активных материнских каналов"
	}
	var withTargets []config.SourceChannel
	for _, s := range active {
		if len(s.ActiveTargets()) > 0 {
			withTargets = append(withTargets, s)
		}
	}
	if len(withTargets) == 0 {
		return nil, "нет активных каналов-дублей"
	}
	switch cfg.Userbot.Mode {
	case config.UserbotModeOff:
		return nil, "юзербот отключён"
	case config.UserbotModeAlways:
		return withTargets, "режим «Всегда юзербот»"
	default:
		var needed []config.SourceChannel
		for _, src := range withTargets {
			if !m.isBotAdminCached(ctx, src.ID) {
				needed = append(needed, src)
			}
		}
		if len(needed) == 0 {
			return nil, "все каналы через Bot API (бот админ)"
		}
		return needed, "бот не админ — читает юзербот"
	}
}

func (m *Manager) isBotAdminCached(ctx context.Context, channelID int64) bool {
	if m.botChecker == nil || m.botID == 0 {
		return false
	}
	m.adminCacheMu.Lock()
	ent, ok := m.adminCache[channelID]
	m.adminCacheMu.Unlock()
	if ok && time.Since(ent.checkedAt) < 2*time.Minute {
		return ent.isAdmin
	}

	checkCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	cm, err := m.botChecker.GetChatMember(checkCtx, channelID, m.botID)
	cancel()

	isAdmin := err == nil && cm != nil && (cm.Status == "administrator" || cm.Status == "creator")
	m.adminCacheMu.Lock()
	m.adminCache[channelID] = adminCacheEntry{isAdmin: isAdmin, checkedAt: time.Now()}
	m.adminCacheMu.Unlock()
	return isAdmin
}

func (m *Manager) ensureBotStarted(ctx context.Context, api *tg.Client) error {
	m.peerMu.Lock()
	peer := m.botPeer
	botUsr := m.botUser
	started := m.botStarted
	m.peerMu.Unlock()

	if peer == nil || botUsr == nil {
		if m.botUsername == "" {
			return errors.New("неизвестен username бота")
		}
		res, err := api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{
			Username: m.botUsername,
		})
		if err != nil {
			return err
		}
		var found *tg.User
		for _, u := range res.Users {
			tu, ok := u.(*tg.User)
			if !ok {
				continue
			}
			uname, _ := tu.GetUsername()
			if tu.ID == m.botID || strings.EqualFold(uname, m.botUsername) {
				found = tu
				break
			}
		}
		if found == nil {
			return fmt.Errorf("бот @%s не найден через MTProto", m.botUsername)
		}
		peer = found.AsInputPeer()
		botUsr = found.AsInput()

		m.peerMu.Lock()
		m.botPeer = peer
		m.botUser = botUsr
		m.peerMu.Unlock()
	}

	if !started {
		// Check if DM dialog already exists before issuing /start so we don't spam /start needlessly.
		hist, err := api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
			Peer:  peer,
			Limit: 1,
		})
		needStart := err != nil || len(extractMessages(hist)) == 0
		if needStart {
			_, startErr := api.MessagesStartBot(ctx, &tg.MessagesStartBotRequest{
				Bot:        botUsr,
				Peer:       peer,
				RandomID:   cryptoRandInt64(),
				StartParam: "reader",
			})
			if startErr != nil {
				log.Printf("userbot MessagesStartBot warning: %v", startErr)
			}
		}
		m.peerMu.Lock()
		m.botStarted = true
		m.peerMu.Unlock()
	}
	return nil
}

func (m *Manager) ensureSourcePeer(ctx context.Context, api *tg.Client, src config.ChannelRef) (resolvedChannel, error) {
	m.peerMu.Lock()
	rc, ok := m.channelPeers[src.ID]
	alreadyJoined := m.joinedOnce[src.ID]
	m.peerMu.Unlock()
	if ok {
		return rc, nil
	}

	targetMTProtoID, hasMTProtoID := ToMTProtoChannelID(src.ID)
	var ch *tg.Channel

	if src.Username != "" {
		res, err := api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{
			Username: strings.TrimPrefix(src.Username, "@"),
		})
		if err != nil {
			return resolvedChannel{}, err
		}
		for _, c := range res.Chats {
			tc, isCh := c.(*tg.Channel)
			if !isCh {
				continue
			}
			if !hasMTProtoID || tc.ID == targetMTProtoID {
				ch = tc
				break
			}
		}
	}

	if ch == nil && hasMTProtoID {
		dialogs, err := api.MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
			Limit:      100,
			OffsetPeer: &tg.InputPeerEmpty{},
		})
		if err == nil {
			if mod, ok := dialogs.AsModified(); ok {
				for _, c := range mod.GetChats() {
					if tc, isCh := c.(*tg.Channel); isCh && tc.ID == targetMTProtoID {
						ch = tc
						break
					}
				}
			}
		}
	}

	if ch == nil {
		return resolvedChannel{}, fmt.Errorf("канал %s не найден (подпишите юзербота на канал в Telegram)", src.DisplayName())
	}

	rc = resolvedChannel{
		mtprotoID: ch.ID,
		peer:      ch.AsInputPeer(),
		input:     ch.AsInput(),
		left:      ch.Left,
	}

	if rc.left && !alreadyJoined {
		m.peerMu.Lock()
		m.joinedOnce[src.ID] = true
		m.peerMu.Unlock()
		if _, err := api.ChannelsJoinChannel(ctx, rc.input); err != nil {
			log.Printf("userbot join channel %s warning (will poll history instead): %v", src.DisplayName(), err)
		} else {
			rc.left = false
		}
	}

	m.peerMu.Lock()
	m.channelPeers[src.ID] = rc
	m.peerMu.Unlock()
	return rc, nil
}

func (m *Manager) pollChannelHistory(ctx context.Context, api *tg.Client, src config.ChannelRef, rc resolvedChannel) error {
	lastSeen := m.store.LastSeenChannelMsg(src.ID)

	m.peerMu.Lock()
	initialized := m.initializedCh[src.ID]
	m.peerMu.Unlock()

	if lastSeen == 0 && !initialized {
		resp, err := api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
			Peer:  rc.peer,
			Limit: 1,
		})
		if err != nil {
			return err
		}
		msgs := extractMessages(resp)
		topID := 0
		for _, tm := range msgs {
			if tm.ID > topID {
				topID = tm.ID
			}
		}
		if topID > 0 {
			_ = m.store.SetLastSeenChannelMsg(src.ID, topID)
		}
		m.peerMu.Lock()
		m.initializedCh[src.ID] = true
		m.peerMu.Unlock()
		log.Printf("userbot initialized watermark for %s at msg_id=%d", src.DisplayName(), topID)
		return nil
	}

	m.peerMu.Lock()
	m.initializedCh[src.ID] = true
	m.peerMu.Unlock()

	resp, err := api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
		Peer:  rc.peer,
		MinID: lastSeen,
		Limit: 20,
	})
	if err != nil {
		return err
	}

	msgs := extractMessages(resp)
	sort.Slice(msgs, func(i, j int) bool {
		return msgs[i].ID < msgs[j].ID
	})
	for _, tm := range msgs {
		if tm.ID <= lastSeen {
			continue
		}
		m.acceptChannelMsg(src.ID, tm)
	}
	return nil
}

func (m *Manager) onNewChannelMessage(_ context.Context, _ tg.Entities, u *tg.UpdateNewChannelMessage) error {
	if u == nil {
		return nil
	}
	tm, ok := u.Message.(*tg.Message)
	if !ok || tm.ID <= 0 || tm.Offline || tm.FromScheduled {
		return nil
	}
	peerCh, ok := tm.PeerID.(*tg.PeerChannel)
	if !ok {
		return nil
	}

	botChatID, watching := m.lookupWatchedMTProto(peerCh.ChannelID)
	if !watching || botChatID == 0 {
		return nil
	}
	if tm.ID <= m.store.LastSeenChannelMsg(botChatID) {
		return nil
	}

	m.peerMu.Lock()
	m.initializedCh[botChatID] = true
	m.peerMu.Unlock()

	m.acceptChannelMsg(botChatID, tm)
	return nil
}

func (m *Manager) acceptChannelMsg(botChatID int64, tm *tg.Message) {
	if tm == nil || tm.ID <= 0 {
		return
	}

	m.msgMu.Lock()
	defer m.msgMu.Unlock()

	seenMap, ok := m.seenIDs[botChatID]
	if !ok {
		seenMap = make(map[int]struct{})
		m.seenIDs[botChatID] = seenMap
	}
	if _, exists := seenMap[tm.ID]; exists {
		return
	}
	if len(seenMap) >= 500 {
		seenMap = make(map[int]struct{})
		m.seenIDs[botChatID] = seenMap
	}
	seenMap[tm.ID] = struct{}{}

	gid, hasGroup := tm.GetGroupedID()
	if !hasGroup || gid == 0 {
		m.enqueueForwardLocked(forwardJob{
			botChatID:  botChatID,
			msgIDs:     []int{tm.ID},
			noforwards: tm.Noforwards,
		})
		return
	}

	key := fmt.Sprintf("%d:%d", botChatID, gid)
	buf, exists := m.albums[key]
	if !exists {
		buf = &albumPending{
			botChatID: botChatID,
			firstAt:   time.Now(),
		}
		m.albums[key] = buf
	}
	buf.msgIDs = append(buf.msgIDs, tm.ID)
	if tm.Noforwards {
		buf.noforwards = true
	}
	if buf.timer != nil {
		buf.timer.Stop()
	}
	delay := 1700 * time.Millisecond
	if time.Since(buf.firstAt) >= 4500*time.Millisecond {
		delay = 50 * time.Millisecond
	}
	buf.timer = time.AfterFunc(delay, func() {
		m.flushAlbum(key)
	})
}

func (m *Manager) flushAlbum(key string) {
	m.msgMu.Lock()
	defer m.msgMu.Unlock()

	buf, ok := m.albums[key]
	if !ok {
		return
	}
	delete(m.albums, key)
	if len(buf.msgIDs) == 0 {
		return
	}
	ids := sortUniquePositive(buf.msgIDs)
	m.enqueueForwardLocked(forwardJob{
		botChatID:  buf.botChatID,
		msgIDs:     ids,
		noforwards: buf.noforwards,
	})
}

func (m *Manager) enqueueForwardLocked(job forwardJob) {
	select {
	case m.forwardCh <- job:
	default:
		log.Printf("userbot forward queue full, dropping msg ids %v", job.msgIDs)
	}
}

func (m *Manager) forwardWorker(ctx context.Context, api *tg.Client) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-m.forwardCh:
			m.executeForward(ctx, api, job)
		}
	}
}

func (m *Manager) executeForward(ctx context.Context, api *tg.Client, job forwardJob) {
	if !m.isBotChannelWatched(job.botChatID) {
		return
	}

	lastSeen := m.store.LastSeenChannelMsg(job.botChatID)
	ids := filterIDsAfter(job.msgIDs, lastSeen)
	if len(ids) == 0 {
		return
	}
	maxID := ids[len(ids)-1]

	if job.noforwards {
		m.notifyForwardsRestricted(job.botChatID)
		_ = m.store.SetLastSeenChannelMsg(job.botChatID, maxID)
		return
	}

	m.peerMu.Lock()
	rc, okSrc := m.channelPeers[job.botChatID]
	botPeer := m.botPeer
	m.peerMu.Unlock()
	if !okSrc || botPeer == nil {
		return
	}

	upd, err := m.forwardWithRetry(ctx, api, rc.peer, botPeer, ids)
	if err != nil {
		if rpcErr, ok := tgerr.As(err); ok && (rpcErr.Type == "CHAT_FORWARDS_RESTRICTED" || rpcErr.Type == "CHAT_SEND_MEDIA_FORBIDDEN") {
			m.notifyForwardsRestricted(job.botChatID)
			_ = m.store.SetLastSeenChannelMsg(job.botChatID, maxID)
			return
		}
		m.setLastError("пересылка: " + err.Error())
		log.Printf("userbot forward ids %v error: %v", ids, err)
		return
	}

	for _, dmID := range extractForwardedDMIDs(upd) {
		m.recordForwardedDM(dmID, job.botChatID)
	}

	m.stateMu.Lock()
	m.lastForwardAt = time.Now()
	m.lastError = ""
	m.stateMu.Unlock()
	_ = m.store.SetLastSeenChannelMsg(job.botChatID, maxID)
}

func (m *Manager) recordForwardedDM(dmMsgID, sourceBotChatID int64) {
	if dmMsgID <= 0 || sourceBotChatID == 0 {
		return
	}
	m.forwardedMu.Lock()
	defer m.forwardedMu.Unlock()
	if _, exists := m.forwardedDM[dmMsgID]; !exists {
		m.forwardedOrd = append(m.forwardedOrd, dmMsgID)
	}
	m.forwardedDM[dmMsgID] = sourceBotChatID
	for len(m.forwardedOrd) > 600 {
		oldest := m.forwardedOrd[0]
		m.forwardedOrd = m.forwardedOrd[1:]
		delete(m.forwardedDM, oldest)
	}
}

func extractForwardedDMIDs(upd tg.UpdatesClass) []int64 {
	if upd == nil {
		return nil
	}
	var list []tg.UpdateClass
	switch u := upd.(type) {
	case *tg.Updates:
		list = u.Updates
	case *tg.UpdatesCombined:
		list = u.Updates
	default:
		return nil
	}
	var ids []int64
	seen := make(map[int64]struct{}, len(list))
	for _, ev := range list {
		var id int64
		switch item := ev.(type) {
		case *tg.UpdateMessageID:
			id = int64(item.ID)
		case *tg.UpdateNewMessage:
			if tm, ok := item.Message.(*tg.Message); ok {
				id = int64(tm.ID)
			}
		}
		if id > 0 {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func (m *Manager) forwardWithRetry(ctx context.Context, api *tg.Client, fromPeer, toPeer tg.InputPeerClass, ids []int) (tg.UpdatesClass, error) {
	for attempt := 0; attempt < 2; attempt++ {
		randIDs := make([]int64, len(ids))
		for i := range ids {
			randIDs[i] = cryptoRandInt64()
		}
		upd, err := api.MessagesForwardMessages(ctx, &tg.MessagesForwardMessagesRequest{
			FromPeer: fromPeer,
			ToPeer:   toPeer,
			ID:       ids,
			RandomID: randIDs,
			Silent:   true,
		})
		if err == nil {
			return upd, nil
		}
		if wait, fErr := tgerr.FloodWait(ctx, err); wait {
			if dur, ok := tgerr.AsFloodWait(err); ok && dur >= 60*time.Second {
				m.alertOnce("floodwait", 3*time.Hour, fmt.Sprintf("⏳ <b>Telegram ограничил скорость юзербота</b>\nПауза FloodWait: %v.\nЕсли каналов много, включите для части из них права админа бота (тогда юзербот не тратит лимит на них).", dur))
			}
			if fErr != nil {
				return nil, fErr
			}
			continue
		}
		if rpcErr, ok := tgerr.As(err); ok && (rpcErr.Type == "USER_IS_BLOCKED" || rpcErr.Type == "PEER_ID_INVALID") && attempt == 0 {
			m.peerMu.Lock()
			m.botStarted = false
			m.peerMu.Unlock()
			_ = m.ensureBotStarted(ctx, api)
			continue
		}
		return nil, err
	}
	return nil, errors.New("не удалось переслать сообщение боту")
}

func (m *Manager) notifyForwardsRestricted(channelID int64) {
	m.peerMu.Lock()
	already := m.restrictedChErr[channelID]
	m.restrictedChErr[channelID] = true
	m.peerMu.Unlock()
	if already {
		return
	}
	m.notifyAdmin("⚠️ В материнском канале включена защита контента (запрет пересылки/сохранения). Telegram запрещает юзерботу пересылать посты из такого канала.")
}

func (m *Manager) maybeAlertSourceError(src config.SourceChannel, err error) {
	rpcErr, ok := tgerr.As(err)
	if !ok {
		return
	}
	switch rpcErr.Type {
	case "CHANNEL_PRIVATE", "CHANNEL_INVALID", "USERNAME_NOT_OCCUPIED", "USERNAME_INVALID", "INVITE_HASH_EXPIRED", "CHAT_ADMIN_REQUIRED":
		m.alertOnce(
			fmt.Sprintf("src_err:%d", src.ID),
			6*time.Hour,
			fmt.Sprintf("⚠️ <b>Материнский канал недоступен для чтения</b>\nКанал: <b>%s</b>\nОшибка: <code>%s</code>\n\nЕсли канал сменил ссылку или стал закрытым (и юзербот не подписан), откройте карточку связки и нажмите <b>«🔄 Заменить источник»</b> — все ваши каналы-дубли сохранятся.", src.DisplayName(), rpcErr.Type),
		)
	}
}

func (m *Manager) cleanOldBotDMMessages(ctx context.Context, api *tg.Client, forceNow bool) {
	cfg := m.store.Snapshot()
	hours := cfg.Userbot.AutoCleanDMHours
	if forceNow && hours <= 0 {
		hours = 1
	}
	if hours <= 0 {
		return
	}
	if err := m.ensureBotStarted(ctx, api); err != nil {
		return
	}
	m.peerMu.Lock()
	botPeer := m.botPeer
	m.peerMu.Unlock()
	if botPeer == nil {
		return
	}

	cutoff := int(time.Now().Add(-time.Duration(hours) * time.Hour).Unix())
	totalDeleted := 0
	nextOffsetID := 0
	offsetDate := cutoff

	for batch := 0; batch < 3; batch++ {
		if ctx.Err() != nil {
			break
		}
		resp, err := api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
			Peer:       botPeer,
			OffsetID:   nextOffsetID,
			OffsetDate: offsetDate,
			Limit:      100,
		})
		if err != nil {
			break
		}
		msgs := extractMessages(resp)
		if len(msgs) == 0 {
			break
		}
		delIDs, minID := filterCleanableDMIDs(msgs, cutoff)
		if len(delIDs) > 0 {
			if _, delErr := api.MessagesDeleteMessages(ctx, &tg.MessagesDeleteMessagesRequest{
				Revoke: true,
				ID:     delIDs,
			}); delErr == nil {
				totalDeleted += len(delIDs)
			} else if wait, _ := tgerr.FloodWait(ctx, delErr); wait {
				break
			}
		}
		if len(msgs) < 100 || minID <= 0 {
			break
		}
		nextOffsetID = minID
		offsetDate = 0
		select {
		case <-ctx.Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
	}

	if totalDeleted > 0 {
		log.Printf("userbot cleaned %d old forwarded messages from bot DM (>%dh)", totalDeleted, hours)
	}
	if forceNow {
		m.notifyAdmin(fmt.Sprintf("🧹 <b>Очистка тех. чата юзербота с ботом</b>\nУдалено старых пересылок (старше %d ч): <b>%d</b>.", hours, totalDeleted))
	}
}

func filterCleanableDMIDs(msgs []*tg.Message, cutoffUnix int) (deleteIDs []int, minID int) {
	for _, tm := range msgs {
		if tm == nil || tm.ID <= 0 {
			continue
		}
		if minID == 0 || tm.ID < minID {
			minID = tm.ID
		}
		if tm.GetPinned() || tm.Date <= 0 || tm.Date > cutoffUnix {
			continue
		}
		if _, hasFwd := tm.GetFwdFrom(); !hasFwd {
			continue
		}
		deleteIDs = append(deleteIDs, tm.ID)
	}
	return deleteIDs, minID
}

func extractMessages(resp tg.MessagesMessagesClass) []*tg.Message {
	if resp == nil {
		return nil
	}
	mod, ok := resp.AsModified()
	if !ok {
		return nil
	}
	raw := mod.GetMessages()
	out := make([]*tg.Message, 0, len(raw))
	for _, mc := range raw {
		if tm, ok := mc.(*tg.Message); ok && tm.ID > 0 {
			out = append(out, tm)
		}
	}
	return out
}

func sortUniquePositive(ids []int) []int {
	if len(ids) == 0 {
		return nil
	}
	cp := append([]int(nil), ids...)
	sort.Ints(cp)
	out := cp[:0]
	prev := 0
	for _, id := range cp {
		if id > 0 && id != prev {
			out = append(out, id)
			prev = id
		}
	}
	return out
}

func filterIDsAfter(ids []int, minExclusive int) []int {
	sorted := sortUniquePositive(ids)
	out := sorted[:0]
	for _, id := range sorted {
		if id > minExclusive {
			out = append(out, id)
		}
	}
	return out
}

func cryptoRandInt64() int64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return time.Now().UnixNano()
	}
	v := int64(binary.LittleEndian.Uint64(b[:]) & ((1 << 63) - 1))
	if v == 0 {
		return 1
	}
	return v
}
