package telegram

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf16"
)

// RewriteTextAndEntities optionally strips references/tails pointing to sourceUsername
// and appends footer while accurately preserving UTF-16 entity offsets and lengths.
func RewriteTextAndEntities(text string, entities []MessageEntity, sourceUsername string, stripSource bool, footer string) (string, []MessageEntity) {
	if text == "" {
		if footer == "" {
			return "", nil
		}
		return footer, nil
	}

	u16 := utf16.Encode([]rune(text))
	outEntities := make([]MessageEntity, len(entities))
	copy(outEntities, entities)

	if stripSource {
		u16, outEntities = cleanSourceU16(u16, outEntities, strings.TrimPrefix(sourceUsername, "@"))
	}

	u16, outEntities = trimTrailingWhitespaceU16(u16, outEntities)
	result := string(utf16.Decode(u16))

	if footer != "" {
		if result == "" {
			result = footer
		} else {
			result = result + "\n\n" + footer
		}
	}

	if len(outEntities) == 0 {
		return result, nil
	}
	return result, outEntities
}

// CleanSourcePost strips source channel mentions, trailing invite links (t.me/+..., joinchat),
// trailing social media footer links (Instagram, YouTube, Facebook, TikTok, etc.),
// and accompanying subscribe CTA headers while keeping UTF-16 entities aligned.
func CleanSourcePost(text string, entities []MessageEntity, sourceUsername string) (string, []MessageEntity) {
	return RewriteTextAndEntities(text, entities, sourceUsername, true, "")
}

var (
	reInviteLink      = regexp.MustCompile(`(?i)(?:https?://)?(?:t\.me|telegram\.me|telegram\.dog)/(?:\+[A-Za-z0-9_-]+|joinchat/[A-Za-z0-9_-]+)|tg://join\?invite=[A-Za-z0-9_-]+`)
	reSocialLink      = regexp.MustCompile(`(?i)(?:https?://|\b)(?:(?:www|m|l|vt|vm|mobile|web)\.)?(?:instagram\.com|instagr\.am|youtube\.com|youtu\.be|facebook\.com|fb\.com|fb\.watch|fb\.me|tiktok\.com|twitter\.com|x\.com|threads\.net|threads\.com|vk\.com|ok\.ru|rutube\.ru|dzen\.ru|zen\.yandex\.ru|linktr\.ee|mssg\.me)\b(?:/(?:[^\s<>"'\)]*[^\s<>"'\).,;:!?])?)?`)
	reAnyTelegramLink = regexp.MustCompile(`(?i)(?:https?://|\b)(?:t\.me|telegram\.me|telegram\.dog)/[A-Za-z0-9_+/\-=?&#]+|tg://(?:resolve\?domain=|join\?invite=)[A-Za-z0-9_=-]+`)
	reAtMention       = regexp.MustCompile(`@[A-Za-z0-9_]{3,}`)
	reAdContactHandle = regexp.MustCompile(`(?i)(?:@|t\.me/)[a-z0-9_]*(?:admin|manager|menedjer|menejer|reklama|sales|shop|store|market|order|zakaz|savdo)[a-z0-9_]*\b`)
	reMultiDigit      = regexp.MustCompile(`(?:\+?998[\s\-()]*(?:\d[\s\-()]*){7,}|(?:\d[\s\-()]*){9,})`)
)

func cleanSourceU16(u16 []uint16, entities []MessageEntity, username string) ([]uint16, []MessageEntity) {
	strippedTrailingSource := false
	if username != "" {
		u16, entities, strippedTrailingSource = stripSourceMentions(u16, entities, username)
	}
	return stripTrailingFooterAndCTA(u16, entities, username, strippedTrailingSource)
}

