package reposter

import (
	"context"
	"fmt"
	"html"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tg-reposter/internal/config"
	"tg-reposter/internal/filter"
	"tg-reposter/internal/telegram"
)

// BotAPI abstracts Telegram Bot API operations needed by Reposter for testability.
type BotAPI interface {
	SendMessage(ctx context.Context, p telegram.SendMessageParams) (*telegram.Message, error)
	EditMessageText(ctx context.Context, p telegram.EditMessageTextParams) (*telegram.Message, error)
	EditMessageCaption(ctx context.Context, p telegram.EditMessageCaptionParams) (*telegram.Message, error)
	CopyMessage(ctx context.Context, p telegram.CopyMessageParams) (int64, error)
	SendMediaGroup(ctx context.Context, chatID int64, media []telegram.InputMedia) ([]telegram.Message, error)
	DownloadFileBytes(ctx context.Context, fileID string, maxBytes int64) ([]byte, string, error)
}

// Classifier abstracts the ad classification pipeline.
type Classifier interface {
	Classify(ctx context.Context, cfg config.FilterConfig, in filter.PostInput) filter.Decision
}

// Stats holds runtime counters shown in the bot UI.
type Stats struct {
	Published   int64
	Blocked     int64
	Duplicates  int64
	Errors      int64
}

type targetPostRef struct {
	TargetChatID int64
	MessageIDs   []int64
	IsText       bool
}

type albumBuffer struct {
	sourceChatID   int64
	copyFromChatID int64
	sourceUsername string
	msgs           []*telegram.Message
	timer          *time.Timer
	firstAt        time.Time
}

type postGroup struct {
	sourceChatID   int64
	copyFromChatID int64
	sourceUsername string
	msgs           []*telegram.Message
	rawText        string
	rawEntities    []telegram.MessageEntity
	captionMsgIdx  int
	aiRewritten    bool
}

// Reposter processes source channel posts, filters ads, and mirrors posts to target channels.
type Reposter struct {
	tg       BotAPI
	store    *config.Store
	clf      Classifier
	dmLookup func(dmMsgID int64) (int64, bool)

	albumMu sync.Mutex
	albums  map[string]*albumBuffer

	cacheMu      sync.Mutex
	published    map[string][]targetPostRef
	publishedOrd []string
	rejected     map[string]postGroup
	rejectedOrd  []string

	publishedCount   atomic.Int64
	blockedCount     atomic.Int64
	dedupeCount      atomic.Int64
	errorCount       atomic.Int64


	dedupe     *dedupeStore
	paceMu     sync.Mutex
	lastSentAt map[int64]time.Time
	nowFn      func() time.Time

	workCh chan postGroup
}

// New creates a Reposter with a background worker queue.
func New(tg BotAPI, store *config.Store, clf Classifier) *Reposter {
	return &Reposter{
		tg:           tg,
		store:        store,
		clf:          clf,
		albums:     make(map[string]*albumBuffer),
		published:  make(map[string][]targetPostRef),
		rejected:   make(map[string]postGroup),
		dedupe:     newDedupeStore(),
		lastSentAt: make(map[int64]time.Time),
		nowFn:      time.Now,
		workCh:     make(chan postGroup, 128),
	}
}

// SetDMChannelLookup wires a resolver that maps DM message IDs forwarded by the userbot back to their source channel ID.
func (r *Reposter) SetDMChannelLookup(fn func(dmMsgID int64) (int64, bool)) {
	r.dmLookup = fn
}

// StartWorker runs the sequential post-processing worker until ctx is cancelled.
func (r *Reposter) StartWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case grp := <-r.workCh:
			r.processGroup(ctx, grp)
		}
	}
}

// Stats returns current runtime counters.
func (r *Reposter) Stats() Stats {
	return Stats{
		Published:  r.publishedCount.Load(),
		Blocked:    r.blockedCount.Load(),
		Duplicates: r.dedupeCount.Load(),
		Errors:     r.errorCount.Load(),
	}
}

