package telegram

import (
	"testing"
	"unicode/utf16"
)

func TestRewriteTextAndEntities_EmojiOffsetsAndStripSource(t *testing.T) {
	// 🔥 is 2 UTF-16 code units. "🔥 Yangilik" -> "Yangilik" starts at UTF-16 offset 3, length 8.
	text := "🔥 Yangilik\n\n👉 @Gulistonliklarl"
	entities := []MessageEntity{
		{Type: "bold", Offset: 3, Length: 8},
		{Type: "mention", Offset: 15, Length: 16},
	}

	gotText, gotEnt := RewriteTextAndEntities(text, entities, "Gulistonliklarl", true, "👉 @ANDIJONBUGUN24UZ")
	wantText := "🔥 Yangilik\n\n👉 @ANDIJONBUGUN24UZ"
	if gotText != wantText {
		t.Fatalf("got text %q, want %q", gotText, wantText)
	}
	if len(gotEnt) != 1 {
		t.Fatalf("got %d entities, want 1: %+v", len(gotEnt), gotEnt)
	}
	if gotEnt[0].Type != "bold" || gotEnt[0].Offset != 3 || gotEnt[0].Length != 8 {
		t.Fatalf("unexpected entity: %+v", gotEnt[0])
	}
}

func TestRewriteTextAndEntities_MiddleStripShiftsFollowingEntities(t *testing.T) {
	text := "Salom @Gulistonliklarl do'stlar!"
	u16Before := utf16.Encode([]rune("Salom @Gulistonliklarl "))
	u16Word := utf16.Encode([]rune("do'stlar"))
	entities := []MessageEntity{
		{Type: "italic", Offset: len(u16Before), Length: len(u16Word)},
	}

	gotText, gotEnt := RewriteTextAndEntities(text, entities, "Gulistonliklarl", true, "")
	if gotText != "Salom do'stlar!" {
		t.Fatalf("got text %q", gotText)
	}
	if len(gotEnt) != 1 {
		t.Fatalf("expected 1 entity, got %d", len(gotEnt))
	}
	wantOff := len(utf16.Encode([]rune("Salom ")))
	if gotEnt[0].Offset != wantOff || gotEnt[0].Length != len(u16Word) {
		t.Fatalf("entity offset=%d len=%d, want offset=%d len=%d", gotEnt[0].Offset, gotEnt[0].Length, wantOff, len(u16Word))
	}
}

func TestCleanSourcePost_InviteTailAndCTAHeader(t *testing.T) {
	// 🔥 is 2 UTF-16 code units; 🇺🇿 is 4 UTF-16 code units.
	text := "🔥 Тошкентда бугун кучли ёмғир ёғди.\n\n🇺🇿ТОШКЕНТДА БИТТА БЎЛГАН 1 МИЛЛИОНЛИК КАНАЛ👇🏼\nhttps://t.me/+6Kq_uxh2KYUzMjhi"
	boldLen := len(utf16.Encode([]rune("Тошкентда")))
	linkStart := len(utf16.Encode([]rune("🔥 Тошкентда бугун кучли ёмғир ёғди.\n\n🇺🇿ТОШКЕНТДА БИТТА БЎЛГАН 1 МИЛЛИОНЛИК КАНАЛ👇🏼\n")))
	entities := []MessageEntity{
		{Type: "bold", Offset: 3, Length: boldLen},
		{Type: "url", Offset: linkStart, Length: len("https://t.me/+6Kq_uxh2KYUzMjhi")},
	}

	cleaned, cleanEnt := CleanSourcePost(text, entities, "toshkentliklar24")
	if cleaned != "🔥 Тошкентда бугун кучли ёмғир ёғди." {
		t.Fatalf("expected clean news text without invite tail, got %q", cleaned)
	}
	if len(cleanEnt) != 1 || cleanEnt[0].Type != "bold" || cleanEnt[0].Offset != 3 || cleanEnt[0].Length != boldLen {
		t.Fatalf("expected only leading bold entity preserved, got %+v", cleanEnt)
	}

	withFooter, _ := RewriteTextAndEntities(text, entities, "toshkentliklar24", true, "@toshkentliklar365uz")
	if withFooter != "🔥 Тошкентда бугун кучли ёмғир ёғди.\n\n@toshkentliklar365uz" {
		t.Fatalf("unexpected rewritten text with footer: %q", withFooter)
	}
}