func stripSourceMentions(u16 []uint16, entities []MessageEntity, username string) ([]uint16, []MessageEntity, bool) {
	if username == "" {
		return u16, entities, false
	}
	trimmedEnd := trailingNonWhitespaceEndU16(u16)
	s := string(utf16.Decode(u16))
	escaped := regexp.QuoteMeta(username)
	// Match https://t.me/<user>, t.me/<user>, or @<user> (case-insensitive)
	re := regexp.MustCompile(`(?i)(?:https?://)?(?:t\.me/|telegram\.me/|telegram\.dog/|@)` + escaped + `/?\b`)
	reLinkURL := regexp.MustCompile(`(?i)^(?:https?://)?(?:t\.me|telegram\.me|telegram\.dog)/` + escaped + `/?(?:\?.*)?$`)

	var rawSpans []u16Span
	for _, loc := range re.FindAllStringIndex(s, -1) {
		startU16 := utf16Len(s[:loc[0]])
		endU16 := startU16 + utf16Len(s[loc[0]:loc[1]])
		rawSpans = append(rawSpans, u16Span{start: startU16, end: endU16})
	}
	for _, e := range entities {
		if e.Type == "text_link" && reLinkURL.MatchString(e.URL) && e.Length > 0 {
			rawSpans = append(rawSpans, u16Span{start: e.Offset, end: e.Offset + e.Length})
		}
	}
	if len(rawSpans) == 0 {
		return u16, entities, false
	}

	spans := make([]u16Span, 0, len(rawSpans))
	strippedTrailingLine := false
	for _, sp := range rawSpans {
		startU16, endU16 := sp.start, sp.end
		if startU16 < 0 {
			startU16 = 0
		}
		if endU16 > len(u16) {
			endU16 = len(u16)
		}
		if startU16 >= endU16 {
			continue
		}
		lineStart := startU16
		for lineStart > 0 && u16[lineStart-1] != '\n' {
			lineStart--
		}
		lineEnd := endU16
		for lineEnd < len(u16) && u16[lineEnd] != '\n' {
			lineEnd++
		}
		prefix := strings.TrimSpace(string(utf16.Decode(u16[lineStart:startU16])))
		suffix := strings.TrimSpace(string(utf16.Decode(u16[endU16:lineEnd])))
		dropWholeLine := (suffix == "" && (isPromoOrPlatformPrefix(prefix) || isCTASignatureHeader(prefix))) ||
			(isPromoOrPlatformPrefix(prefix) && isSourceLineSuffixTagline(suffix))
		if dropWholeLine {
			if lineEnd >= trimmedEnd {
				strippedTrailingLine = true
			}
			if lineStart > 0 && u16[lineStart-1] == '\n' {
				lineStart--
			} else if lineEnd < len(u16) && u16[lineEnd] == '\n' {
				lineEnd++
			}
			spans = append(spans, u16Span{start: lineStart, end: lineEnd})
		} else {
			startU16 = expandLeftOverConnector(u16, startU16, lineStart)
			spans = append(spans, u16Span{start: startU16, end: endU16})
		}
	}

	merged := mergeAndSortSpans(spans)
	u16, entities = applySpanDeletions(u16, entities, merged)
	return u16, entities, strippedTrailingLine
}