// HandleChannelPost ingests a new post from a channel where the bot is admin:
// source channels enter the repost pipeline; target channels with active 1xPanel settings boost direct posts.
func (r *Reposter) HandleChannelPost(msg *telegram.Message) {
	if msg == nil || msg.Chat == nil {
		return
	}
	cfg := r.store.Snapshot()
	if src, isSource := cfg.FindSource(msg.Chat.ID); isSource {
		if !cfg.Enabled || !src.Enabled || len(src.ActiveTargets()) == 0 {
			return
		}
		if cfg.Userbot.Mode == config.UserbotModeAlways && cfg.Userbot.UserID != 0 {
			// Avoid double-processing when userbot mode is forced to Always.
			return
		}
		username := msg.Chat.Username
		if username == "" {
			username = src.Username
		}
		r.ingestMessage(msg, src.ID, msg.Chat.ID, username)
		return
	}

}

// HandleUserbotMessage ingests a post forwarded to the bot DM by the configured MTProto userbot reader.
func (r *Reposter) HandleUserbotMessage(msg *telegram.Message) {
	if msg == nil || msg.Chat == nil || msg.From == nil || msg.Chat.Type != "private" {
		return
	}
	cfg := r.store.Snapshot()
	if !cfg.Enabled || cfg.Userbot.Mode == config.UserbotModeOff {
		return
	}
	if len(cfg.ActiveSources()) == 0 {
		return
	}
	if cfg.Userbot.UserID == 0 || msg.From.ID != cfg.Userbot.UserID {
		return
	}
	// Ignore /start handshake generated when initializing DM with the bot.
	if msg.ForwardOrigin == nil && msg.ForwardFromChat == nil && strings.HasPrefix(strings.TrimSpace(msg.Text), "/start") {
		return
	}

	if src, ok := r.resolveUserbotSource(cfg, msg); ok {
		if src.Enabled {
			r.ingestMessage(msg, src.ID, msg.Chat.ID, src.Username)
		}
		return
	}

	// Rare sub-millisecond race if getUpdates wins over MTProto forward ACK on a third-party forward.
	if r.dmLookup != nil && len(cfg.ActiveSources()) > 1 {
		go func() {
			for i := 0; i < 15; i++ {
				time.Sleep(40 * time.Millisecond)
				if id, ok := r.dmLookup(msg.MessageID); ok {
					latest := r.store.Snapshot()
					if src, found := latest.FindSource(id); found && latest.Enabled && src.Enabled {
						r.ingestMessage(msg, src.ID, msg.Chat.ID, src.Username)
					}
					return
				}
			}
		}()
	}
}

func (r *Reposter) resolveUserbotSource(cfg config.Config, msg *telegram.Message) (config.SourceChannel, bool) {
	if r.dmLookup != nil {
		if id, ok := r.dmLookup(msg.MessageID); ok {
			if src, found := cfg.FindSource(id); found {
				return src, true
			}
			// Known to be from a specific source that is no longer configured.
			return config.SourceChannel{}, false
		}
	}
	for _, cid := range forwardChatCandidates(msg) {
		if src, ok := cfg.FindSource(cid); ok {
			return src, true
		}
	}
	if active := cfg.ActiveSources(); len(active) == 1 && r.dmLookup == nil {
		return active[0], true
	}
	return config.SourceChannel{}, false
}

func forwardChatCandidates(m *telegram.Message) []int64 {
	var ids []int64
	if m.ForwardOrigin != nil {
		if m.ForwardOrigin.Chat != nil {
			ids = append(ids, m.ForwardOrigin.Chat.ID)
		}
		if m.ForwardOrigin.SenderChat != nil {
			ids = append(ids, m.ForwardOrigin.SenderChat.ID)
		}
	}
	if m.ForwardFromChat != nil {
		ids = append(ids, m.ForwardFromChat.ID)
	}
	return ids
}

