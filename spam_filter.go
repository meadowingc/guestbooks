package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	spamMinCorpusDocs          int64   = 5
	maxTokensPerMessage        int     = 200
	maxScanWordsPerField       int     = 1000
	maxTokenLength             int     = 128
	maxInformativeTokens       int     = 15
	spamRobinsonStrength       float64 = 2.5
	spamPriorProbability       float64 = 0.4
	spamSuspectedThreshold     float64 = 0.85
	spamRawMarkupHoldFloor     float64 = 0.88
	spamBaselineEquivalentDocs float64       = 36.0
	spamOwnerVoteWeight        float64       = 4.0
	maxSingleURLTokenProb      float64       = 0.72
	spamLongBlastMinRunes      int           = 80
	spamLongBlastWindow        time.Duration = 24 * time.Hour
	spamLongBlastMinGuestbooks int           = 4
)

var (
	urlExtractPattern         = regexp.MustCompile(`(?i)(?:https?://|www\.|t\.me/)[^\s<>"'\)\]]+`)
	disallowedNameLinkPattern = regexp.MustCompile(`(?i)(?:https?://|www\.|<a[\s\t>]|href\s*=|\[url\s*=|\[url\]|\[link\s*=|\b(?:[a-z0-9](?:[a-z0-9\-]{0,61}[a-z0-9])?\.)+[a-z]{2,24}/\S+)`)
	emailExtractPattern       = regexp.MustCompile(`(?i)\b[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,24}\b`)
	bareDomainPattern   = regexp.MustCompile(`(?i)\b(?:[a-z0-9](?:[a-z0-9\-]{0,61}[a-z0-9])?\.)+(?:com|org|net|edu|gov|io|co|me|cafe|dev|app|xyz|top|ru|cn|uk|de|fr|jp|kr|au|ca|br|it|es|nl|pl|se|no|fi|ch|at|be|info|biz|online|site|store|shop|club|vip|icu|live|pro|tech|art|blog|page|gg|tv|cc|ly|gl|to|in|us|example)(?:/[^\s<>"'\)\]]*)?\b`)
	promoMoneyPattern   = regexp.MustCompile(`(?i)(?:\$\s*\d{2,}|\d{2,}\s*\$|\b\d+\s*(?:usd|usdt|eth|btc)\b)`)

	commonEnglishStopWords = map[string]bool{
		"the": true, "and": true, "for": true, "that": true, "this": true,
		"with": true, "you": true, "are": true, "was": true, "have": true,
		"from": true, "your": true, "but": true, "not": true,
		"at": true, "to": true, "in": true, "on": true, "is": true,
		"it": true, "of": true, "or": true, "as": true, "be": true,
		"by": true, "an": true, "so": true, "if": true, "we": true,
		"my": true, "me": true, "he": true, "she": true, "they": true,
		"them": true, "their": true, "our": true, "us": true, "do": true,
		"go": true, "up": true, "out": true, "all": true, "can": true,
		"will": true, "just": true, "more": true, "some": true, "into": true,
		"over": true, "after": true, "before": true, "about": true, "also": true,
		"very": true, "really": true, "much": true, "many": true, "well": true,
		"back": true, "even": true, "still": true, "here": true, "there": true,
		"when": true, "where": true, "what": true, "which": true, "who": true,
		"how": true, "why": true, "now": true, "right": true, "nice": true,
		"great": true, "good": true, "cool": true, "site": true, "website": true,
		"webpage": true, "page": true, "post": true, "blog": true,
		"hi": true, "hello": true, "hey": true, "thanks": true, "thank": true,
		"guestbook": true, "guestbooks": true, "keep": true, "keeping": true,
		"lovely": true,
	}

	homoglyphToLatin = map[rune]rune{
		'а': 'a', 'ɑ': 'a', 'е': 'e', 'і': 'i', 'о': 'o', 'р': 'p',
		'с': 'c', 'у': 'y', 'х': 'x', 'һ': 'h', 'ѕ': 's', 'ј': 'j',
		'α': 'a', 'β': 'b', 'ε': 'e', 'ι': 'i', 'κ': 'k', 'ν': 'v',
		'ο': 'o', 'ρ': 'p', 'τ': 't', 'υ': 'u', 'χ': 'x',
	}
)