func stripTrailingFooterAndCTA(u16 []uint16, entities []MessageEntity, sourceUsername string, strippedTrailingSource bool) ([]uint16, []MessageEntity) {
	pendingCTAHeaders := 0
	if strippedTrailingSource {
		pendingCTAHeaders = 2
	}

	for pass := 0; pass < 12; pass++ {
		u16, entities = trimTrailingWhitespaceU16(u16, entities)
		if len(u16) == 0 {
			break
		}

		lineStart := len(u16)
		for lineStart > 0 && u16[lineStart-1] != '\n' {
			lineStart--
		}
		lineEnd := len(u16)
		lineStr := string(utf16.Decode(u16[lineStart:lineEnd]))

		invSpans, socSpans, tgSpans := collectLineFooterSpans(u16, entities, lineStart, lineEnd, lineStr)
		if len(invSpans) == 0 && len(socSpans) == 0 && len(tgSpans) > 0 {
			tgMerged := mergeAndSortSpans(tgSpans)
			tgRem := lineRemainderOutsideSpans(u16, lineStart, lineEnd, tgMerged)
			// Strip bottom channel signature lines containing a Telegram link, @channel, or hidden text_link to a channel
			// (e.g. "👉 Хоразмликлар", "Телеграм", "[Канал номи](t.me/...)"), while keeping ad-contact handles intact for the ad filter.
			if !hasAdOrClickbaitSignal(lineStr) && !reAdContactHandle.MatchString(lineStr) &&
				(isFooterRemainder(tgRem, sourceUsername) || isSourceLineSuffixTagline(tgRem)) {
				delStart := lineStart
				if delStart > 0 && u16[delStart-1] == '\n' {
					delStart--
				}
				u16, entities = applySpanDeletions(u16, entities, []u16Span{{start: delStart, end: lineEnd}})
				pendingCTAHeaders = 2
				continue
			}
			// Also handle inline trailing hidden channel text_link / @mention at the very end of a prose line
			// only when it is explicitly a Telegram invite/platform link or preceded by a pointer emoji (e.g. "Янгилик. 👉 Канал номи").
			if !hasAdOrClickbaitSignal(tgRem) && !reAdContactHandle.MatchString(lineStr) {
				if inlineDel := buildInlineTrailingTelegramChannelDeletions(u16, lineStart, lineEnd, tgMerged); len(inlineDel) > 0 {
					u16, entities = applySpanDeletions(u16, entities, mergeAndSortSpans(inlineDel))
					break
				}
			}
		}
		footerSpans := make([]u16Span, 0, len(invSpans)+len(socSpans)+len(tgSpans))
		footerSpans = append(footerSpans, invSpans...)
		footerSpans = append(footerSpans, socSpans...)
		if len(invSpans) > 0 || len(socSpans) > 0 {
			// Include sibling Telegram links/labels on the same social/invite footer bar.
			footerSpans = append(footerSpans, tgSpans...)
		}

		if len(footerSpans) > 0 {
			merged := mergeAndSortSpans(footerSpans)
			rem := lineRemainderOutsideSpans(u16, lineStart, lineEnd, merged)
			if isFooterRemainder(rem, sourceUsername) {
				delStart := lineStart
				if delStart > 0 && u16[delStart-1] == '\n' {
					delStart--
				}
				u16, entities = applySpanDeletions(u16, entities, []u16Span{{start: delStart, end: lineEnd}})
				pendingCTAHeaders = 2
				continue
			}

			// Real prose precedes the link(s) on the same line:
			// strip explicit invite links or a trailing cluster of >=2 social/platform links at line end (e.g. "Telegram | Instagram").
			delSpans := buildInlineTailDeletions(u16, lineStart, lineEnd, invSpans, socSpans, footerSpans, hasAdOrClickbaitSignal(rem))
			if len(delSpans) > 0 {
				u16, entities = applySpanDeletions(u16, entities, mergeAndSortSpans(delSpans))
			}
			break
		}

		if isSocialOnlyLine(lineStr, sourceUsername) || isDanglingSourceTaglineLine(lineStr) {
			delStart := lineStart
			if delStart > 0 && u16[delStart-1] == '\n' {
				delStart--
			}
			u16, entities = applySpanDeletions(u16, entities, []u16Span{{start: delStart, end: lineEnd}})
			pendingCTAHeaders = 2
			continue
		}

		if pendingCTAHeaders > 0 && isCTASignatureHeader(lineStr) {
			delStart := lineStart
			if delStart > 0 && u16[delStart-1] == '\n' {
				delStart--
			}
			u16, entities = applySpanDeletions(u16, entities, []u16Span{{start: delStart, end: lineEnd}})
			pendingCTAHeaders--
			continue
		}
		break
	}
	return u16, entities
}

func collectLineFooterSpans(u16 []uint16, entities []MessageEntity, lineStart, lineEnd int, lineStr string) (invSpans, socSpans, tgSpans []u16Span) {
	findMatches := func(re *regexp.Regexp) []u16Span {
		locs := re.FindAllStringIndex(lineStr, -1)
		out := make([]u16Span, 0, len(locs))
		for _, loc := range locs {
			st := lineStart + utf16Len(lineStr[:loc[0]])
			en := lineStart + utf16Len(lineStr[:loc[1]])
			out = append(out, u16Span{start: st, end: en})
		}
		return out
	}

	invSpans = findMatches(reInviteLink)
	socSpans = findMatches(reSocialLink)
	tgSpans = append(findMatches(reAnyTelegramLink), findMatches(reAtMention)...)

	for _, e := range entities {
		if e.Type != "text_link" || e.Length <= 0 {
			continue
		}
		ovStart := max(e.Offset, lineStart)
		ovEnd := min(e.Offset+e.Length, lineEnd)
		if ovStart >= ovEnd {
			continue
		}
		sp := u16Span{start: ovStart, end: ovEnd}
		vis := string(utf16.Decode(u16[ovStart:ovEnd]))
		platform := classifySocialPlatformLabel(vis)
		switch {
		case reInviteLink.MatchString(e.URL):
			invSpans = append(invSpans, sp)
		case reSocialLink.MatchString(e.URL) || (platform != "" && platform != "telegram"):
			socSpans = append(socSpans, sp)
		case reAnyTelegramLink.MatchString(e.URL) || platform == "telegram":
			tgSpans = append(tgSpans, sp)
		}
	}
	return invSpans, socSpans, tgSpans
}