func (r *Reposter) ingestMessage(msg *telegram.Message, sourceChatID, copyFromChatID int64, sourceUsername string) {
	if msg.MediaGroupID == "" {
		r.enqueue([]*telegram.Message{msg}, sourceChatID, copyFromChatID, sourceUsername)
		return
	}

	key := fmt.Sprintf("%d:%d:%s", sourceChatID, copyFromChatID, msg.MediaGroupID)
	r.albumMu.Lock()
	defer r.albumMu.Unlock()

	buf, ok := r.albums[key]
	if !ok {
		buf = &albumBuffer{
			sourceChatID:   sourceChatID,
			copyFromChatID: copyFromChatID,
			sourceUsername: sourceUsername,
			firstAt:        time.Now(),
		}
		r.albums[key] = buf
	}
	buf.msgs = append(buf.msgs, msg)
	if buf.timer != nil {
		buf.timer.Stop()
	}

	delay := 1600 * time.Millisecond
	if elapsed := time.Since(buf.firstAt); elapsed >= 4500*time.Millisecond {
		delay = 50 * time.Millisecond
	}
	buf.timer = time.AfterFunc(delay, func() {
		r.flushAlbum(key)
	})
}

func (r *Reposter) flushAlbum(key string) {
	r.albumMu.Lock()
	buf, ok := r.albums[key]
	if !ok {
		r.albumMu.Unlock()
		return
	}
	delete(r.albums, key)
	r.albumMu.Unlock()

	sort.Slice(buf.msgs, func(i, j int) bool {
		return buf.msgs[i].MessageID < buf.msgs[j].MessageID
	})
	r.enqueue(buf.msgs, buf.sourceChatID, buf.copyFromChatID, buf.sourceUsername)
}

func (r *Reposter) enqueue(msgs []*telegram.Message, sourceChatID, copyFromChatID int64, sourceUsername string) {
	if len(msgs) == 0 {
		return
	}
	grp := buildPostGroup(msgs, sourceChatID, copyFromChatID, sourceUsername)
	select {
	case r.workCh <- grp:
	default:
		log.Printf("reposter queue full, dropping source message %d", msgs[0].MessageID)
	}
}

func buildPostGroup(msgs []*telegram.Message, sourceChatID, copyFromChatID int64, sourceUsername string) postGroup {
	if sourceChatID == 0 {
		sourceChatID = msgs[0].Chat.ID
	}
	if copyFromChatID == 0 {
		copyFromChatID = msgs[0].Chat.ID
	}
	if sourceUsername == "" && msgs[0].Chat.Username != "" {
		sourceUsername = msgs[0].Chat.Username
	}
	grp := postGroup{
		sourceChatID:   sourceChatID,
		copyFromChatID: copyFromChatID,
		sourceUsername: sourceUsername,
		msgs:           msgs,
	}
	for i, m := range msgs {
		if m.Text != "" {
			grp.rawText = m.Text
			grp.rawEntities = m.Entities
			grp.captionMsgIdx = i
			break
		}
		if m.Caption != "" {
			grp.rawText = m.Caption
			grp.rawEntities = m.CaptionEntities
			grp.captionMsgIdx = i
			break
		}
	}
	return grp
}

func (r *Reposter) processGroup(ctx context.Context, grp postGroup) {
	cfg := r.store.Snapshot()
	if !cfg.Enabled {
		return
	}
	src, ok := cfg.FindSource(grp.sourceChatID)
	if !ok || !src.Enabled {
		return
	}

	in, fp := r.buildFilterInput(ctx, cfg, src, grp)
	dec := r.clf.Classify(ctx, cfg.Filter, in)

	if dec.IsAd {
		r.blockedCount.Add(1)
		key := fmt.Sprintf("%d:%d", grp.sourceChatID, grp.msgs[0].MessageID)
		r.storeRejected(key, grp)
		r.notifyRejected(ctx, cfg, key, grp, dec)
		log.Printf("blocked post %s stage=%s model=%s score=%d cat=%s reason=%s", key, dec.Stage, dec.Model, dec.Score, dec.Category, dec.Reason)
		return
	}

	if cfg.Filter.RewriteEnabled && dec.RewrittenText != "" && isValidRewrite(in.Text, dec.RewrittenText, in.IsMediaCaption) {
		grp.rawText = strings.TrimSpace(dec.RewrittenText)
		grp.rawEntities = nil
		grp.aiRewritten = true
		log.Printf("ai rewrite applied for %d:%d via %s", grp.sourceChatID, grp.msgs[0].MessageID, dec.Model)
	}

	r.fanOut(ctx, cfg, grp, fp, fanOutOpts{applyDedupe: true, applyCooldown: true})
}