type tokenBucket struct {
	seen   map[string]bool
	tokens []string
}

func newTokenBucket() *tokenBucket {
	return &tokenBucket{
		seen:   make(map[string]bool, 64),
		tokens: make([]string, 0, 64),
	}
}

func (b *tokenBucket) add(token string) {
	if len(b.tokens) >= maxTokensPerMessage || token == "" || len(token) > maxTokenLength {
		return
	}
	if !b.seen[token] {
		b.seen[token] = true
		b.tokens = append(b.tokens, token)
	}
}

func tokenizeMessageForSpam(message Message) []string {
	return tokenizeSpamInput(message.Name, message.Text)
}

func stripInvisibleFormatRunes(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) || r == '\u00ad' || r == '\u180e' || r == '\u2060' || r == '\ufeff' {
			return -1
		}
		return r
	}, s)
}

func hexVal(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

// decodePercentHex decodes valid %XX sequences while leaving literal '%' characters
// (such as "100% bonus") intact instead of aborting like url.QueryUnescape.
func decodePercentHex(s string) string {
	if !strings.ContainsRune(s, '%') {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := hexVal(s[i+1])
			lo, ok2 := hexVal(s[i+2])
			if ok1 && ok2 {
				out = append(out, (hi<<4)|lo)
				i += 2
				continue
			}
		}
		out = append(out, s[i])
	}
	return string(out)
}

func stripIdentifiersAndURLs(s string) string {
	cleaned := urlExtractPattern.ReplaceAllString(s, " ")
	cleaned = emailExtractPattern.ReplaceAllString(cleaned, " ")
	cleaned = bareDomainPattern.ReplaceAllString(cleaned, " ")
	return cleaned
}

// nameContainsDisallowedLink rejects URLs, domain/path links (e.g. t.me/..., graph.org/...),
// and HTML/BBCode link markup stuffed into the visitor Name field while allowing bare
// indie-web domain handles (such as "th.blog.br") and slash pronouns ("Alex (they/them)").
func nameContainsDisallowedLink(name string) bool {
	normName := stripInvisibleFormatRunes(strings.TrimSpace(norm.NFKC.String(name)))
	if normName == "" {
		return false
	}
	if disallowedNameLinkPattern.MatchString(normName) {
		return true
	}
	decoded := stripInvisibleFormatRunes(decodePercentHex(normName))
	return decoded != normName && disallowedNameLinkPattern.MatchString(decoded)
}

func normalizeLongBlastText(text string) string {
	return strings.Join(strings.Fields(stripInvisibleFormatRunes(norm.NFKC.String(strings.ToLower(text)))), " ")
}

// isRecentCrossGuestbookLongBlast holds verbatim >=80-rune messages blasted across
// >=4 distinct guestbooks within 24 hours unless the target guestbook already has an
// explicit owner-approved ham copy of the same text.
func isRecentCrossGuestbookLongBlast(database *gorm.DB, guestbookID uint, text string, now time.Time) (bool, error) {
	canon := normalizeLongBlastText(text)
	if utf8.RuneCountInString(canon) < spamLongBlastMinRunes {
		return false, nil
	}

	type recentCandidate struct {
		GuestbookID uint
		SpamStatus  SpamStatus
		Text        string
	}

	var ownerHamRows []recentCandidate
	if err := database.Model(&Message{}).
		Select("guestbook_id, spam_status, text").
		Where("guestbook_id = ? AND parent_message_id IS NULL AND spam_status = ?", guestbookID, SpamStatusHam).
		Find(&ownerHamRows).Error; err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return false, nil
		}
		return false, err
	}
	for _, row := range ownerHamRows {
		if normalizeLongBlastText(row.Text) == canon {
			return false, nil
		}
	}

	var recent []recentCandidate
	cutoff := now.Add(-spamLongBlastWindow)
	if err := database.Unscoped().Model(&Message{}).
		Select("guestbook_id, spam_status, text").
		Where("created_at >= ? AND parent_message_id IS NULL AND (deleted_at IS NULL OR spam_status = ?) AND spam_status != ?",
			cutoff, SpamStatusSpam, SpamStatusHam).
		Find(&recent).Error; err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return false, nil
		}
		return false, err
	}

	priorGuestbooks := make(map[uint]bool, spamLongBlastMinGuestbooks)
	for _, row := range recent {
		if row.GuestbookID == guestbookID || priorGuestbooks[row.GuestbookID] {
			continue
		}
		if normalizeLongBlastText(row.Text) == canon {
			priorGuestbooks[row.GuestbookID] = true
			if len(priorGuestbooks)+1 >= spamLongBlastMinGuestbooks {
				return true, nil
			}
		}
	}
	return false, nil
}