func buildInlineTrailingTelegramChannelDeletions(u16 []uint16, lineStart, lineEnd int, tgMerged []u16Span) []u16Span {
	if len(tgMerged) == 0 {
		return nil
	}
	last := tgMerged[len(tgMerged)-1]
	tailRem := strings.TrimSpace(string(utf16.Decode(u16[last.end:lineEnd])))
	if tailRem != "" {
		return nil
	}
	st := expandLeftOverConnector(u16, last.start, lineStart)
	// Require a visible pointer/connector emoji or pipe separator immediately before the trailing channel link
	// so we never delete an organic mid-sentence mention.
	beforeLink := string(utf16.Decode(u16[st:last.start]))
	if strings.ContainsAny(beforeLink, "👉👇⬇⤵➡🔗✅📢📣📌📲📱✈💬|—–") {
		return []u16Span{{start: st, end: lineEnd}}
	}
	return nil
}

func buildInlineTailDeletions(u16 []uint16, lineStart, lineEnd int, invSpans, socSpans, allSpans []u16Span, remHasAd bool) []u16Span {
	var del []u16Span
	for _, sp := range mergeAndSortSpans(invSpans) {
		st := expandLeftOverConnector(u16, sp.start, lineStart)
		del = append(del, u16Span{start: st, end: sp.end})
	}
	if !remHasAd && len(socSpans) >= 1 && len(allSpans) >= 2 {
		if cluster, ok := findTrailingSocialCluster(u16, lineStart, lineEnd, mergeAndSortSpans(allSpans), mergeAndSortSpans(socSpans)); ok {
			st := expandLeftOverConnector(u16, cluster.start, lineStart)
			del = append(del, u16Span{start: st, end: cluster.end})
		}
	}
	return del
}

func findTrailingSocialCluster(u16 []uint16, lineStart, lineEnd int, allMerged, socMerged []u16Span) (u16Span, bool) {
	if len(allMerged) < 2 || len(socMerged) < 1 {
		return u16Span{}, false
	}
	last := allMerged[len(allMerged)-1]
	tailRem := string(utf16.Decode(u16[last.end:lineEnd]))
	if _, nonPlat := stripSocialTokens(tailRem); nonPlat != "" {
		return u16Span{}, false
	}

	clusterStart := last.start
	countInCluster := 1
	i := len(allMerged) - 2
	for i >= 0 {
		gap := string(utf16.Decode(u16[allMerged[i].end:clusterStart]))
		if _, nonPlat := stripSocialTokens(gap); nonPlat != "" {
			break
		}
		clusterStart = allMerged[i].start
		countInCluster++
		i--
	}

	// Require at least 2 adjacent platform/social links in the trailing cluster (e.g. "Telegram | Instagram" or "Instagram | YouTube"),
	// with at least 1 non-Telegram social link so regular prose mentions aren't affected.
	socialInCluster := 0
	for _, sp := range socMerged {
		if sp.start >= clusterStart {
			socialInCluster++
		}
	}
	if countInCluster < 2 || socialInCluster < 1 {
		return u16Span{}, false
	}
	return u16Span{start: clusterStart, end: lineEnd}, true
}

func lineRemainderOutsideSpans(u16 []uint16, lineStart, lineEnd int, sortedSpans []u16Span) string {
	var b strings.Builder
	cur := lineStart
	for _, sp := range sortedSpans {
		if sp.start > cur {
			b.WriteString(string(utf16.Decode(u16[cur:sp.start])))
		}
		if sp.end > cur {
			cur = sp.end
		}
	}
	if cur < lineEnd {
		b.WriteString(string(utf16.Decode(u16[cur:lineEnd])))
	}
	return strings.TrimSpace(b.String())
}