func TestCleanSourcePost_TextLinkInviteAndInlineAndAdPreservation(t *testing.T) {
	// 1. Hidden text_link invite footer.
	text1 := "Расмий хабар.\n\n👉 КАНАЛГА ОБУНА БЎЛИНГ"
	linkOff := len(utf16.Encode([]rune("Расмий хабар.\n\n👉 ")))
	linkLen := len(utf16.Encode([]rune("КАНАЛГА ОБУНА БЎЛИНГ")))
	got1, ent1 := CleanSourcePost(text1, []MessageEntity{
		{Type: "text_link", Offset: linkOff, Length: linkLen, URL: "https://t.me/+6Kq_uxh2KYUzMjhi"},
	}, "")
	if got1 != "Расмий хабар." || len(ent1) != 0 {
		t.Fatalf("expected hidden text_link invite footer removed, got text=%q ents=%+v", got1, ent1)
	}

	// 2. Same-line prose + pointer + invite link keeps the prose.
	got2, _ := CleanSourcePost("Тошкентда об-ҳаво ўзгарувчан бўлади. 👉 https://t.me/+6Kq_uxh2KYUzMjhi", nil, "")
	if got2 != "Тошкентда об-ҳаво ўзгарувчан бўлади." {
		t.Fatalf("expected prose preserved and link+arrow stripped, got %q", got2)
	}

	// 3. Ad / clickbait lines above an invite link must NOT be erased so the ad filter still catches them.
	adText := "😱 Тўлиқ видео ёпиқ каналимизда👇\nhttps://t.me/+Clickbait"
	gotAd, _ := CleanSourcePost(adText, nil, "")
	if gotAd != "😱 Тўлиқ видео ёпиқ каналимизда👇" {
		t.Fatalf("expected clickbait line preserved for classifier, got %q", gotAd)
	}

	// 4. Footer-only video caption becomes empty cleanly.
	capOnly, _ := CleanSourcePost("🇺🇿ТОШКЕНТДА БИТТА БЎЛГАН 1 МИЛЛИОНЛИК КАНАЛ👇🏼\nhttps://t.me/+6Kq_uxh2KYUzMjhi", nil, "")
	if capOnly != "" {
		t.Fatalf("expected footer-only caption to become empty, got %q", capOnly)
	}

	// 5. Normal news sentence ending with period before @source must NOT be stripped.
	newsWithPeriod, _ := CleanSourcePost("Бугун шаҳар марказида расмий хабар тасдиқланди.\n\n👉 @toshkentliklar24", nil, "toshkentliklar24")
	if newsWithPeriod != "Бугун шаҳар марказида расмий хабар тасдиқланди." {
		t.Fatalf("unexpected over-strip on sentence with period: %q", newsWithPeriod)
	}
}