func (r *Reposter) buildFilterInput(ctx context.Context, cfg config.Config, src config.SourceChannel, grp postGroup) (filter.PostInput, postFingerprint) {
	cleanText, cleanEntities := telegram.CleanSourcePost(grp.rawText, grp.rawEntities, grp.sourceUsername)
	fp := buildFingerprint(cleanText, grp)

	hasMedia := hasAnyMedia(grp)
	if !hasMedia && strings.TrimSpace(cleanText) == "" && strings.TrimSpace(grp.rawText) != "" {
		// Preserve pure text-only link posts so standalone channel-promo text is still classified.
		cleanText = grp.rawText
		cleanEntities = grp.rawEntities
	}

	in := filter.PostInput{
		Text:           cleanText,
		Entities:       cleanEntities,
		SourceUsername: grp.sourceUsername,
		WantRewrite:    cfg.Filter.RewriteEnabled && len([]rune(strings.TrimSpace(cleanText))) >= 20,
		IsMediaCaption: hasMedia,
	}

	for _, m := range grp.msgs {
		if m.ReplyMarkup != nil {
			for _, row := range m.ReplyMarkup.InlineKeyboard {
				for _, btn := range row {
					if btn.URL != "" {
						in.HasURLButtons = true
					}
				}
			}
		}
		if in.ForwardInfo == "" {
			in.ForwardInfo = extractForwardInfo(m, grp.sourceChatID)
		}
		if cfg.Filter.AIEnabled && len(in.ImageBytes) == 0 {
			if fid := pickInspectableImageID(m); fid != "" {
				if img, mime, err := r.tg.DownloadFileBytes(ctx, fid, 1<<20); err == nil && len(img) > 0 {
					in.ImageBytes = img
					in.ImageMIME = mime
				}
			}
		}
	}
	return in, fp
}

func hasProtectedTextLinks(entities []telegram.MessageEntity) bool {
	for _, e := range entities {
		if e.Type == "text_link" && e.URL != "" {
			return true
		}
	}
	return false
}

func isValidRewrite(orig, rewritten string, isMedia bool) bool {
	rw := strings.TrimSpace(rewritten)
	if rw == "" {
		return false
	}
	rwRunes := len([]rune(rw))
	origRunes := len([]rune(strings.TrimSpace(orig)))
	if rwRunes < 12 || (origRunes >= 40 && rwRunes < origRunes/3) {
		return false
	}
	if isMedia && rwRunes > 950 {
		return false
	}
	return true
}

func hasAnyMedia(grp postGroup) bool {
	for _, m := range grp.msgs {
		if hasCaptionMedia(m) || m.VideoNote != nil || m.Sticker != nil {
			return true
		}
	}
	return false
}

func extractForwardInfo(m *telegram.Message, ownSourceID int64) string {
	if m.ForwardOrigin != nil {
		if m.ForwardOrigin.Chat != nil {
			if ownSourceID != 0 && m.ForwardOrigin.Chat.ID == ownSourceID {
				return ""
			}
			return formatChatOrigin(m.ForwardOrigin.Chat)
		}
		if m.ForwardOrigin.SenderChat != nil {
			if ownSourceID != 0 && m.ForwardOrigin.SenderChat.ID == ownSourceID {
				return ""
			}
			return formatChatOrigin(m.ForwardOrigin.SenderChat)
		}
		if m.ForwardOrigin.SenderUser != nil {
			return "user " + m.ForwardOrigin.SenderUser.FirstName
		}
		if m.ForwardOrigin.SenderName != "" {
			return m.ForwardOrigin.SenderName
		}
	}
	if m.ForwardFromChat != nil {
		if ownSourceID != 0 && m.ForwardFromChat.ID == ownSourceID {
			return ""
		}
		return formatChatOrigin(m.ForwardFromChat)
	}
	return ""
}