// tokenizeSpamInput extracts deduplicated lexical and anonymous structural tokens
// from a guestbook submission's name and message body. Visitor email, Website URL,
// and specific domain/host/TLD values are intentionally never tokenized or stored.
func tokenizeSpamInput(name, text string) []string {
	bucket := newTokenBucket()

	normName := stripInvisibleFormatRunes(strings.TrimSpace(norm.NFKC.String(name)))
	normText := stripInvisibleFormatRunes(strings.TrimSpace(norm.NFKC.String(text)))

	combinedRawLower := strings.ToLower(normName + "\n" + normText)
	if unpacked, err := url.QueryUnescape(combinedRawLower); err == nil {
		combinedRawLower += "\n" + strings.ToLower(stripInvisibleFormatRunes(unpacked))
	} else {
		combinedRawLower += "\n" + strings.ToLower(stripInvisibleFormatRunes(decodePercentHex(combinedRawLower)))
	}

	if strings.Contains(combinedRawLower, "<a ") ||
		strings.Contains(combinedRawLower, "<a\t") ||
		strings.Contains(combinedRawLower, "href=") ||
		strings.Contains(combinedRawLower, "<meta") ||
		strings.Contains(combinedRawLower, "<iframe") ||
		strings.Contains(combinedRawLower, "<script") {
		bucket.add("feat:html_link")
	}
	if strings.Contains(combinedRawLower, "[url=") ||
		strings.Contains(combinedRawLower, "[url]") ||
		strings.Contains(combinedRawLower, "[link=") {
		bucket.add("feat:bbcode_link")
	}
	if promoMoneyPattern.MatchString(normName) || promoMoneyPattern.MatchString(normText) {
		bucket.add("feat:currency_promo")
	}

	if urlExtractPattern.MatchString(normName) || disallowedNameLinkPattern.MatchString(normName) {
		bucket.add("feat:url_in_name")
	}

	textURLs := urlExtractPattern.FindAllString(normText, 16)
	if len(textURLs) == 1 {
		bucket.add("feat:urls_in_text_1")
	} else if len(textURLs) >= 2 {
		bucket.add("feat:urls_in_text_many")
	}

	cleanName := stripIdentifiersAndURLs(normName)
	cleanText := stripIdentifiersAndURLs(normText)

	nameWords, mixedInName := extractTextWordTokens(cleanName, "name:", false)
	textWords, mixedInText := extractTextWordTokens(cleanText, "word:", true)
	if mixedInName || mixedInText {
		bucket.add("feat:mixed_script")
	}
	for i, tok := range nameWords {
		if i >= 24 {
			break
		}
		bucket.add(tok)
	}

	remaining := maxTokensPerMessage - len(bucket.tokens)
	if len(textWords) <= remaining {
		for _, tok := range textWords {
			bucket.add(tok)
		}
	} else if remaining > 0 {
		// Retain both head and tail words so 200-word filler prefixes cannot hide a spam footer.
		headCount := remaining / 2
		for i := 0; i < len(textWords) && len(bucket.tokens) < maxTokensPerMessage-headCount; i++ {
			bucket.add(textWords[i])
		}
		for i := len(textWords) - 1; i >= 0 && len(bucket.tokens) < maxTokensPerMessage; i-- {
			bucket.add(textWords[i])
		}
	}

	return bucket.tokens
}