func TestCleanSourcePost_SocialFooterLinks(t *testing.T) {
	// 1. Single-line hidden text_link social bar (Instagram | YouTube | Facebook) + leading bold entity.
	newsPart := "🔥 Хоразмда янги боғ очилди."
	bar := "\n\n📸 Instagram | ▶️ YouTube | 📘 Facebook"
	text1 := newsPart + bar
	boldOff := len(utf16.Encode([]rune("🔥 ")))
	boldLen := len(utf16.Encode([]rune("Хоразмда")))
	igOff := len(utf16.Encode([]rune(newsPart + "\n\n📸 ")))
	ytOff := len(utf16.Encode([]rune(newsPart + "\n\n📸 Instagram | ▶️ ")))
	fbOff := len(utf16.Encode([]rune(newsPart + "\n\n📸 Instagram | ▶️ YouTube | 📘 ")))
	got1, ent1 := CleanSourcePost(text1, []MessageEntity{
		{Type: "bold", Offset: boldOff, Length: boldLen},
		{Type: "text_link", Offset: igOff, Length: len("Instagram"), URL: "https://instagram.com/xorazmliklar"},
		{Type: "text_link", Offset: ytOff, Length: len("YouTube"), URL: "https://youtube.com/@xorazmliklar"},
		{Type: "text_link", Offset: fbOff, Length: len("Facebook"), URL: "https://facebook.com/xorazmliklar"},
	}, "")
	if got1 != newsPart || len(ent1) != 1 || ent1[0].Type != "bold" {
		t.Fatalf("expected social bar stripped and bold preserved, got text=%q ents=%+v", got1, ent1)
	}

	// 2. Multi-line social footer with CTA header + sibling Telegram link + @source.
	text2 := "Хоразмда муҳим янгилик эълон қилинди.\n\n" +
		"👇 Расмий саҳифаларимизга обуна бўлинг:\n" +
		"📸 Instagram: https://www.instagram.com/xorazmliklar_uz/\n" +
		"▶️ YouTube: https://youtube.com/@xorazmliklar\n" +
		"📘 Facebook: https://fb.com/xorazmliklar\n" +
		"✈️ Telegram: @xorazmliklar"
	got2, _ := CleanSourcePost(text2, nil, "xorazmliklar")
	if got2 != "Хоразмда муҳим янгилик эълон қилинди." {
		t.Fatalf("expected multiline social footer + CTA stripped cleanly, got %q", got2)
	}

	// 3. Inline social footer cluster appended to the end of a news sentence without newline.
	text3 := "Урганчда янги кўприк фойдаланишга топширилди. 👇 Instagram | YouTube | Facebook"
	u16Off := func(prefix string) int { return len(utf16.Encode([]rune(prefix))) }
	got3, _ := CleanSourcePost(text3, []MessageEntity{
		{Type: "text_link", Offset: u16Off("Урганчда янги кўприк фойдаланишга топширилди. 👇 "), Length: len("Instagram"), URL: "https://bit.ly/insta-xorazm"},
		{Type: "text_link", Offset: u16Off("Урганчда янги кўприк фойдаланишга топширилди. 👇 Instagram | "), Length: len("YouTube"), URL: "https://bit.ly/yt-xorazm"},
		{Type: "text_link", Offset: u16Off("Урганчда янги кўприк фойдаланишга топширилди. 👇 Instagram | YouTube | "), Length: len("Facebook"), URL: "https://bit.ly/fb-xorazm"},
	}, "")
	if got3 != "Урганчда янги кўприк фойдаланишга топширилди." {
		t.Fatalf("expected inline trailing social cluster stripped, got %q", got3)
	}

	// 4. Sibling Telegram link (different slug) on the same bar as Instagram/YouTube/Facebook must be stripped too.
	text4 := "Хабар матни.\n\nTelegram | Instagram | YouTube | Facebook"
	got4, _ := CleanSourcePost(text4, []MessageEntity{
		{Type: "text_link", Offset: u16Off("Хабар матни.\n\n"), Length: len("Telegram"), URL: "https://t.me/xorazmliklar_reserve"},
		{Type: "text_link", Offset: u16Off("Хабар матни.\n\nTelegram | "), Length: len("Instagram"), URL: "https://instagram.com/xorazm"},
		{Type: "text_link", Offset: u16Off("Хабар матни.\n\nTelegram | Instagram | "), Length: len("YouTube"), URL: "https://youtube.com/@xorazm"},
		{Type: "text_link", Offset: u16Off("Хабар матни.\n\nTelegram | Instagram | YouTube | "), Length: len("Facebook"), URL: "https://facebook.com/xorazm"},
	}, "xorazmliklar")
	if got4 != "Хабар матни." {
		t.Fatalf("expected Telegram|Instagram|YouTube|Facebook bar stripped cleanly, got %q", got4)
	}

	// 5. RewriteTextAndEntities replaces stripped social footer cleanly with target footer.
	withFooter, _ := RewriteTextAndEntities(text2, nil, "xorazmliklar", true, "@xorazm_cyr")
	if withFooter != "Хоразмда муҳим янгилик эълон қилинди.\n\n@xorazm_cyr" {
		t.Fatalf("unexpected rewrite with footer: %q", withFooter)
	}

	// 6. Safety guards:
	// (a) yandex.com must never trigger x.com regex;
	// (b) single Instagram news source URL inside prose stays intact;
	// (c) ad line stays intact for ad filter.
	newsYandex := "Янги сервис yandex.com орқали ишлайди."
	if got, _ := CleanSourcePost(newsYandex, nil, ""); got != newsYandex {
		t.Fatalf("yandex.com false-matched as social link: %q", got)
	}
	newsSingleIG := "Блогер видеони эълон қилди: https://instagram.com/p/C12345"
	if got, _ := CleanSourcePost(newsSingleIG, nil, ""); got != newsSingleIG {
		t.Fatalf("single news prose social link should stay intact: %q", got)
	}
	adSocial := "🛍 20% chegirma: https://instagram.com/shop_uz"
	if got, _ := CleanSourcePost(adSocial, nil, ""); got != adSocial {
		t.Fatalf("commercial ad line must not be stripped: %q", got)
	}

	// 7. Exact real Xorazmliklar footer with Web-sayt, Braille blank (U+2800), Twitter, and source tagline ending with period.
	realXorazmBody := "17-ноябр Халқаро талабалар куни!\n\nБайрамда ҳам йиғилиши қийин бўлаётган талабалар группасига юбориб қўйинг."
	realXorazm := realXorazmBody + "\n\u2800\n@XORAZMLIKLAR — Хоразмдаги энг тезкор ва ишончли хабарлар манбааси.\nInstagram | YouTube | Twitter | Web-sayt"
	gotX, entX := CleanSourcePost(realXorazm, []MessageEntity{
		{Type: "text_link", Offset: u16Off(realXorazmBody + "\n\u2800\n"), Length: len("@XORAZMLIKLAR"), URL: "https://t.me/XORAZMLIKLAR"},
		{Type: "text_link", Offset: u16Off(realXorazmBody + "\n\u2800\n@XORAZMLIKLAR — Хоразмдаги энг тезкор ва ишончли хабарлар манбааси.\n"), Length: len("Instagram"), URL: "http://instagram.com/xorazmliklaruz"},
		{Type: "text_link", Offset: u16Off(realXorazmBody + "\n\u2800\n@XORAZMLIKLAR — Хоразмдаги энг тезкор ва ишончли хабарлар манбааси.\nInstagram | "), Length: len("YouTube"), URL: "https://youtube.com/@xorazmliklaruz"},
		{Type: "text_link", Offset: u16Off(realXorazmBody + "\n\u2800\n@XORAZMLIKLAR — Хоразмдаги энг тезкор ва ишончли хабарлар манбааси.\nInstagram | YouTube | "), Length: len("Twitter"), URL: "https://x.com/xorazmliklaruz"},
		{Type: "text_link", Offset: u16Off(realXorazmBody + "\n\u2800\n@XORAZMLIKLAR — Хоразмдаги энг тезкор ва ишончли хабарлар манбааси.\nInstagram | YouTube | Twitter | "), Length: len("Web-sayt"), URL: "http://xorazmliklar.uz/"},
	}, "XORAZMLIKLAR")
	if gotX != realXorazmBody || len(entX) != 0 {
		t.Fatalf("expected Xorazmliklar Web-sayt + tagline + braille blank stripped, got text=%q ents=%+v", gotX, entX)
	}

	// Same post even without matching sourceUsername (cross-posted or dangling tagline):
	if gotX2, _ := CleanSourcePost(realXorazm, []MessageEntity{
		{Type: "text_link", Offset: u16Off(realXorazmBody + "\n\u2800\n"), Length: len("@XORAZMLIKLAR"), URL: "https://t.me/XORAZMLIKLAR"},
		{Type: "text_link", Offset: u16Off(realXorazmBody + "\n\u2800\n@XORAZMLIKLAR — Хоразмдаги энг тезкор ва ишончли хабарлар манбааси.\n"), Length: len("Instagram"), URL: "http://instagram.com/xorazmliklaruz"},
		{Type: "text_link", Offset: u16Off(realXorazmBody + "\n\u2800\n@XORAZMLIKLAR — Хоразмдаги энг тезкор ва ишончли хабарлар манбааси.\nInstagram | "), Length: len("YouTube"), URL: "https://youtube.com/@xorazmliklaruz"},
		{Type: "text_link", Offset: u16Off(realXorazmBody + "\n\u2800\n@XORAZMLIKLAR — Хоразмдаги энг тезкор ва ишончли хабарлар манбааси.\nInstagram | YouTube | Twitter | "), Length: len("Web-sayt"), URL: "http://xorazmliklar.uz/"},
	}, "other_source"); gotX2 != realXorazmBody {
		t.Fatalf("expected Xorazmliklar footer stripped even without sourceUsername match, got %q", gotX2)
	}

	// 8. Toshkent Bugun & Xorazm real signature lines:
	if gotTB, _ := CleanSourcePost("Янгилик матни.\n\n✅@TOSHKENT_BUGUN - ТОШКЕНТДАГИ ЭНГ КАТТА КАНАЛ. БИЗГА ҚЎШИЛИНГ!", nil, "TOSHKENT_BUGUN"); gotTB != "Янгилик матни." {
		t.Fatalf("expected Toshkent Bugun tagline stripped completely, got %q", gotTB)
	}
	if gotXor, _ := CleanSourcePost("Янгилик матни.\n\nБатафсил 👉 @XORAZM", nil, "XORAZM"); gotXor != "Янгилик матни." {
		t.Fatalf("expected 'Батафсил 👉 @XORAZM' stripped completely, got %q", gotXor)
	}

	// 9. Standalone website mention in news prose must NOT be stripped:
	newsWeb := "Расмий веб-сайт орқали ариза топшириш мумкин."
	if got, _ := CleanSourcePost(newsWeb, nil, ""); got != newsWeb {
		t.Fatalf("standalone website news sentence was over-stripped: %q", got)
	}

	// 10. Embedded text_link inside channel name at bottom of post (even without matching sourceUsername):
	body10 := "Тошкентда янги автобуслар йўлга қўйилди."
	text10 := body10 + "\n\n👉 Тошкентликлар 24"
	got10, ent10 := CleanSourcePost(text10, []MessageEntity{
		{Type: "text_link", Offset: u16Off(body10 + "\n\n👉 "), Length: len(utf16.Encode([]rune("Тошкентликлар 24"))), URL: "https://t.me/toshkentliklar24_uz"},
	}, "")
	if got10 != body10 || len(ent10) != 0 {
		t.Fatalf("expected embedded channel-name text_link stripped, got text=%q ents=%+v", got10, ent10)
	}

	// 11. Whole bottom line is an embedded channel name link (no emoji prefix):
	text11 := body10 + "\n\nХоразмликлар"
	got11, ent11 := CleanSourcePost(text11, []MessageEntity{
		{Type: "text_link", Offset: u16Off(body10 + "\n\n"), Length: len(utf16.Encode([]rune("Хоразмликлар"))), URL: "https://t.me/xorazmliklar_news"},
	}, "")
	if got11 != body10 || len(ent11) != 0 {
		t.Fatalf("expected bare embedded channel-name text_link stripped, got text=%q ents=%+v", got11, ent11)
	}

	// 12. Standalone single-line Telegram or Instagram text_link footer items + inline "Telegram | Instagram":
	text12 := body10 + "\n\n📲 Telegram\n📸 Instagram"
	got12, ent12 := CleanSourcePost(text12, []MessageEntity{
		{Type: "text_link", Offset: u16Off(body10 + "\n\n📲 "), Length: len("Telegram"), URL: "https://t.me/any_news_ch"},
		{Type: "text_link", Offset: u16Off(body10 + "\n\n📲 Telegram\n📸 "), Length: len("Instagram"), URL: "https://instagram.com/any_news_ch"},
	}, "")
	if got12 != body10 || len(ent12) != 0 {
		t.Fatalf("expected stacked Telegram/Instagram text_links stripped, got text=%q ents=%+v", got12, ent12)
	}

	text13 := body10 + " 👉 Telegram | Instagram"
	got13, ent13 := CleanSourcePost(text13, []MessageEntity{
		{Type: "text_link", Offset: u16Off(body10 + " 👉 "), Length: len("Telegram"), URL: "https://t.me/any_news_ch"},
		{Type: "text_link", Offset: u16Off(body10 + " 👉 Telegram | "), Length: len("Instagram"), URL: "https://instagram.com/any_news_ch"},
	}, "")
	if got13 != body10 || len(ent13) != 0 {
		t.Fatalf("expected inline 'Telegram | Instagram' stripped, got text=%q ents=%+v", got13, ent13)
	}

	// 13. Inline embedded channel link after pointer emoji at end of prose line:
	text14 := body10 + " 👉 Хоразмликлар"
	got14, ent14 := CleanSourcePost(text14, []MessageEntity{
		{Type: "text_link", Offset: u16Off(body10 + " 👉 "), Length: len(utf16.Encode([]rune("Хоразмликлар"))), URL: "https://t.me/xorazmliklar_uz"},
	}, "")
	if got14 != body10 || len(ent14) != 0 {
		t.Fatalf("expected inline pointer + embedded channel link stripped, got text=%q ents=%+v", got14, ent14)
	}

	// 14. Commercial manager handle at bottom must remain intact so ad filter catches it:
	adMgr := "Янги маҳсулотга 30% чегирма!\n\n👉 @shop_manager"
	if gotAdMgr, _ := CleanSourcePost(adMgr, nil, ""); gotAdMgr != adMgr {
		t.Fatalf("commercial ad manager handle should remain intact for ad filter, got %q", gotAdMgr)
	}
}