func formatChatOrigin(ch *telegram.Chat) string {
	if ch.Username != "" {
		return ch.Title + " (@" + ch.Username + ")"
	}
	return ch.Title
}

func pickInspectableImageID(m *telegram.Message) string {
	if len(m.Photo) > 0 {
		// Pick medium size (~320-800px) to keep memory & bandwidth tiny.
		idx := len(m.Photo) / 2
		if idx < 0 {
			idx = 0
		}
		return m.Photo[idx].FileID
	}
	if m.Video != nil && m.Video.Thumbnail != nil {
		return m.Video.Thumbnail.FileID
	}
	if m.Animation != nil && m.Animation.Thumbnail != nil {
		return m.Animation.Thumbnail.FileID
	}
	return ""
}

type fanOutOpts struct {
	applyDedupe   bool
	applyCooldown bool
}

// ForcePublish publishes a previously rejected post by key upon admin approval.
func (r *Reposter) ForcePublish(ctx context.Context, key string) (int, error) {
	r.cacheMu.Lock()
	grp, ok := r.rejected[key]
	if ok {
		delete(r.rejected, key)
	}
	r.cacheMu.Unlock()
	if !ok {
		return 0, fmt.Errorf("пост не найден в кэше (возможно, устарел или уже опубликован)")
	}
	cfg := r.store.Snapshot()
	cleanText, _ := telegram.CleanSourcePost(grp.rawText, grp.rawEntities, grp.sourceUsername)
	sent := r.fanOut(ctx, cfg, grp, buildFingerprint(cleanText, grp), fanOutOpts{applyDedupe: false, applyCooldown: false})
	return sent, nil
}

func (r *Reposter) fanOut(ctx context.Context, cfg config.Config, grp postGroup, fp postFingerprint, opts fanOutOpts) int {
	src, ok := cfg.FindSource(grp.sourceChatID)
	if !ok || !src.Enabled {
		return 0
	}
	srcUser := grp.sourceUsername
	if srcUser == "" {
		srcUser = src.Username
	}

	var refs []targetPostRef
	sentTargets := 0
	dedupedTargets := 0
	dedupeTTL := time.Duration(cfg.DedupeHours) * time.Hour

	for _, t := range src.Targets {
		if !t.Enabled {
			continue
		}
		if opts.applyDedupe && dedupeTTL > 0 && r.dedupe.isDuplicate(t.ID, fp, dedupeTTL, r.nowFn()) {
			dedupedTargets++
			log.Printf("dedupe skipped duplicate post from %d (%s) for target %d (%s)", src.ID, src.Title, t.ID, t.Title)
			continue
		}

		waitDur := time.Duration(0)
		if sentTargets > 0 && cfg.DelayBetweenTargetsSec > 0 {
			waitDur = time.Duration(cfg.DelayBetweenTargetsSec) * time.Second
		}
		if opts.applyCooldown && cfg.MinTargetIntervalSec > 0 {
			if rem := r.remainingCooldown(t.ID, time.Duration(cfg.MinTargetIntervalSec)*time.Second); rem > waitDur {
				waitDur = rem
			}
		}
		if waitDur > 0 {
			timer := time.NewTimer(waitDur)
			select {
			case <-ctx.Done():
				timer.Stop()
				return sentTargets
			case <-timer.C:
			}
		}

		msgIDs, isText, err := r.sendToTarget(ctx, t, grp, srcUser)
		if err != nil {
			r.errorCount.Add(1)
			log.Printf("send to target %d (%s) from source %d failed: %v", t.ID, t.Title, src.ID, err)
			r.recordTargetError(ctx, cfg, src, t, err)
			continue
		}
		sentAt := r.nowFn()
		r.recordTargetSent(t.ID, sentAt)
		r.dedupe.record(t.ID, fp, sentAt)
		sentTargets++
		if t.LastError != "" {
			r.clearTargetError(src.ID, t.ID)
		}
		refs = append(refs, targetPostRef{
			TargetChatID: t.ID,
			MessageIDs:   msgIDs,
			IsText:       isText,
		})
	}

	if dedupedTargets > 0 && sentTargets == 0 {
		r.dedupeCount.Add(1)
	}
	if sentTargets > 0 {
		r.publishedCount.Add(1)
		if len(refs) > 0 {
			for _, m := range grp.msgs {
				r.storePublished(fmt.Sprintf("%d:%d", grp.sourceChatID, m.MessageID), refs)
			}
		}
	}
	return sentTargets
}