func isCJKRune(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

func extractTextWordTokens(text, prefix string, filterStopWords bool) ([]string, bool) {
	foundMixedScript := false
	var extracted []string
	runs := strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.Is(unicode.Mn, r) && !unicode.Is(unicode.Me, r)
	})
	if len(runs) > maxScanWordsPerField {
		half := maxScanWordsPerField / 2
		runs = append(append([]string(nil), runs[:half]...), runs[len(runs)-half:]...)
	}

	for _, run := range runs {
		lower := strings.ToLower(run)
		rawRunes := []rune(lower)
		if len(rawRunes) == 0 {
			continue
		}

		hasLatin := false
		hasCyrillicOrGreek := false
		hasCJK := false
		for _, r := range rawRunes {
			if unicode.Is(unicode.Latin, r) {
				hasLatin = true
			}
			if unicode.Is(unicode.Cyrillic, r) || unicode.Is(unicode.Greek, r) {
				hasCyrillicOrGreek = true
			}
			if isCJKRune(r) {
				hasCJK = true
			}
		}

		// Standard accented letters are already composed by NFKC above; stripping
		// leftover Mn/Me marks on Latin/Cyrillic/Greek defeats strikethrough/zalgo splitting.
		runes := make([]rune, 0, len(rawRunes))
		allDigits := true
		for _, r := range rawRunes {
			if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
				if hasLatin || hasCyrillicOrGreek {
					continue
				}
			}
			if !unicode.IsDigit(r) {
				allDigits = false
			}
			runes = append(runes, r)
		}
		if len(runes) == 0 || allDigits {
			continue
		}
		lowerClean := string(runes)
		if hasLatin && hasCyrillicOrGreek {
			foundMixedScript = true
			var folded strings.Builder
			for _, r := range runes {
				if mapped, ok := homoglyphToLatin[r]; ok {
					folded.WriteRune(mapped)
				} else {
					folded.WriteRune(r)
				}
			}
			foldedWord := folded.String()
			if n := utf8.RuneCountInString(foldedWord); n >= 2 && n <= 32 {
				if !filterStopWords || !commonEnglishStopWords[foldedWord] {
					extracted = append(extracted, prefix+foldedWord)
				}
			}
		}

		if hasCJK {
			cjkRunes := make([]rune, 0, len(runes))
			for _, r := range runes {
				if isCJKRune(r) {
					cjkRunes = append(cjkRunes, r)
				}
			}
			if len(cjkRunes) == 1 {
				extracted = append(extracted, prefix+string(cjkRunes))
			} else {
				for i := 0; i+1 < len(cjkRunes); i++ {
					extracted = append(extracted, prefix+string(cjkRunes[i:i+2]))
				}
			}
		}

		if len(runes) >= 2 && len(runes) <= 32 && !hasCJK {
			if filterStopWords && commonEnglishStopWords[lowerClean] {
				continue
			}
			extracted = append(extracted, prefix+lowerClean)
		}
	}

	return extracted, foundMixedScript
}

type scoredSpamToken struct {
	token     string
	prob      float64
	extremity float64
}

type aggregatedTokenCounts struct {
	baseSpam  int64
	baseHam   int64
	ownerSpam int64
	ownerHam  int64
}

