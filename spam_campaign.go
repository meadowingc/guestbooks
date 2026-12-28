package main

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
	"gorm.io/gorm"
)

var campaignWord = regexp.MustCompile(`\b[a-z]{3,32}\b`)

var campaignDomains = []string{
	"indianstoneinc.com",
	"qualitylinkglobal.com",
	"bydfi.com",
	"neipkollover.onrender.com",
}

func listedCampaignHost(host string) bool {
	for _, domain := range campaignDomains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

func campaignLink(text string) bool {
	if !slices.ContainsFunc(campaignDomains, func(domain string) bool { return strings.Contains(text, domain) }) {
		return false
	}
	fields := strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(`<>[]()"'`, r)
	})
	for _, field := range fields {
		if !strings.Contains(field, ".") || (strings.Contains(field, "@") && !strings.Contains(field, "://")) {
			continue
		}
		if listedCampaignHost(hostFromURLString(strings.TrimRight(field, ".,;:!?"))) {
			return true
		}
	}
	return false
}

var museName = regexp.MustCompile(`\bmuse\b|뮤즈`)
var inviteCode = regexp.MustCompile(`(?i:(\binvite(?: code)?\b|邀請碼|邀请码|초대 ?코드|davet kodu|kullanım))[ :,=-]+([a-zA-Z0-9]{6})\b`)

func museReferral(text, original string) bool {
	if !museName.MatchString(text) {
		return false
	}
	// Keep the code's case so "invite anyone" and "invite code please" aren't pitches.
	original = strings.Join(strings.Fields(stripInvisibleFormatRunes(norm.NFKC.String(original))), " ")
	for _, match := range inviteCode.FindAllStringSubmatch(original, -1) {
		label, code := strings.ToLower(match[1]), match[2]
		if label == "kullanım" && !strings.Contains(text, "muse.ai/join") {
			continue
		}
		if !strings.ContainsFunc(code, unicode.IsLetter) {
			continue
		}
		if strings.ContainsAny(code, "0123456789") || (label != "invite" && code == strings.ToUpper(code)) {
			return true
		}
	}
	return false
}

func linkOnlyFlood(text string) bool {
	// Campaign text is already normalized to single spaces.
	const minLinks = 10
	if strings.Count(text, "://") < minLinks {
		return false
	}
	count := 0
	for field := range strings.SplitSeq(text, " ") {
		u, err := url.Parse(field)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return false
		}
		count++
	}
	return count >= minLinks
}

func extremeRepetition(text string) bool {
	var last rune
	var run, marks int
	for _, r := range text {
		if r != last {
			last, run = r, 0
		}
		run++
		if unicode.IsMark(r) {
			marks++
		} else {
			marks = 0
		}
		if run >= 256 || marks >= 64 {
			return true
		}
	}
	return false
}

// Compare only the path, never the domain, query string or fragment. The
// comparison is transient: website data does not enter the training model.
func matchesSEOAnchor(name, website string) bool {
	if len(strings.Fields(name)) < 2 || website == "" {
		return false
	}
	if !strings.Contains(website, "://") {
		website = "https://" + website
	}
	u, err := url.Parse(website)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	path := normalizeLongBlastText(u.Path)
	for _, prefix := range []string{"/users/", "/user/", "/profile/", "/author/", "/in/", "/@"} {
		if strings.HasPrefix(path, prefix) {
			return false
		}
	}
	words := make(map[string]bool)
	for _, word := range campaignWord.FindAllString(normalizeLongBlastText(name), -1) {
		if !commonEnglishStopWords[word] {
			words[word] = true
		}
	}
	matches := 0
	for _, word := range campaignWord.FindAllString(path, -1) {
		if words[word] {
			delete(words, word)
			matches++
		}
	}
	return matches >= 2
}

