package reposter

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tg-reposter/internal/config"
	"tg-reposter/internal/filter"
	"tg-reposter/internal/telegram"
)

type mockBot struct {
	mu          sync.Mutex
	sentText    []telegram.SendMessageParams
	copied      []telegram.CopyMessageParams
	mediaGroups [][]telegram.InputMedia
	nextMsgID   int64
}

func (m *mockBot) nextID() int64 {
	m.nextMsgID++
	return m.nextMsgID
}

func (m *mockBot) SendMessage(_ context.Context, p telegram.SendMessageParams) (*telegram.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sentText = append(m.sentText, p)
	return &telegram.Message{MessageID: m.nextID()}, nil
}

func (m *mockBot) EditMessageText(_ context.Context, _ telegram.EditMessageTextParams) (*telegram.Message, error) {
	return &telegram.Message{}, nil
}

func (m *mockBot) EditMessageCaption(_ context.Context, _ telegram.EditMessageCaptionParams) (*telegram.Message, error) {
	return &telegram.Message{}, nil
}

func (m *mockBot) CopyMessage(_ context.Context, p telegram.CopyMessageParams) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.copied = append(m.copied, p)
	return m.nextID(), nil
}

func (m *mockBot) SendMediaGroup(_ context.Context, _ int64, media []telegram.InputMedia) ([]telegram.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mediaGroups = append(m.mediaGroups, media)
	out := make([]telegram.Message, len(media))
	for i := range media {
		out[i].MessageID = m.nextID()
	}
	return out, nil
}

func (m *mockBot) DownloadFileBytes(_ context.Context, _ string, _ int64) ([]byte, string, error) {
	return nil, "", nil
}

func TestReposter_NonAIFilterQuietDefaultAndManualOverride(t *testing.T) {
	store, err := config.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"), 777)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Update(func(c *config.Config) {
		c.DelayBetweenTargetsSec = 0
		c.MinTargetIntervalSec = 0
		c.SourceChannels = []config.SourceChannel{{
			ID: -1001, Title: "Src", Username: "src_ch", Enabled: true,
			Targets: []config.TargetChannel{
				{ID: -1002, Title: "Dup1", Username: "dup1", Enabled: true, StripSource: true, Footer: "👉 @dup1"},
			},
		}}
	})

	bot := &mockBot{}
	rep := New(bot, store, filter.NewClassifier(""))

	// 1. Ad post blocked silently when LogDisabled=true (default) -> zero DM spam!
	adGrp := buildPostGroup([]*telegram.Message{{
		MessageID: 10,
		Chat:      &telegram.Chat{ID: -1001, Title: "Src", Username: "src_ch"},
		Text:      "🔥 Барча мебелларга 30% чегирма! Буюртма: +998 90 123 45 67",
	}}, -1001, -1001, "src_ch")
	rep.processGroup(context.Background(), adGrp)
	if len(bot.sentText) != 0 {
		t.Fatalf("expected quiet block without DM notification when LogDisabled=true, got %+v", bot.sentText)
	}
	if rep.Stats().Blocked != 1 {
		t.Fatalf("expected 1 blocked post, got %+v", rep.Stats())
	}

	// 2. Legit news with trailing social footer bar & invite tail passes cleanly with source tail stripped!
	newsGrp := buildPostGroup([]*telegram.Message{{
		MessageID: 11,
		Chat:      &telegram.Chat{ID: -1001, Title: "Src", Username: "src_ch"},
		Text:      "Тошкентда бугун об-ҳаво илиқ бўлади.\n\nInstagram | YouTube | Web-sayt\nhttps://t.me/+Invite123",
	}}, -1001, -1001, "src_ch")
	rep.processGroup(context.Background(), newsGrp)
	if len(bot.sentText) != 1 || bot.sentText[0].ChatID != -1002 {
		t.Fatalf("expected 1 published post to -1002, got %+v", bot.sentText)
	}
	if strings.Contains(bot.sentText[0].Text, "Instagram") || strings.Contains(bot.sentText[0].Text, "Invite123") || !strings.HasSuffix(bot.sentText[0].Text, "👉 @dup1") {
		t.Fatalf("unexpected cleaned published text: %q", bot.sentText[0].Text)
	}

	// 3. Duplicate post from second source into same target is deduped.
	_ = store.Update(func(c *config.Config) {
		c.SourceChannels = append(c.SourceChannels, config.SourceChannel{
			ID: -1005, Title: "Src2", Username: "src2", Enabled: true,
			Targets: []config.TargetChannel{
				{ID: -1002, Title: "Dup1", Username: "dup1", Enabled: true, StripSource: true, Footer: "👉 @dup1"},
			},
		})
	})
	dupGrp := buildPostGroup([]*telegram.Message{{
		MessageID: 99,
		Chat:      &telegram.Chat{ID: -1005, Title: "Src2", Username: "src2"},
		Text:      "Тошкентда бугун об-ҳаво илиқ бўлади.",
	}}, -1005, -1005, "src2")
	rep.processGroup(context.Background(), dupGrp)
	if len(bot.sentText) != 1 || rep.Stats().Duplicates != 1 {
		t.Fatalf("expected dedupe skip, sent=%d stats=%+v", len(bot.sentText), rep.Stats())
	}

	// 4. ForcePublish works for blocked post key.
	if n, err := rep.ForcePublish(context.Background(), "-1001:10"); err != nil || n != 1 {
		t.Fatalf("ForcePublish failed: n=%d err=%v", n, err)
	}
	if len(bot.sentText) != 2 {
		t.Fatalf("expected force published post, got %d sent", len(bot.sentText))
	}
}