// classifySubmissionSpam computes the posterior spam probability in [0, 1] by
// combining the global baseline (AdminUserID = 0) with the guestbook owner's
// isolated training overlay (ownerAdminUserID > 0).
func classifySubmissionSpam(database *gorm.DB, ownerAdminUserID uint, name, text string) (float64, bool, error) {
	tokens := tokenizeSpamInput(name, text)
	if len(tokens) == 0 {
		return 0, false, nil
	}

	scopeIDs := []uint{spamBaselineOwnerID}
	if ownerAdminUserID != spamBaselineOwnerID {
		scopeIDs = append(scopeIDs, ownerAdminUserID)
	}

	var stats []SpamModelStat
	if err := database.Where("admin_user_id IN ?", scopeIDs).Find(&stats).Error; err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return 0, false, nil
		}
		return 0, false, err
	}
	if len(stats) == 0 {
		return 0, false, nil
	}

	var baseStat, ownerStat SpamModelStat
	for _, s := range stats {
		if s.AdminUserID == spamBaselineOwnerID {
			baseStat = s
		} else if s.AdminUserID == ownerAdminUserID {
			ownerStat = s
		}
	}

	totalSpamDocs := baseStat.SpamDocs + ownerStat.SpamDocs
	totalHamDocs := baseStat.HamDocs + ownerStat.HamDocs
	if totalSpamDocs < spamMinCorpusDocs || totalHamDocs < spamMinCorpusDocs {
		return 0, false, nil
	}

	var rows []SpamToken
	if err := database.Where("admin_user_id IN ? AND token IN ?", scopeIDs, tokens).Find(&rows).Error; err != nil {
		return 0, false, err
	}

	byToken := make(map[string]*aggregatedTokenCounts, len(tokens))
	for _, row := range rows {
		agg := byToken[row.Token]
		if agg == nil {
			agg = &aggregatedTokenCounts{}
			byToken[row.Token] = agg
		}
		if row.AdminUserID == spamBaselineOwnerID {
			agg.baseSpam += row.SpamCount
			agg.baseHam += row.HamCount
		} else if row.AdminUserID == ownerAdminUserID {
			agg.ownerSpam += row.SpamCount
			agg.ownerHam += row.HamCount
		}
	}

	// Plain-text guestbook messages never render HTML or BBCode links; hold raw markup
	// links as suspected spam unless this owner explicitly trained them as ham.
	hasRawMarkupLink := false
	for _, tok := range tokens {
		if tok == "feat:html_link" || tok == "feat:bbcode_link" {
			agg := byToken[tok]
			if agg == nil || agg.ownerHam <= agg.ownerSpam {
				hasRawMarkupLink = true
				break
			}
		}
	}
	if len(rows) == 0 {
		if hasRawMarkupLink {
			return spamRawMarkupHoldFloor, true, nil
		}
		return 0, false, nil
	}

	hasBaseline := baseStat.SpamDocs >= spamMinCorpusDocs && baseStat.HamDocs >= spamMinCorpusDocs
	largeSpamCorpus := totalSpamDocs >= 20
	candidates := make([]scoredSpamToken, 0, len(byToken))

	for tok, agg := range byToken {
		totalObs := agg.baseSpam + agg.baseHam + agg.ownerSpam + agg.ownerHam
		if totalObs <= 0 {
			continue
		}

		var spamStrength, hamStrength float64
		if hasBaseline {
			spamStrength = spamBaselineEquivalentDocs*math.Min(1.0, float64(agg.baseSpam)/float64(baseStat.SpamDocs)) + spamOwnerVoteWeight*float64(agg.ownerSpam)
			hamStrength = spamBaselineEquivalentDocs*math.Min(1.0, float64(agg.baseHam)/float64(baseStat.HamDocs)) + spamOwnerVoteWeight*float64(agg.ownerHam)
		} else if ownerStat.SpamDocs >= spamMinCorpusDocs && ownerStat.HamDocs >= spamMinCorpusDocs {
			spamStrength = math.Min(1.0, float64(agg.ownerSpam)/float64(ownerStat.SpamDocs))
			hamStrength = math.Min(1.0, float64(agg.ownerHam)/float64(ownerStat.HamDocs))
		} else {
			continue
		}

		if spamStrength == 0 && hamStrength == 0 {
			continue
		}
		rawProb := spamStrength / (spamStrength + hamStrength)
		if largeSpamCorpus && rawProb > 0.5 && agg.ownerSpam == 0 && agg.baseSpam < 2 && !strings.HasPrefix(tok, "feat:") {
			continue
		}
		effectiveObs := float64(agg.baseSpam+agg.baseHam) + spamOwnerVoteWeight*float64(agg.ownerSpam+agg.ownerHam)
		prob := (spamRobinsonStrength*0.5 + effectiveObs*rawProb) / (spamRobinsonStrength + effectiveObs)
		if tok == "feat:urls_in_text_1" && prob > maxSingleURLTokenProb {
			prob = maxSingleURLTokenProb
		}
		prob = math.Max(0.005, math.Min(0.995, prob))
		extremity := math.Abs(prob - 0.5)
		if extremity < 0.05 {
			continue
		}
		candidates = append(candidates, scoredSpamToken{
			token:     tok,
			prob:      prob,
			extremity: extremity,
		})
	}
	if len(candidates) == 0 {
		if hasRawMarkupLink {
			return spamRawMarkupHoldFloor, true, nil
		}
		return 0, false, nil
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].extremity != candidates[j].extremity {
			return candidates[i].extremity > candidates[j].extremity
		}
		return candidates[i].token < candidates[j].token
	})
	candidates = selectBalancedInformativeTokens(candidates)

	tokenLogOddsSum := 0.0
	for _, c := range candidates {
		tokenLogOddsSum += math.Log(c.prob / (1.0 - c.prob))
	}
	logOdds := math.Log(spamPriorProbability/(1.0-spamPriorProbability)) +
		tokenLogOddsSum/math.Sqrt(float64(len(candidates)))

	var posterior float64
	if logOdds >= 30 {
		posterior = 1.0
	} else if logOdds <= -30 {
		posterior = 0.0
	} else {
		posterior = 1.0 / (1.0 + math.Exp(-logOdds))
	}
	if hasRawMarkupLink && posterior < spamRawMarkupHoldFloor {
		posterior = spamRawMarkupHoldFloor
	}
	return posterior, posterior >= spamSuspectedThreshold, nil
}