func burstWords(database *gorm.DB, text string) (map[string]bool, error) {
	words := make(map[string]bool)
	var tokens []string
	for _, word := range campaignWord.FindAllString(stripIdentifiersAndURLs(text), -1) {
		if len(word) < 5 || commonEnglishStopWords[word] || words[word] {
			continue
		}
		switch word {
		case "signed", "signing", "stopped", "visiting", "enjoy", "enjoyed", "reading", "little", "corner", "place":
			continue
		}
		words[word] = true
		tokens = append(tokens, "word:"+word)
		if len(tokens) == 25 { // Bound the number of pairs, even for a padded submission.
			break
		}
	}
	if len(tokens) < 2 {
		return nil, nil
	}
	var ham []string
	if err := database.Model(&SpamToken{}).
		Where("admin_user_id = ? AND ham_count > 0 AND token IN ?", spamBaselineOwnerID, tokens).
		Pluck("token", &ham).Error; err != nil {
		return nil, err
	}
	for _, token := range ham {
		delete(words, strings.TrimPrefix(token, "word:"))
	}
	return words, nil
}

type campaignBooks map[uint]bool

func shouldHoldCampaign(database *gorm.DB, message Message, now time.Time) (bool, error) {
	website := ""
	if message.Website != nil {
		website = *message.Website
	}
	host := hostFromURLString(website)
	if listedCampaignHost(host) || matchesSEOAnchor(message.Name, website) {
		return true, nil
	}
	text := normalizeLongBlastText(message.Text)
	if campaignLink(text) || museReferral(text, message.Text) || linkOnlyFlood(text) || extremeRepetition(text) {
		return true, nil
	}
	length := utf8.RuneCountInString(text)
	if length >= 20 {
		flood, err := repeatedSubmission(database, message.GuestbookID, text, now)
		if err != nil || flood {
			return flood, err
		}
	}
	if length < spamBurstMinRunes {
		return false, nil
	}
	words, err := burstWords(database, text)
	if err != nil {
		return false, err
	}
	window := spamBurstWindow
	if length >= spamLongBlastMinRunes {
		window = spamLongBlastWindow
	} else if len(words) < 2 && host == "" {
		return false, nil
	}
	found, err := recentCampaign(database, message, text, host, words, now, window)
	if err == nil && !found && host != "" {
		found, err = recurringCampaignHost(database, message, host, now)
	}
	if err != nil || !found {
		return false, err
	}
	// Only look up the target owner's exception when a rule actually fired.
	var approved []string
	if err := database.Model(&Message{}).
		Where("guestbook_id = ? AND parent_message_id IS NULL AND spam_status = ?", message.GuestbookID, SpamStatusHam).
		Pluck("text", &approved).Error; err != nil {
		return false, err
	}
	for _, body := range approved {
		if normalizeLongBlastText(body) == text {
			return false, nil
		}
	}
	return true, nil
}

func repeatedSubmission(database *gorm.DB, bookID uint, text string, now time.Time) (bool, error) {
	// The guestbook index also orders by row ID. Bound work even for busy books.
	var recent []Message
	err := database.Raw(`SELECT text, spam_status FROM (
			SELECT text, spam_status, parent_message_id, created_at, deleted_at
			FROM messages INDEXED BY idx_messages_guestbook_id
			WHERE guestbook_id = ? ORDER BY id DESC LIMIT 10
		) WHERE parent_message_id IS NULL AND created_at BETWEEN ? AND ?
		AND (deleted_at IS NULL OR spam_status = ?)`,
		bookID, now.Add(-10*time.Minute), now, SpamStatusSpam).Scan(&recent).Error
	if err != nil {
		return false, err
	}
	copies := 0
	for _, prior := range recent {
		if normalizeLongBlastText(prior.Text) == text {
			if prior.SpamStatus == SpamStatusHam {
				return false, nil
			}
			copies++
		}
	}
	return copies >= 3, nil
}