func (r *Reposter) remainingCooldown(targetID int64, interval time.Duration) time.Duration {
	r.paceMu.Lock()
	defer r.paceMu.Unlock()
	prev, ok := r.lastSentAt[targetID]
	if !ok || prev.IsZero() {
		return 0
	}
	rem := interval - r.nowFn().Sub(prev)
	if rem < 0 {
		return 0
	}
	return rem
}

func (r *Reposter) recordTargetSent(targetID int64, at time.Time) {
	r.paceMu.Lock()
	defer r.paceMu.Unlock()
	r.lastSentAt[targetID] = at
}

func (r *Reposter) sendToTarget(ctx context.Context, t config.TargetChannel, grp postGroup, srcUser string) ([]int64, bool, error) {
	rewritten, rewrittenEnt := telegram.RewriteTextAndEntities(grp.rawText, grp.rawEntities, srcUser, t.StripSource, t.Footer)

	if len(grp.msgs) == 1 {
		m := grp.msgs[0]
		if isPureTextMessage(m) {
			sent, err := r.tg.SendMessage(ctx, telegram.SendMessageParams{
				ChatID:   t.ID,
				Text:     rewritten,
				Entities: rewrittenEnt,
			})
			if err != nil {
				return nil, true, err
			}
			return []int64{sent.MessageID}, true, nil
		}

		overrideCaption := hasCaptionMedia(m) && (grp.aiRewritten || rewritten != grp.rawText || t.Footer != "")
		if overrideCaption && len([]rune(rewritten)) > 1024 {
			// Telegram caption limit is 1024 characters; fall back cleanly if over limit.
			overrideCaption = false
		}
		msgID, err := r.tg.CopyMessage(ctx, telegram.CopyMessageParams{
			ChatID:          t.ID,
			FromChatID:      grp.copyFromChatID,
			MessageID:       m.MessageID,
			OverrideCaption: overrideCaption,
			Caption:         rewritten,
			CaptionEntities: rewrittenEnt,
		})
		if err != nil {
			return nil, false, err
		}
		return []int64{msgID}, false, nil
	}

	media := make([]telegram.InputMedia, 0, len(grp.msgs))
	for i, m := range grp.msgs {
		typ, fileID := extractInputMedia(m)
		if typ == "" || fileID == "" {
			continue
		}
		item := telegram.InputMedia{
			Type:  typ,
			Media: fileID,
		}
		if i == 0 && rewritten != "" {
			item.Caption = rewritten
			item.CaptionEntities = rewrittenEnt
		}
		media = append(media, item)
	}
	if len(media) == 0 {
		return nil, false, fmt.Errorf("album contains no supported media")
	}
	if len(media) == 1 {
		// Edge case: only 1 supported item in group, copy directly.
		msgID, err := r.tg.CopyMessage(ctx, telegram.CopyMessageParams{
			ChatID:          t.ID,
			FromChatID:      grp.copyFromChatID,
			MessageID:       grp.msgs[0].MessageID,
			OverrideCaption: grp.aiRewritten || rewritten != grp.rawText || t.Footer != "",
			Caption:         rewritten,
			CaptionEntities: rewrittenEnt,
		})
		if err != nil {
			return nil, false, err
		}
		return []int64{msgID}, false, nil
	}

	sentMsgs, err := r.tg.SendMediaGroup(ctx, t.ID, media)
	if err != nil {
		return nil, false, err
	}
	ids := make([]int64, 0, len(sentMsgs))
	for _, sm := range sentMsgs {
		ids = append(ids, sm.MessageID)
	}
	return ids, false, nil
}

