package reposter

import (
	"hash/fnv"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"tg-reposter/internal/telegram"
)

const (
	maxDedupeEntriesPerTarget = 80
	maxFingerprintTokens      = 64
	dedupeSimilarityThreshold = 0.65
)

type postFingerprint struct {
	exactHash uint64
	tokens    []uint64
	normRunes int
	mediaUID  string
}

type dedupeEntry struct {
	fp postFingerprint
	at time.Time
}

type dedupeStore struct {
	mu       sync.Mutex
	byTarget map[int64][]dedupeEntry
}

func newDedupeStore() *dedupeStore {
	return &dedupeStore{
		byTarget: make(map[int64][]dedupeEntry),
	}
}

func buildFingerprint(cleanText string, grp postGroup) postFingerprint {
	fp := postFingerprint{
		mediaUID: extractMediaUniqueID(grp.msgs),
	}
	norm := normalizeForDedupe(cleanText)
	fp.normRunes = len([]rune(norm))
	if fp.normRunes >= 24 {
		fp.exactHash = fnv64(norm)
		fp.tokens = tokenizeUniqueHashes(norm)
	}
	return fp
}

func (d *dedupeStore) isDuplicate(targetID int64, fp postFingerprint, ttl time.Duration, now time.Time) bool {
	if ttl <= 0 {
		return false
	}
	if fp.normRunes < 24 && fp.mediaUID == "" {
		return false
	}

	cutoff := now.Add(-ttl)
	d.mu.Lock()
	defer d.mu.Unlock()

	entries := d.byTarget[targetID]
	if len(entries) == 0 {
		return false
	}

	alive := entries[:0]
	dup := false
	for _, e := range entries {
		if e.at.Before(cutoff) {
			continue
		}
		alive = append(alive, e)
		if !dup && fingerprintsMatch(fp, e.fp) {
			dup = true
		}
	}
	d.byTarget[targetID] = alive
	return dup
}

func (d *dedupeStore) record(targetID int64, fp postFingerprint, now time.Time) {
	if fp.normRunes < 24 && fp.mediaUID == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	entries := append(d.byTarget[targetID], dedupeEntry{fp: fp, at: now})
	if len(entries) > maxDedupeEntriesPerTarget {
		entries = entries[len(entries)-maxDedupeEntriesPerTarget:]
	}
	d.byTarget[targetID] = entries
}

func fingerprintsMatch(a, b postFingerprint) bool {
	if a.normRunes >= 24 && b.normRunes >= 24 {
		if a.exactHash == b.exactHash {
			return true
		}
		if len(a.tokens) >= 5 && len(b.tokens) >= 5 && sortedHashJaccard(a.tokens, b.tokens) >= dedupeSimilarityThreshold {
			return true
		}
	}
	if a.mediaUID != "" && a.mediaUID == b.mediaUID {
		if a.normRunes < 30 && b.normRunes < 30 {
			return true
		}
		if a.normRunes >= 24 && b.normRunes >= 24 && a.exactHash == b.exactHash {
			return true
		}
		if len(a.tokens) >= 4 && len(b.tokens) >= 4 && sortedHashJaccard(a.tokens, b.tokens) >= 0.50 {
			return true
		}
	}
	return false
}

func extractMediaUniqueID(msgs []*telegram.Message) string {
	if len(msgs) == 0 || msgs[0] == nil {
		return ""
	}
	m := msgs[0]
	switch {
	case len(m.Photo) > 0:
		return m.Photo[len(m.Photo)-1].FileUniqueID
	case m.Video != nil:
		return m.Video.FileUniqueID
	case m.Animation != nil:
		return m.Animation.FileUniqueID
	case m.Document != nil:
		return m.Document.FileUniqueID
	case m.Audio != nil:
		return m.Audio.FileUniqueID
	case m.VideoNote != nil:
		return m.VideoNote.FileUniqueID
	default:
		return ""
	}
}

func normalizeForDedupe(s string) string {
	fields := strings.Fields(strings.ToLower(s))
	var out []string
	for _, f := range fields {
		if strings.HasPrefix(f, "http://") || strings.HasPrefix(f, "https://") ||
			strings.HasPrefix(f, "t.me/") || strings.HasPrefix(f, "@") {
			continue
		}
		var b strings.Builder
		for _, r := range f {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				b.WriteRune(r)
			} else if b.Len() > 0 {
				out = append(out, b.String())
				b.Reset()
			}
		}
		if b.Len() > 0 {
			out = append(out, b.String())
		}
	}
	return strings.Join(out, " ")
}

func tokenizeUniqueHashes(norm string) []uint64 {
	words := strings.Fields(norm)
	if len(words) == 0 {
		return nil
	}
	hashes := make([]uint64, 0, min(len(words), maxFingerprintTokens))
	for _, w := range words {
		if len([]rune(w)) < 4 {
			continue
		}
		hashes = append(hashes, fnv64(w))
		if len(hashes) >= maxFingerprintTokens {
			break
		}
	}
	if len(hashes) == 0 {
		return nil
	}
	sort.Slice(hashes, func(i, j int) bool { return hashes[i] < hashes[j] })
	uniq := hashes[:1]
	for _, h := range hashes[1:] {
		if h != uniq[len(uniq)-1] {
			uniq = append(uniq, h)
		}
	}
	return uniq
}

func sortedHashJaccard(a, b []uint64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	i, j, inter := 0, 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			inter++
			i++
			j++
		case a[i] < b[j]:
			i++
		default:
			j++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func fnv64(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}