func TestReposter_MediaGroupSendAndCooldownCancel(t *testing.T) {
	store, err := config.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"), 777)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Update(func(c *config.Config) {
		c.MinTargetIntervalSec = 60
		c.SourceChannels = []config.SourceChannel{{
			ID: -1001, Title: "Src", Username: "src_ch", Enabled: true,
			Targets: []config.TargetChannel{
				{ID: -1002, Title: "Dup", Username: "dup", Enabled: true, StripSource: true, Footer: "@dup"},
			},
		}}
	})

	bot := &mockBot{}
	rep := New(bot, store, filter.NewClassifier(""))
	grp := buildPostGroup([]*telegram.Message{
		{MessageID: 1, Chat: &telegram.Chat{ID: -1001}, Photo: []telegram.PhotoSize{{FileID: "p1"}}, Caption: "Янгилик альбоми"},
		{MessageID: 2, Chat: &telegram.Chat{ID: -1001}, Photo: []telegram.PhotoSize{{FileID: "p2"}}},
	}, -1001, -1001, "src_ch")
	rep.processGroup(context.Background(), grp)
	if len(bot.mediaGroups) != 1 || len(bot.mediaGroups[0]) != 2 {
		t.Fatalf("expected 1 media group of 2 photos, got %+v", bot.mediaGroups)
	}

	cancelCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	grp2 := buildPostGroup([]*telegram.Message{
		{MessageID: 3, Chat: &telegram.Chat{ID: -1001}, Text: "Бошқа янгилик матни"},
	}, -1001, -1001, "src_ch")
	rep.processGroup(cancelCtx, grp2)
	if len(bot.sentText) != 0 {
		t.Fatalf("expected cancelled cooldown wait not to send, got %+v", bot.sentText)
	}
}

type stubRewriteClf struct {
	rewritten string
}

func (s stubRewriteClf) Classify(_ context.Context, _ config.FilterConfig, _ filter.PostInput) filter.Decision {
	return filter.Decision{
		IsAd:          false,
		Category:      "news",
		Stage:         "gemini",
		Model:         "gemini-3.5-flash-lite",
		RewrittenText: s.rewritten,
	}
}

func TestReposter_BasicAIRewriteTextAndMediaCaption(t *testing.T) {
	store, err := config.LoadOrCreate(filepath.Join(t.TempDir(), "config.json"), 777)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Update(func(c *config.Config) {
		c.DelayBetweenTargetsSec = 0
		c.MinTargetIntervalSec = 0
		c.Filter.RewriteEnabled = true
		c.SourceChannels = []config.SourceChannel{{
			ID: -1001, Title: "Src", Username: "src_ch", Enabled: true,
			Targets: []config.TargetChannel{
				{ID: -1002, Title: "Dup1", Username: "dup1", Enabled: true, StripSource: true, Footer: ""},
			},
		}}
	})

	bot := &mockBot{}
	rewritten := "В столице открыли новую станцию метро, и жители уже могут ею пользоваться."
	rep := New(bot, store, stubRewriteClf{rewritten: rewritten})

	// Media post with no footer must STILL override caption when aiRewritten=true!
	mediaGrp := buildPostGroup([]*telegram.Message{{
		MessageID: 55,
		Chat:      &telegram.Chat{ID: -1001, Username: "src_ch"},
		Photo:     []telegram.PhotoSize{{FileID: "ph1"}},
		Caption:   "В Ташкенте сегодня официально открыли новую станцию метрополитена для всех пассажиров.",
	}}, -1001, -1001, "src_ch")
	rep.processGroup(context.Background(), mediaGrp)

	if len(bot.copied) != 1 || !bot.copied[0].OverrideCaption || bot.copied[0].Caption != rewritten {
		t.Fatalf("expected rewritten media caption via CopyMessage, got %+v", bot.copied)
	}
}