// HandleEditedChannelPost updates mirrored target messages if edit sync is enabled.
func (r *Reposter) HandleEditedChannelPost(ctx context.Context, msg *telegram.Message) {
	if msg == nil || msg.Chat == nil {
		return
	}
	cfg := r.store.Snapshot()
	if !cfg.Enabled || !cfg.SyncEdits {
		return
	}
	src, ok := cfg.FindSource(msg.Chat.ID)
	if !ok || !src.Enabled || len(src.ActiveTargets()) == 0 {
		return
	}

	key := fmt.Sprintf("%d:%d", msg.Chat.ID, msg.MessageID)
	r.cacheMu.Lock()
	refs := append([]targetPostRef(nil), r.published[key]...)
	r.cacheMu.Unlock()
	if len(refs) == 0 {
		return
	}

	rawText := msg.Text
	rawEnt := msg.Entities
	if rawText == "" {
		rawText = msg.Caption
		rawEnt = msg.CaptionEntities
	}
	srcUser := msg.Chat.Username
	if srcUser == "" {
		srcUser = src.Username
	}

	targetMap := make(map[int64]config.TargetChannel, len(src.Targets))
	for _, t := range src.Targets {
		targetMap[t.ID] = t
	}

	for _, ref := range refs {
		t, ok := targetMap[ref.TargetChatID]
		if !ok || !t.Enabled || len(ref.MessageIDs) == 0 {
			continue
		}
		rewritten, rewrittenEnt := telegram.RewriteTextAndEntities(rawText, rawEnt, srcUser, t.StripSource, t.Footer)
		if ref.IsText {
			_, _ = r.tg.EditMessageText(ctx, telegram.EditMessageTextParams{
				ChatID:    t.ID,
				MessageID: ref.MessageIDs[0],
				Text:      rewritten,
				Entities:  rewrittenEnt,
			})
		} else if rewritten != "" {
			_, _ = r.tg.EditMessageCaption(ctx, telegram.EditMessageCaptionParams{
				ChatID:          t.ID,
				MessageID:       ref.MessageIDs[0],
				Caption:         rewritten,
				CaptionEntities: rewrittenEnt,
			})
		}
	}
}

func (r *Reposter) recordTargetError(ctx context.Context, cfg config.Config, src config.SourceChannel, t config.TargetChannel, err error) {
	errMsg := err.Error()
	_ = r.store.Update(func(c *config.Config) {
		for si := range c.SourceChannels {
			if c.SourceChannels[si].ID != src.ID {
				continue
			}
			for ti := range c.SourceChannels[si].Targets {
				if c.SourceChannels[si].Targets[ti].ID == t.ID {
					c.SourceChannels[si].Targets[ti].LastError = errMsg
				}
			}
		}
	})

	if apiErr, ok := err.(*telegram.APIError); ok && apiErr.IsPermanentChatError() {
		dest := r.logDestination(cfg)
		if dest != 0 {
			msg := fmt.Sprintf(
				"⚠️ <b>Нет доступа к каналу-дублю</b>\nМатеринский: %s\nДубль: %s\nОшибка: <code>%s</code>\n\nДобавьте бота обратно в админы или отвяжите дубль через /start → 📡 Мои материнские каналы.",
				html.EscapeString(src.DisplayName()),
				html.EscapeString(t.Ref().DisplayName()),
				html.EscapeString(apiErr.Description),
			)
			_, _ = r.tg.SendMessage(ctx, telegram.SendMessageParams{
				ChatID:    dest,
				Text:      msg,
				ParseMode: "HTML",
			})
		}
	}
}

func (r *Reposter) clearTargetError(sourceID, targetID int64) {
	_ = r.store.Update(func(c *config.Config) {
		for si := range c.SourceChannels {
			if c.SourceChannels[si].ID != sourceID {
				continue
			}
			for ti := range c.SourceChannels[si].Targets {
				if c.SourceChannels[si].Targets[ti].ID == targetID {
					c.SourceChannels[si].Targets[ti].LastError = ""
				}
			}
		}
	})
}