func expandLeftOverConnector(u16 []uint16, startU16, lineStart int) int {
	if startU16 > lineStart && u16[startU16-1] == ' ' {
		startU16--
	}
	// Strip standalone pointer/connector emojis directly preceding a stripped link (e.g. " 👉", " 📱").
	before := string(utf16.Decode(u16[lineStart:startU16]))
	trimmed := strings.TrimRight(before, " \t")
	if trimmed != "" {
		runes := []rune(trimmed)
		k := len(runes)
		for k > 0 && isConnectorOrVariationRune(runes[k-1]) {
			k--
		}
		if k < len(runes) && (k == 0 || runes[k-1] == ' ' || runes[k-1] == '\t') {
			newBefore := strings.TrimRight(string(runes[:k]), " \t")
			return lineStart + utf16Len(newBefore)
		}
	}
	return startU16
}

func isConnectorOrVariationRune(r rune) bool {
	switch r {
	case '👉', '👇', '⬇', '⤵', '➡', '🔗', '⚡', '✅', '📢', '📣', '📌', '🔺', '🔻',
		'📲', '📱', '📸', '📷', '📹', '🎥', '🎬', '📺', '▶', '🔵', '🟣', '🔴', '🌐', '🕊', '✈', '💬', '👍', '❗', '‼',
		'•', '|', '-', '—', '–', ':', 0xFE0F:
		return true
	}
	// Emoji skin tone modifiers.
	return r >= 0x1F3FB && r <= 0x1F3FF
}

func isFooterRemainder(rem, sourceUsername string) bool {
	if rem == "" {
		return true
	}
	if hasAdOrClickbaitSignal(rem) {
		return false
	}
	_, nonPlat := stripSocialTokens(rem)
	if nonPlat == "" {
		return true
	}
	if sourceUsername != "" && strings.EqualFold(nonPlat, strings.TrimPrefix(sourceUsername, "@")) {
		return true
	}
	// Preserve trailing sentence prose ending with a period before links (e.g. inline news text).
	if strings.HasSuffix(strings.TrimSpace(rem), ".") {
		return false
	}
	return isPromoOrPlatformPrefix(nonPlat) || isCTASignatureHeader(nonPlat)
}

func isSocialOnlyLine(line, sourceUsername string) bool {
	t := strings.TrimSpace(line)
	if t == "" || hasAdOrClickbaitSignal(t) || strings.HasSuffix(t, ".") {
		return false
	}
	platforms, nonPlat := stripSocialTokens(t)
	if platforms < 2 {
		return false
	}
	if nonPlat == "" {
		return true
	}
	if sourceUsername != "" && strings.EqualFold(nonPlat, strings.TrimPrefix(sourceUsername, "@")) {
		return true
	}
	return isPromoOrPlatformPrefix(nonPlat) || isCTASignatureHeader(nonPlat)
}

// stripSocialTokens separates known social-platform names from remaining words,
// returning the count of distinct social platforms and the cleaned non-platform words.
func stripSocialTokens(s string) (distinctPlatforms int, remainder string) {
	norm := strings.NewReplacer(
		"you tube", "youtube",
		"тик-ток", "tiktok",
		"ok.ru", "ok",
		"web-sayt", "websayt",
		"web sayt", "websayt",
		"veb-sayt", "websayt",
		"veb sayt", "websayt",
		"веб-сайт", "websayt",
		"веб сайт", "websayt",
		"web-site", "websayt",
		"web site", "websayt",
	).Replace(strings.ToLower(s))

	seen := make(map[string]struct{})
	var kept []string
	var cur strings.Builder
	flushWord := func() {
		if cur.Len() == 0 {
			return
		}
		tok := cur.String()
		cur.Reset()
		if plat := socialPlatformCanonical(tok); plat != "" {
			seen[plat] = struct{}{}
			return
		}
		kept = append(kept, tok)
	}

	for _, r := range norm {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '\'' || r == '’' || r == '‘' {
			cur.WriteRune(r)
		} else {
			flushWord()
		}
	}
	flushWord()

	return len(seen), strings.Join(kept, " ")
}