func recurringCampaignHost(database *gorm.DB, message Message, host string, now time.Time) (bool, error) {
	// Check only recent high-scoring links. Parse actual hosts, not substrings
	// in paths or queries, and never persist a separate list of visitor hosts.
	rows, err := database.Raw(`SELECT guestbook_id, name, website FROM (
			SELECT guestbook_id, name, website, spam_score, spam_status, deleted_at, text
			FROM messages INDEXED BY idx_flagged_links_created_at
			WHERE parent_message_id IS NULL AND website IS NOT NULL AND spam_status IN ('spam','suspected')
			AND created_at BETWEEN ? AND ? ORDER BY created_at DESC LIMIT 512
		) WHERE spam_score >= ? AND guestbook_id != ? AND (deleted_at IS NULL OR spam_status = 'spam')
		AND instr(lower(website), ?) > 0 AND length(text) >= ?`,
		now.Add(-7*24*time.Hour), now, spamSuspectedThreshold, message.GuestbookID, host, spamBurstMinRunes).Rows()
	if err != nil {
		return false, err
	}
	defer rows.Close()
	books := campaignBooks{}
	differentNames := false
	for rows.Next() {
		var book uint
		var name, website string
		if err := rows.Scan(&book, &name, &website); err != nil {
			return false, err
		}
		if hostFromURLString(website) != host {
			continue
		}
		books[book] = true
		differentNames = differentNames || !strings.EqualFold(message.Name, name)
		if differentNames && len(books) >= spamBurstMinGuestbooks {
			return true, nil
		}
	}
	return false, rows.Err()
}

func recentCampaign(database *gorm.DB, message Message, text, host string, words map[string]bool, now time.Time, window time.Duration) (bool, error) {
	// SQLite otherwise prefers the parent index, scanning every root message.
	// Stream newest first and stop once we have enough distinct guestbooks.
	rows, err := database.Raw(`SELECT guestbook_id, created_at, name, website, text
		FROM messages INDEXED BY idx_messages_created_at
		WHERE created_at BETWEEN ? AND ? AND guestbook_id != ? AND parent_message_id IS NULL
		AND (deleted_at IS NULL OR spam_status = ?) AND spam_status != ?
		ORDER BY created_at DESC`, now.Add(-window), now, message.GuestbookID, SpamStatusSpam, SpamStatusHam).Rows()
	if err != nil {
		return false, err
	}
	defer rows.Close()
	exact, sites := campaignBooks{}, campaignBooks{}
	pairs := make(map[[2]string]campaignBooks)
	differentNames := false
	cutoff := now.Add(-spamBurstWindow)
	for rows.Next() {
		var prior Message
		if err := rows.Scan(&prior.GuestbookID, &prior.CreatedAt, &prior.Name, &prior.Website, &prior.Text); err != nil {
			return false, err
		}
		other := normalizeLongBlastText(prior.Text)
		if window == spamLongBlastWindow && other == text {
			exact[prior.GuestbookID] = true
			if len(exact)+1 >= spamLongBlastMinGuestbooks {
				return true, nil
			}
		}
		if prior.CreatedAt.Before(cutoff) || utf8.RuneCountInString(other) < spamBurstMinRunes {
			continue
		}
		if host != "" && prior.Website != nil && hostFromURLString(*prior.Website) == host {
			sites[prior.GuestbookID] = true
			differentNames = differentNames || !strings.EqualFold(prior.Name, message.Name)
			if differentNames && len(sites)+1 >= spamBurstMinGuestbooks {
				return true, nil
			}
		}
		if len(words) >= 2 && repeatedPair(other, words, prior.GuestbookID, pairs) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func repeatedPair(text string, words map[string]bool, book uint, pairs map[[2]string]campaignBooks) bool {
	// Most unrelated posts share no words. Avoid parsing URLs and tokenizing
	// every previous message on the SQLite write path.
	hits := 0
	for word := range words {
		if strings.Contains(text, word) {
			hits++
			if hits == 2 {
				break
			}
		}
	}
	if hits < 2 {
		return false
	}
	var common []string
	for _, word := range campaignWord.FindAllString(stripIdentifiersAndURLs(text), -1) {
		if words[word] {
			common = append(common, word)
		}
	}
	slices.Sort(common)
	common = slices.Compact(common)
	for i, first := range common {
		for _, second := range common[i+1:] {
			key := [2]string{first, second}
			if pairs[key] == nil {
				pairs[key] = campaignBooks{}
			}
			pairs[key][book] = true
			if len(pairs[key])+1 >= spamBurstMinGuestbooks {
				return true
			}
		}
	}
	return false
}