func (r *Reposter) notifyRejected(ctx context.Context, cfg config.Config, key string, grp postGroup, dec filter.Decision) {
	if cfg.LogDisabled {
		return
	}
	dest := r.logDestination(cfg)
	if dest == 0 {
		return
	}

	preview := strings.TrimSpace(grp.rawText)
	if preview == "" {
		preview = "<пост без текста (медиа)>"
	}
	if runes := []rune(preview); len(runes) > 300 {
		preview = string(runes[:300]) + "…"
	}

	header := "🚫 <b>Отфильтрована реклама</b>"
	approveBtn := "✅ Это не реклама — опубликовать"
	modelLabel := dec.Stage
	if dec.Model != "" {
		modelLabel = dec.Model
	}

	srcLabel := fmt.Sprintf("ID %d", grp.sourceChatID)
	if src, ok := cfg.FindSource(grp.sourceChatID); ok {
		srcLabel = src.DisplayName()
	}

	text := fmt.Sprintf(
		"%s\n<b>Источник:</b> %s\n<b>Фильтр:</b> <code>%s</code> (%s)\n<b>Причина:</b> %s\n\n<blockquote>%s</blockquote>",
		header,
		html.EscapeString(srcLabel),
		html.EscapeString(modelLabel),
		html.EscapeString(dec.Category),
		html.EscapeString(dec.Reason),
		html.EscapeString(preview),
	)

	_, _ = r.tg.SendMessage(ctx, telegram.SendMessageParams{
		ChatID:    dest,
		Text:      text,
		ParseMode: "HTML",
		LinkPreviewOptions: &telegram.LinkPreviewOptions{
			IsDisabled: true,
		},
		ReplyMarkup: &telegram.InlineKeyboardMarkup{
			InlineKeyboard: [][]telegram.InlineKeyboardButton{
				{
					{Text: approveBtn, CallbackData: "pub:" + key},
					{Text: "🗑 Скрыть", CallbackData: "dismiss"},
				},
			},
		},
	})
}

func (r *Reposter) logDestination(cfg config.Config) int64 {
	if cfg.LogChatID != 0 {
		return cfg.LogChatID
	}
	return r.store.PrimaryAdmin()
}

func (r *Reposter) storePublished(key string, refs []targetPostRef) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if _, exists := r.published[key]; !exists {
		r.publishedOrd = append(r.publishedOrd, key)
	}
	r.published[key] = refs
	for len(r.publishedOrd) > 500 {
		oldest := r.publishedOrd[0]
		r.publishedOrd = r.publishedOrd[1:]
		delete(r.published, oldest)
	}
}

func (r *Reposter) storeRejected(key string, grp postGroup) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if _, exists := r.rejected[key]; !exists {
		r.rejectedOrd = append(r.rejectedOrd, key)
	}
	r.rejected[key] = grp
	for len(r.rejectedOrd) > 100 {
		oldest := r.rejectedOrd[0]
		r.rejectedOrd = r.rejectedOrd[1:]
		delete(r.rejected, oldest)
	}
}

func isPureTextMessage(m *telegram.Message) bool {
	return m.Text != "" && len(m.Photo) == 0 && m.Video == nil && m.Animation == nil &&
		m.Document == nil && m.Audio == nil && m.Voice == nil && m.VideoNote == nil && m.Sticker == nil
}

func hasCaptionMedia(m *telegram.Message) bool {
	return len(m.Photo) > 0 || m.Video != nil || m.Animation != nil || m.Document != nil || m.Audio != nil || m.Voice != nil
}

func extractInputMedia(m *telegram.Message) (string, string) {
	if len(m.Photo) > 0 {
		return "photo", m.Photo[len(m.Photo)-1].FileID
	}
	if m.Video != nil {
		return "video", m.Video.FileID
	}
	if m.Document != nil {
		return "document", m.Document.FileID
	}
	if m.Audio != nil {
		return "audio", m.Audio.FileID
	}
	return "", ""
}