func classifySocialPlatformLabel(vis string) string {
	platforms, rest := stripSocialTokens(vis)
	if platforms == 0 {
		return ""
	}
	if rest != "" {
		// Also accept labels like "Telegram kanal", "Instagram sahifamiz", "YouTube канал".
		restLower := strings.ToLower(strings.TrimSpace(rest))
		allowedExtra := map[string]bool{
			"kanal": true, "kanali": true, "kanalimiz": true, "канал": true, "канали": true,
			"sahifa": true, "sahifamiz": true, "саҳифа": true, "саҳифамиз": true,
			"rasmiy": true, "расмий": true, "page": true, "official": true,
		}
		for _, w := range strings.Fields(restLower) {
			if !allowedExtra[w] {
				return ""
			}
		}
	}
	norm := strings.TrimSpace(strings.NewReplacer(
		"you tube", "youtube",
		"тик-ток", "tiktok",
		"ok.ru", "ok",
		"web-sayt", "websayt",
		"web sayt", "websayt",
		"veb-sayt", "websayt",
		"veb sayt", "websayt",
		"веб-сайт", "websayt",
		"веб сайт", "websayt",
		"web-site", "websayt",
		"web site", "websayt",
	).Replace(strings.ToLower(vis)))
	var cur strings.Builder
	for _, r := range norm {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else if cur.Len() > 0 {
			if p := socialPlatformCanonical(cur.String()); p != "" {
				return p
			}
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		if p := socialPlatformCanonical(cur.String()); p != "" {
			return p
		}
	}
	return ""
}

func socialPlatformCanonical(tok string) string {
	switch tok {
	case "instagram", "instagr", "instagrm", "instgram", "insta", "инстаграм", "инста":
		return "instagram"
	case "youtube", "ютуб", "ютюб", "yt":
		return "youtube"
	case "facebook", "фейсбук", "fb":
		return "facebook"
	case "tiktok", "тикток":
		return "tiktok"
	case "telegram", "телеграм", "tg":
		return "telegram"
	case "twitter", "твиттер", "x":
		return "twitter"
	case "threads":
		return "threads"
	case "vk", "вк", "vkontakte", "вконтакте":
		return "vk"
	case "ok", "одноклассники", "odnoklassniki":
		return "ok"
	case "websayt", "website", "vebsayt", "sayt", "site", "вебсайт", "сайт", "web", "веб":
		return "website"
	case "rutube", "рутуб":
		return "rutube"
	case "dzen", "zen", "дзен":
		return "dzen"
	default:
		return ""
	}
}

func trimLeftLeadingEmojisAndBlank(s string) string {
	return strings.TrimLeftFunc(s, func(r rune) bool {
		if isInvisibleOrSpaceRune(r) {
			return true
		}
		if r == '—' || r == '–' || r == '-' || r == '|' || r == ':' || r == '•' || r == '·' || r == '❗' || r == '‼' {
			return false
		}
		return isConnectorOrVariationRune(r)
	})
}

func trimRightConnectorsAndPunct(s string) string {
	return strings.TrimRightFunc(s, func(r rune) bool {
		return isInvisibleOrSpaceRune(r) || isConnectorOrVariationRune(r) || r == '.' || r == '!' || r == '?'
	})
}

func stripLeadingSeparator(s string) (body string, hadSep bool) {
	trimmed := strings.TrimSpace(trimLeftLeadingEmojisAndBlank(s))
	rest := strings.TrimLeftFunc(trimmed, func(r rune) bool {
		return isInvisibleOrSpaceRune(r) || r == '—' || r == '–' || r == '-' || r == '|' || r == ':' || r == '•' || r == '·' || r == '/'
	})
	return rest, len(rest) < len(trimmed)
}

func containsExplicitChannelTagline(lower string) bool {
	phrases := []string{
		"энг тезкор ва ишончли хабарлар", "eng tezkor va ishonchli xabarlar",
		"хабарлар манба", "xabarlar manba",
		"янгиликлар манба", "yangiliklar manba",
		"бизга қўшилинг", "bizga qo'shiling", "bizga qo‘shiling", "bizga qoshiling",
		"обуна бўлинг", "obuna bo'ling", "obuna bo‘ling", "obuna boling", "подписывайтесь",
		"энг катта канал", "eng katta kanal",
		"энг йирик канал", "eng yirik kanal",
		"расмий саҳифаларимиз", "rasmiy sahifalarimiz",
		"расмий канали", "rasmiy kanali",
	}
	for _, p := range phrases {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

func containsChannelTaglineToken(lower string) bool {
	ctaTokens := []string{
		"канал", "kanal",
		"обуна", "obuna",
		"подпис",
		"аъзо", "азо", "a'zo", "azo bo",
		"қўшилинг", "qo'shiling", "qo‘shiling", "qoshiling",
		"уланиш", "ulanish",
		"манба", "manba", "источник",
		"миллионлик",
		"кузат", "kuzat",
		"ижтимоий", "ijtimoiy",
		"тармоқ", "tarmoq",
		"саҳифалар", "sahifalar", "саҳифамиз", "sahifamiz", "саҳифасига", "sahifasiga",
		"соцсет",
		"биз билан", "biz bilan",
		"расмий саҳиф", "rasmiy sahif", "расмий канал", "rasmiy kanal",
	}
	for _, tok := range ctaTokens {
		if strings.Contains(lower, tok) {
			return true
		}
	}
	return false
}

func isSourceLineSuffixTagline(suffix string) bool {
	t := strings.TrimSpace(suffix)
	if t == "" || len([]rune(t)) > 160 || hasAdOrClickbaitSignal(t) {
		return false
	}
	body, hadSep := stripLeadingSeparator(t)
	if body == "" {
		return true
	}
	lower := strings.ToLower(body)
	if hadSep {
		return containsChannelTaglineToken(lower) || containsExplicitChannelTagline(lower) || isPromoOrPlatformPrefix(body)
	}
	if containsExplicitChannelTagline(lower) {
		return true
	}
	if strings.HasSuffix(t, ".") {
		return false
	}
	return containsChannelTaglineToken(lower)
}

func isDanglingSourceTaglineLine(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" || len([]rune(t)) > 160 || hasAdOrClickbaitSignal(t) {
		return false
	}
	body, hadSep := stripLeadingSeparator(t)
	if body == "" {
		return false
	}
	lower := strings.ToLower(body)
	if hadSep {
		return containsChannelTaglineToken(lower) || containsExplicitChannelTagline(lower)
	}
	return containsExplicitChannelTagline(lower)
}

func isCTASignatureHeader(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return false
	}
	if len([]rune(t)) > 160 || hasAdOrClickbaitSignal(t) {
		return false
	}
	if containsDownArrowEmoji(t) {
		return true
	}
	lower := strings.ToLower(t)
	if containsExplicitChannelTagline(lower) {
		return true
	}
	// Avoid deleting full prose sentences ending with a period unless it's explicitly a channel tagline.
	if strings.HasSuffix(t, ".") {
		return false
	}
	return containsChannelTaglineToken(lower) || isPromoOrPlatformPrefix(t)
}

func containsDownArrowEmoji(s string) bool {
	return strings.ContainsAny(s, "👇⬇⤵🔻🔽")
}

func hasAdOrClickbaitSignal(s string) bool {
	if reMultiDigit.MatchString(s) {
		return true
	}
	lower := strings.ToLower(s)
	blockers := []string{
		"реклам", "reklam",
		"чегирма", "chegirma", "скидк", "skidk",
		"акция", "aksiya", "aktsiya",
		"сотилад", "sotilad", "продаж", "продает", "продаёт",
		"ижара", "ijara", "аренд",
		"ваканс", "vakans", "ишга таклиф", "ishga taklif", "ишга қабул", "ishga qabul", "ишга марҳамат", "ishga marhamat",
		"кредит", "kredit", "рассроч",
		"тўлиқ видео", "toliq video", "to'liq video", "to‘liq video", "тўлиқ қисм", "to'liq qism", "to‘liq qism",
		"давоми бу", "давоми шу", "давоми ёпиқ", "давоми канал", "davomi bu", "davomi shu", "davomi yopiq", "davomi kanal", "продолжен",
		"ёпиқ канал", "yopiq kanal", "закрытый канал", "закрытом канал",
		"$", " сўм", " сум", "сумлик", "so'm", "so‘m", "rubl",
	}
	for _, b := range blockers {
		if strings.Contains(lower, b) {
			return true
		}
	}
	return false
}

func isPromoOrPlatformPrefix(prefix string) bool {
	trimmed := strings.TrimSpace(prefix)
	if trimmed == "" {
		return true
	}
	lower := strings.ToLower(trimRightConnectorsAndPunct(trimmed))
	switch lower {
	case "", "kanalimiz", "kanal", "manba", "источник", "канал", "подписаться", "подписывайтесь",
		"obuna bo'ling", "obuna boling", "обуна бўлинг", "batafsil", "батафсил",
		"kuzatib boring", "кузатиб боринг", "bizni kuzating", "бизни кузатинг",
		"bizning sahifalar", "расмий саҳифаларимиз":
		return true
	}
	if _, rest := stripSocialTokens(prefix); rest == "" {
		return true
	}
	// Check if prefix contains only symbols/emojis/punctuation/spaces (e.g. "👉", "✅", "🔗")
	for _, r := range prefix {
		if !isInvisibleOrSpaceRune(r) && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			return false
		}
	}
	return true
}