func selectBalancedInformativeTokens(sorted []scoredSpamToken) []scoredSpamToken {
	var strongSpam []scoredSpamToken
	for _, c := range sorted {
		if c.prob >= 0.72 && c.token != "feat:urls_in_text_1" {
			strongSpam = append(strongSpam, c)
		}
	}
	// Guard against benign-word stuffing only when >=4 confirmed spam indicators
	// co-occur; allow at most 2 opposing tokens so pasted ham paragraphs cannot
	// dilute a multi-signal spam payload, while keeping normal ranking everywhere else.
	if len(strongSpam) < 4 {
		if len(sorted) > maxInformativeTokens {
			return sorted[:maxInformativeTokens]
		}
		return sorted
	}
	selected := make([]scoredSpamToken, 0, min(len(strongSpam)+2, maxInformativeTokens))
	used := make(map[string]bool, len(strongSpam)+2)
	limitSpam := min(len(strongSpam), maxInformativeTokens-2)
	for i := 0; i < limitSpam; i++ {
		selected = append(selected, strongSpam[i])
		used[strongSpam[i].token] = true
	}
	opposingAdded := 0
	for _, c := range sorted {
		if len(selected) >= maxInformativeTokens || opposingAdded >= 2 {
			break
		}
		if !used[c.token] {
			selected = append(selected, c)
			used[c.token] = true
			if c.prob < 0.5 {
				opposingAdded++
			}
		}
	}
	return selected
}

func messageVoteKey(messageID uint) string {
	return fmt.Sprintf("msg:%d", messageID)
}

