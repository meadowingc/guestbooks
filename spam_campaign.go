package main

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"
)

var campaignWord = regexp.MustCompile(`\b[a-z]{3,32}\b`)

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
	if matchesSEOAnchor(message.Name, website) {
		return true, nil
	}
	text := normalizeLongBlastText(message.Text)
	length := utf8.RuneCountInString(text)
	if length < spamBurstMinRunes {
		return false, nil
	}
	words, err := burstWords(database, text)
	if err != nil {
		return false, err
	}
	host := hostFromURLString(website)
	window := spamBurstWindow
	if length >= spamLongBlastMinRunes {
		window = spamLongBlastWindow
	} else if len(words) < 2 && host == "" {
		return false, nil
	}
	found, err := recentCampaign(database, message, text, host, words, now, window)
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