func trailingNonWhitespaceEndU16(u16 []uint16) int {
	end := len(u16)
	for end > 0 {
		r := rune(u16[end-1])
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			end--
		} else {
			break
		}
	}
	return end
}

func mergeAndSortSpans(in []u16Span) []u16Span {
	if len(in) <= 1 {
		return in
	}
	// Insertion sort suffices for tiny span slices per post.
	cp := append([]u16Span(nil), in...)
	for i := 1; i < len(cp); i++ {
		cur := cp[i]
		j := i - 1
		for j >= 0 && (cp[j].start > cur.start || (cp[j].start == cur.start && cp[j].end > cur.end)) {
			cp[j+1] = cp[j]
			j--
		}
		cp[j+1] = cur
	}
	return mergeSpans(cp)
}

func applySpanDeletions(u16 []uint16, entities []MessageEntity, merged []u16Span) ([]uint16, []MessageEntity) {
	for i := len(merged) - 1; i >= 0; i-- {
		sp := merged[i]
		if sp.start < 0 {
			sp.start = 0
		}
		if sp.end > len(u16) {
			sp.end = len(u16)
		}
		if sp.start >= sp.end {
			continue
		}
		delLen := sp.end - sp.start
		u16 = append(u16[:sp.start], u16[sp.end:]...)
		entities = adjustEntitiesAfterDelete(entities, sp.start, sp.end, delLen)
	}
	return u16, entities
}