func encodeVoteTokens(tokens []string) (string, error) {
	if len(tokens) == 0 {
		return "[]", nil
	}
	encoded, err := json.Marshal(tokens)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func decodeVoteTokens(tokensJSON string) []string {
	if strings.TrimSpace(tokensJSON) == "" {
		return nil
	}
	var tokens []string
	if err := json.Unmarshal([]byte(tokensJSON), &tokens); err != nil {
		return nil
	}
	return tokens
}

func recordMessageSpamVerdictTx(tx *gorm.DB, adminUserID uint, message Message, label SpamStatus) error {
	if message.ID == 0 {
		return errors.New("message ID is required for spam training")
	}
	return recordSpamVoteTx(tx, messageVoteKey(message.ID), message.ID, adminUserID, tokenizeMessageForSpam(message), label)
}

func unlearnMessageSpamVerdictByIDTx(tx *gorm.DB, messageID uint) error {
	if messageID == 0 {
		return nil
	}
	var existing SpamTrainingVote
	lookup := tx.Where("vote_key = ?", messageVoteKey(messageID)).Limit(1).Find(&existing)
	if lookup.Error != nil {
		return lookup.Error
	}
	if lookup.RowsAffected == 0 {
		return nil
	}
	prevTokens := decodeVoteTokens(existing.TokensJSON)
	if len(prevTokens) > 0 {
		if err := unapplyTokensTx(tx, existing.AdminUserID, prevTokens, existing.Label); err != nil {
			return err
		}
	}
	return tx.Delete(&existing).Error
}

func recordSpamVoteTx(tx *gorm.DB, voteKey string, messageID uint, adminUserID uint, tokens []string, label SpamStatus) error {
	switch label {
	case SpamStatusSpam, SpamStatusHam:
	default:
		return fmt.Errorf("unsupported spam training label %q", label)
	}

	tokensJSON, err := encodeVoteTokens(tokens)
	if err != nil {
		return err
	}

	var existing SpamTrainingVote
	lookup := tx.Where("vote_key = ?", voteKey).Limit(1).Find(&existing)
	if lookup.Error != nil {
		return lookup.Error
	}
	if lookup.RowsAffected > 0 {
		if existing.Label == label && existing.AdminUserID == adminUserID && existing.TokensJSON == tokensJSON {
			return nil
		}
		prevTokens := decodeVoteTokens(existing.TokensJSON)
		if len(prevTokens) > 0 {
			if err := unapplyTokensTx(tx, existing.AdminUserID, prevTokens, existing.Label); err != nil {
				return err
			}
		}
		if err := tx.Delete(&existing).Error; err != nil {
			return err
		}
	}

	if len(tokens) > 0 {
		if err := applyTokensTx(tx, adminUserID, tokens, label); err != nil {
			return err
		}
	}

	vote := SpamTrainingVote{
		VoteKey:     voteKey,
		MessageID:   messageID,
		AdminUserID: adminUserID,
		Label:       label,
		TokensJSON:  tokensJSON,
		CreatedAt:   time.Now(),
	}
	return tx.Create(&vote).Error
}

func applyTokensTx(tx *gorm.DB, adminUserID uint, tokens []string, label SpamStatus) error {
	stat := SpamModelStat{AdminUserID: adminUserID}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&stat).Error; err != nil {
		return err
	}
	docColumn := "ham_docs"
	if label == SpamStatusSpam {
		docColumn = "spam_docs"
	}
	if err := tx.Model(&SpamModelStat{}).Where("admin_user_id = ?", adminUserID).
		UpdateColumn(docColumn, gorm.Expr(docColumn+" + 1")).Error; err != nil {
		return err
	}

	increments := make([]SpamToken, 0, len(tokens))
	for _, tok := range tokens {
		row := SpamToken{
			AdminUserID: adminUserID,
			Token:       tok,
		}
		if label == SpamStatusSpam {
			row.SpamCount = 1
		} else {
			row.HamCount = 1
		}
		increments = append(increments, row)
	}

	for start := 0; start < len(increments); start += 100 {
		batch := increments[start:min(start+100, len(increments))]
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "admin_user_id"}, {Name: "token"}},
			DoUpdates: clause.Assignments(map[string]any{
				"spam_count": gorm.Expr("spam_tokens.spam_count + excluded.spam_count"),
				"ham_count":  gorm.Expr("spam_tokens.ham_count + excluded.ham_count"),
			}),
		}).Create(&batch).Error; err != nil {
			return err
		}
	}
	return nil
}

func unapplyTokensTx(tx *gorm.DB, adminUserID uint, tokens []string, label SpamStatus) error {
	docColumn := "ham_docs"
	tokenColumn := "ham_count"
	if label == SpamStatusSpam {
		docColumn = "spam_docs"
		tokenColumn = "spam_count"
	}
	if err := tx.Model(&SpamModelStat{}).Where("admin_user_id = ?", adminUserID).
		UpdateColumn(docColumn, gorm.Expr("MAX(0, "+docColumn+" - 1)")).Error; err != nil {
		return err
	}

	for start := 0; start < len(tokens); start += 200 {
		batch := tokens[start:min(start+200, len(tokens))]
		if err := tx.Model(&SpamToken{}).Where("admin_user_id = ? AND token IN ?", adminUserID, batch).
			UpdateColumn(tokenColumn, gorm.Expr("MAX(0, "+tokenColumn+" - 1)")).Error; err != nil {
			return err
		}
		if err := tx.Where("admin_user_id = ? AND token IN ? AND spam_count <= 0 AND ham_count <= 0", adminUserID, batch).
			Delete(&SpamToken{}).Error; err != nil {
			return err
		}
	}
	return nil
}