type u16Span struct {
	start int
	end   int
}

func mergeSpans(in []u16Span) []u16Span {
	if len(in) <= 1 {
		return in
	}
	out := []u16Span{in[0]}
	for _, cur := range in[1:] {
		last := &out[len(out)-1]
		if cur.start <= last.end {
			if cur.end > last.end {
				last.end = cur.end
			}
		} else {
			out = append(out, cur)
		}
	}
	return out
}

func adjustEntitiesAfterDelete(entities []MessageEntity, delStart, delEnd, delLen int) []MessageEntity {
	out := make([]MessageEntity, 0, len(entities))
	for _, e := range entities {
		eStart := e.Offset
		eEnd := e.Offset + e.Length
		if eEnd <= delStart {
			out = append(out, e)
			continue
		}
		if eStart >= delEnd {
			e.Offset -= delLen
			out = append(out, e)
			continue
		}
		// Entity overlaps deleted span: trim overlapping portion.
		newStart := eStart
		if newStart > delStart {
			newStart = delStart
		}
		overlapStart := max(eStart, delStart)
		overlapEnd := min(eEnd, delEnd)
		newLen := e.Length - (overlapEnd - overlapStart)
		if eStart >= delStart {
			newStart = delStart
		}
		if newLen > 0 {
			e.Offset = newStart
			e.Length = newLen
			out = append(out, e)
		}
	}
	return out
}

func isInvisibleOrSpaceRune(r rune) bool {
	if unicode.IsSpace(r) {
		return true
	}
	switch r {
	case 0x2800, // Braille Pattern Blank (⠀)
		0x200B, // Zero Width Space
		0x200C, // Zero Width Non-Joiner
		0x200D, // Zero Width Joiner
		0xFEFF, // BOM / Zero Width No-Break Space
		0x2060, // Word Joiner
		0x3164, // Hangul Filler
		0x115F, // Hangul Choseong Filler
		0x1160, // Hangul Jungseong Filler
		0xFFA0: // Halfwidth Hangul Filler
		return true
	}
	return false
}

func trimTrailingWhitespaceU16(u16 []uint16, entities []MessageEntity) ([]uint16, []MessageEntity) {
	end := len(u16)
	for end > 0 {
		if isInvisibleOrSpaceRune(rune(u16[end-1])) {
			end--
		} else {
			break
		}
	}
	if end == len(u16) {
		return u16, entities
	}
	u16 = u16[:end]
	trimmed := make([]MessageEntity, 0, len(entities))
	for _, e := range entities {
		if e.Offset >= end {
			continue
		}
		if e.Offset+e.Length > end {
			e.Length = end - e.Offset
		}
		if e.Length > 0 {
			trimmed = append(trimmed, e)
		}
	}
	return u16, trimmed
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}
