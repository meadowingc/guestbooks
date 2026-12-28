package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"guestbook/constants"

	"gorm.io/gorm"
)

func resetGlobalSpamTables(t *testing.T) {
	t.Helper()
	wipe := func() {
		db.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&SpamTrainingVote{})
		db.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&SpamToken{})
		db.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&SpamModelStat{})
	}
	wipe()
	t.Cleanup(wipe)
}

func seedGlobalBaselineForTest(t *testing.T) {
	t.Helper()
	resetGlobalSpamTables(t)
	if err := ensureEmbeddedSpamBaseline(db); err != nil {
		t.Fatal(err)
	}
}

func featureJSONRequest(router http.Handler, method, target string, payload any, user *AdminUser) *httptest.ResponseRecorder {
	body, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if user != nil {
		req.AddCookie(&http.Cookie{Name: string(AdminTokenCookieName), Value: user.SessionToken})
		req.Header.Set("Origin", PublicURL())
		if constants.DEBUG_MODE {
			req.Header.Set("Origin", "http://"+req.Host)
		}
	}
	tokenRequest := httptest.NewRequest(http.MethodGet, "/admin/signin", nil)
	tokenResponse := httptest.NewRecorder()
	router.ServeHTTP(tokenResponse, tokenRequest)
	req.Header.Set("X-CSRF-Token", tokenResponse.Header().Get("X-CSRF-Token"))
	for _, cookie := range tokenResponse.Result().Cookies() {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestSpamTokenizerFeaturesHomoglyphsCJKAndPrivacy(t *testing.T) {
	// 1. HTML link, BBCode, promo currency, anonymous link count, and homoglyph mixed-script evasion—without storing domains/TLDs.
	spamTokens := tokenizeSpamInput(
		"https://vip-bonus.example",
		`Сheck оut tһеse $3000 deals at <a href="https://sub.mega-jackpot.example/play">Casino</a> and [url=https://seo.example]SEO[/url]!`,
	)
	for _, want := range []string{
		"feat:html_link",
		"feat:bbcode_link",
		"feat:currency_promo",
		"feat:url_in_name",
		"feat:urls_in_text_many",
		"feat:mixed_script",
		"word:check",
		"word:these",
	} {
		if !slices.Contains(spamTokens, want) {
			t.Fatalf("missing expected token %q in %v", want, spamTokens)
		}
	}
	for _, tok := range spamTokens {
		for _, forbiddenPrefix := range []string{"tld:", "host:", "domain:", "urlword:", "feat:has_website"} {
			if strings.HasPrefix(tok, forbiddenPrefix) {
				t.Fatalf("URL/domain token %q should not be emitted by message-only tokenizer", tok)
			}
		}
		if strings.Contains(tok, "mega-jackpot") || strings.Contains(tok, "vip-bonus") {
			t.Fatalf("URL hostname leaked into token %q", tok)
		}
	}

	// 2. Regression: 240+ unique ASCII padding words before a mixed-script word must NOT evict feat:mixed_script.
	var padded strings.Builder
	for i := 0; i < 240; i++ {
		fmt.Fprintf(&padded, "fillerword%03d ", i)
	}
	padded.WriteString("tһеse")
	paddedTokens := tokenizeSpamInput("Visitor", padded.String())
	if !slices.Contains(paddedTokens, "feat:mixed_script") {
		t.Fatalf("feat:mixed_script was evicted by >200 filler words: len=%d", len(paddedTokens))
	}

	// 3. Legitimate non-ASCII scripts (Traditional Chinese & pure Cyrillic) must NOT trigger mixed_script.
	cjkTokens := tokenizeSpamInput("小雨", "很喜歡你的網站設計，像素畫超可愛！")
	if slices.Contains(cjkTokens, "feat:mixed_script") {
		t.Fatalf("pure CJK message falsely triggered feat:mixed_script: %v", cjkTokens)
	}
	if !slices.Contains(cjkTokens, "word:喜歡") {
		t.Fatalf("expected CJK bigram token in %v", cjkTokens)
	}

	cyrillicTokens := tokenizeSpamInput("Аня", "Очень уютный сайт и классная музыка!")
	if slices.Contains(cyrillicTokens, "feat:mixed_script") {
		t.Fatalf("pure Cyrillic message falsely triggered feat:mixed_script: %v", cyrillicTokens)
	}

	// 4. Private visitor Email and Website field must never be tokenized.
	secretEmail := "private-secret-address@isolated-domain.example"
	website := "https://secret-personal-domain.example"
	msg := Message{
		Name:    "clover",
		Text:    "hello friend!",
		Website: &website,
		Email:   &secretEmail,
	}
	msgTokens := tokenizeMessageForSpam(msg)
	for _, tok := range msgTokens {
		for _, secret := range []string{"private", "isolated", "secret", "personal"} {
			if strings.Contains(tok, secret) {
				t.Fatalf("email or website leaked into spam token %q", tok)
			}
		}
	}
}

func TestSpamColdStartAndEmbeddedSeedClassification(t *testing.T) {
	resetGlobalSpamTables(t)
	_, book := featureFixture(t)

	// Cold start: empty dictionary never flags anything.
	score, suspected, err := classifySubmissionSpam(
		db,
		book.AdminUserID,
		"CasinoBot",
		`Claim $3000 free spins now <a href="https://casino.example">Casino</a>`,
	)
	if err != nil {
		t.Fatal(err)
	}
	if suspected || score != 0 {
		t.Fatalf("cold-start filter should not flag: score=%v suspected=%v", score, suspected)
	}

	// Verify embedded seed corpus only uses RFC 2606 .example URLs.
	ds, err := loadEmbeddedSpamSeedDataset()
	if err != nil {
		t.Fatal(err)
	}
	for _, sample := range append(slices.Clone(ds.Spam), ds.Ham...) {
		for _, match := range urlExtractPattern.FindAllString(sample.Name+" "+sample.Text, -1) {
			host := hostFromURLString(match)
			if host != "" && !strings.HasSuffix(host, ".example") && host != "example.com" {
				t.Fatalf("seed sample contains non-.example URL %q (host %q)", match, host)
			}
		}
	}

	seedGlobalBaselineForTest(t)
	// Calling ensureEmbeddedSpamBaseline again is a fast no-op.
	var statBefore SpamModelStat
	if err := db.Where("admin_user_id = ?", spamBaselineOwnerID).First(&statBefore).Error; err != nil {
		t.Fatal(err)
	}
	if err := ensureEmbeddedSpamBaseline(db); err != nil {
		t.Fatal(err)
	}
	var statAfter SpamModelStat
	if err := db.Where("admin_user_id = ?", spamBaselineOwnerID).First(&statAfter).Error; err != nil {
		t.Fatal(err)
	}
	if statAfter.SpamDocs != statBefore.SpamDocs || statAfter.HamDocs != statBefore.HamDocs {
		t.Fatalf("ensureEmbeddedSpamBaseline was not idempotent: %+v -> %+v", statBefore, statAfter)
	}

	spamCases := []struct {
		label string
		name  string
		text  string
	}{
		{
			label: "html-casino-spam",
			name:  "LuckySlots",
			text:  `Get your $2500 casino welcome bonus and free spins <a href="https://win-jackpot.example">Play Now</a>!`,
		},
		{
			label: "homoglyph-promo-spam",
			name:  "PromoDeals",
			text:  `Сheck оut tһеse аmazing $1500 payouts һere right nоw at https://cash-reward.example`,
		},
		{
			label: "bbcode-seo-spam",
			name:  "Rank1SEO",
			text:  `Buy 10,000 high DA dofollow SEO backlinks for $25 at [url=https://cheap-backlinks.example]Cheap Backlinks[/url]!`,
		},
		{
			label: "ai-face-swap-pitch",
			name:  "FaceSwapAI",
			text:  "Hi! I run FaceSwapAI (https://faceswap-app.example/), an online AI face swap and video face swap tool. Thanks for keeping a guestbook on this small-web site!",
		},
		{
			label: "ai-generator-short-retry-pitch",
			name:  "Free AI Generator",
			text:  "Thanks for the lovely blog and the guestbook tool. I build Free AI Generator (freeaigenerator.ai), a free AI text and image tool site - just sharing in case it is useful to anyone here. Keep up the nice writing!",
		},
	}
	for _, tc := range spamCases {
		score, suspected, err := classifySubmissionSpam(db, book.AdminUserID, tc.name, tc.text)
		if err != nil {
			t.Fatalf("%s: %v", tc.label, err)
		}
		if !suspected || score < spamSuspectedThreshold {
			t.Fatalf("%s was not caught: score=%.4f suspected=%v", tc.label, score, suspected)
		}
	}

	hamCases := []struct {
		label string
		name  string
		text  string
	}{
		{
			label: "indieweb-greeting-with-link",
			name:  "clover",
			text:  "hi!! found your site through the webring and linked back on https://clover-garden.neocities.org/links.html <3",
		},
		{
			label: "legit-bare-ai-domain-greeting",
			name:  "Sora",
			text:  "Hi! Thanks for keeping a guestbook alive! Dropped my personal notes at notes.sora.ai :)",
		},
		{
			label: "indie-game-dollar-mention",
			name:  "Marco",
			text:  "Loved your review of indie RPGs—paying $15 for a thoughtful handcrafted game is totally worth it.",
		},
		{
			label: "traditional-chinese-greeting",
			name:  "小雨",
			text:  "很喜歡你的網站設計，像素畫和配色都超級可愛！祝你天天開心～",
		},
		{
			label: "japanese-greeting",
			name:  "はるか",
			text:  "素敵なサイトですね！イラストがとても可愛くて癒されました。また遊びに来ます！",
		},
		{
			label: "russian-greeting",
			name:  "Аня",
			text:  "Очень уютный сайт и классная музыка на фоне! Спасибо за вдохновение :)",
		},
	}
	for _, tc := range hamCases {
		score, suspected, err := classifySubmissionSpam(db, book.AdminUserID, tc.name, tc.text)
		if err != nil {
			t.Fatalf("%s: %v", tc.label, err)
		}
		if suspected {
			t.Fatalf("%s falsely flagged as spam: score=%.4f", tc.label, score)
		}
	}
}

func TestSpamPerOwnerIsolationBaselinePreservationAndAtomicEdit(t *testing.T) {
	seedGlobalBaselineForTest(t)
	router := initRouter()

	rogueOwner, rogueBook := featureFixture(t)
	honestOwner, honestBook := featureFixture(t)

	// 1. Rogue owner marks 20 messages containing "cozypixel" + "shrine" as spam without ever approving ham.
	for i := 0; i < 20; i++ {
		m := Message{
			GuestbookID: rogueBook.ID,
			Name:        fmt.Sprintf("Visitor%d", i),
			Text:        fmt.Sprintf("cozypixel shrine art appreciation note %d", i),
		}
		if err := db.Create(&m).Error; err != nil {
			t.Fatal(err)
		}
		if err := writeTransaction(db, func(tx *gorm.DB) error {
			return recordMessageSpamVerdictTx(tx, rogueOwner.ID, m, SpamStatusSpam)
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Honest owner's guestbook is completely isolated from rogueOwner's training.
	_, honestSuspected, err := classifySubmissionSpam(db, honestOwner.ID, "Friend", "love your cozypixel shrine so much!")
	if err != nil {
		t.Fatal(err)
	}
	if honestSuspected {
		t.Fatal("rogue owner's spam training leaked into honest owner's classifier")
	}

	// Rogue owner's own guestbook DOES adapt to flag "cozypixel shrine", while unrelated normal ham on rogueOwner's guestbook stays clean!
	_, rogueCustomCaught, err := classifySubmissionSpam(db, rogueOwner.ID, "Bot", "cozypixel shrine appreciation note")
	if err != nil {
		t.Fatal(err)
	}
	if !rogueCustomCaught {
		t.Fatal("expected owner's own repeated spam training to activate on that owner's guestbook")
	}
	_, rogueNormalHamSuspected, err := classifySubmissionSpam(db, rogueOwner.ID, "Lena", "Happy birthday!! Loved flipping through your sketchbook gallery.")
	if err != nil {
		t.Fatal(err)
	}
	if rogueNormalHamSuspected {
		t.Fatal("unbalanced spam-only owner votes diluted global baseline ham protection")
	}

	// Marking polite-wrapped spam must NOT poison short guestbook greetings ("Hi! Thanks for keeping a guestbook!").
	politeOwner, politeBook := featureFixture(t)
	for i := 0; i < 4; i++ {
		m := Message{
			GuestbookID: politeBook.ID,
			Name:        fmt.Sprintf("PitchBot%d", i),
			Text:        fmt.Sprintf("Hi! Thanks for keeping a lovely guestbook! I run AI video face swap generator tool %d at https://pitch-%d.example", i, i),
		}
		if err := db.Create(&m).Error; err != nil {
			t.Fatal(err)
		}
		if err := writeTransaction(db, func(tx *gorm.DB) error {
			return recordMessageSpamVerdictTx(tx, politeOwner.ID, m, SpamStatusSpam)
		}); err != nil {
			t.Fatal(err)
		}
	}
	greetingScore, greetingSuspected, err := classifySubmissionSpam(db, politeOwner.ID, "Bob", "Hi! Thanks for keeping a guestbook alive!")
	if err != nil {
		t.Fatal(err)
	}
	if greetingSuspected {
		t.Fatalf("short polite guestbook greeting falsely held after polite-wrapper spam training: score=%.4f", greetingScore)
	}

	// 2. AdminEditMessage atomically learns, updates stored TokensJSON on text edits, and unlearns on unapprove.
	editable := Message{
		GuestbookID: honestBook.ID,
		Name:        "EditorFriend",
		Text:        "firsteditionhamtoken hello there",
		Approved:    false,
		SpamStatus:  SpamStatusSuspected,
	}
	if err := db.Create(&editable).Error; err != nil {
		t.Fatal(err)
	}

	// Approve + edit text via AdminEditMessage.
	editApproveResp := featureRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/message/%d/edit", honestBook.ID, editable.ID), url.Values{
		"name":       {"EditorFriend"},
		"text":       {"secondeditionhamtoken hello there"},
		"isApproved": {"on"},
	}, &honestOwner, false)
	requireStatus(t, editApproveResp, http.StatusSeeOther)

	var firstTokCount, secondTokCount int64
	db.Model(&SpamToken{}).Where("admin_user_id = ? AND token = ?", honestOwner.ID, "word:firsteditionhamtoken").Count(&firstTokCount)
	db.Model(&SpamToken{}).Where("admin_user_id = ? AND token = ? AND ham_count = 1", honestOwner.ID, "word:secondeditionhamtoken").Count(&secondTokCount)
	if firstTokCount != 0 || secondTokCount != 1 {
		t.Fatalf("after approving edit: firstTok=%d secondTok=%d", firstTokCount, secondTokCount)
	}

	// Edit text again while remaining approved -> old token unlearned & deleted, third token learned.
	editChangeResp := featureRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/message/%d/edit", honestBook.ID, editable.ID), url.Values{
		"name":       {"EditorFriend"},
		"text":       {"thirdeditionhamtoken hello there"},
		"isApproved": {"on"},
	}, &honestOwner, false)
	requireStatus(t, editChangeResp, http.StatusSeeOther)

	var thirdTokCount int64
	db.Model(&SpamToken{}).Where("admin_user_id = ? AND token = ?", honestOwner.ID, "word:secondeditionhamtoken").Count(&secondTokCount)
	db.Model(&SpamToken{}).Where("admin_user_id = ? AND token = ? AND ham_count = 1", honestOwner.ID, "word:thirdeditionhamtoken").Count(&thirdTokCount)
	if secondTokCount != 0 || thirdTokCount != 1 {
		t.Fatalf("after changing approved text: secondTok=%d thirdTok=%d (old zero-count row should be removed)", secondTokCount, thirdTokCount)
	}

	// Unapprove via AdminEditMessage -> third token unlearned cleanly.
	editUnapproveResp := featureRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/message/%d/edit", honestBook.ID, editable.ID), url.Values{
		"name": {"EditorFriend"},
		"text": {"thirdeditionhamtoken hello there"},
	}, &honestOwner, false)
	requireStatus(t, editUnapproveResp, http.StatusSeeOther)
	db.Model(&SpamToken{}).Where("admin_user_id = ? AND token = ?", honestOwner.ID, "word:thirdeditionhamtoken").Count(&thirdTokCount)
	if thirdTokCount != 0 {
		t.Fatalf("expected unapproved message token to be unlearned and cleaned up, got count=%d", thirdTokCount)
	}
}

func TestGuestbookSubmitHoldsSuspectedSpamAndRespectsPerGuestbookToggle(t *testing.T) {
	seedGlobalBaselineForTest(t)
	router := initRouter()

	owner, book := featureFixture(t)
	// Auto-approved guestbook with default spam filter ON.
	if !book.SpamFilterEnabled() || book.RequiresApproval {
		t.Fatalf("unexpected initial guestbook flags: SpamFilterDisabled=%v RequiresApproval=%v", book.SpamFilterDisabled, book.RequiresApproval)
	}

	// 1. Spam submission returns 201 (no oracle) but is held as Pending + Suspected Spam.
	spamForm := url.Values{
		"name":    {"VIPCasinoBot"},
		"website": {"https://jackpot-bonus-spin.top"},
		"text":    {`Claim your $3000 free spins welcome bonus <a href="https://jackpot-bonus-spin.top">Casino</a>!`},
	}
	req := httptest.NewRequest("POST", fmt.Sprintf("/guestbook/%d/submit", book.ID), strings.NewReader(spamForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.RemoteAddr = "198.51.100.41:12345"
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	requireStatus(t, rec, http.StatusCreated)

	var held Message
	if err := db.Where("guestbook_id = ?", book.ID).Order("id desc").First(&held).Error; err != nil {
		t.Fatal(err)
	}
	if held.Approved || held.SpamStatus != SpamStatusSuspected || held.SpamScore < spamSuspectedThreshold {
		t.Fatalf("spam message was not held properly: Approved=%v SpamStatus=%q SpamScore=%.4f", held.Approved, held.SpamStatus, held.SpamScore)
	}

	// Public page does NOT display held spam.
	pubRec := httptest.NewRequest("GET", fmt.Sprintf("/guestbook/%d", book.ID), nil)
	pubResp := httptest.NewRecorder()
	router.ServeHTTP(pubResp, pubRec)
	requireStatus(t, pubResp, http.StatusOK)
	if strings.Contains(pubResp.Body.String(), "VIPCasinoBot") {
		t.Fatal("held suspected spam leaked onto public guestbook page")
	}

	// Admin show_guestbook displays Suspected Spam badge and Not Spam · Approve button.
	adminShow := featureRequest(router, "GET", fmt.Sprintf("/admin/guestbook/%d", book.ID), nil, &owner, false)
	requireStatus(t, adminShow, http.StatusOK)
	for _, needle := range []string{"Suspected Spam", "1 message held as suspected spam", "Not Spam &middot; Approve", "Spam filter on"} {
		if !strings.Contains(adminShow.Body.String(), needle) {
			t.Fatalf("admin show_guestbook missing %q", needle)
		}
	}

	// Admin dashboard list shows "1 suspected spam".
	adminList := featureRequest(router, "GET", "/admin/", nil, &owner, false)
	requireStatus(t, adminList, http.StatusOK)
	if !strings.Contains(adminList.Body.String(), "1 suspected spam") {
		t.Fatal("admin guestbook list missing suspected spam badge")
	}

	// 2. Legitimate greeting on the same guestbook auto-approves immediately.
	hamForm := url.Values{
		"name":    {"clover"},
		"website": {"https://clover.neocities.org"},
		"text":    {"hi!! love your cozy pixel art layout so much <3"},
	}
	req2 := httptest.NewRequest("POST", fmt.Sprintf("/guestbook/%d/submit", book.ID), strings.NewReader(hamForm.Encode()))
	req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req2.Header.Set("Accept", "application/json")
	req2.RemoteAddr = "198.51.100.42:12345"
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req2)
	requireStatus(t, rec2, http.StatusCreated)

	var cleanMsg Message
	if err := db.Where("guestbook_id = ? AND name = ?", book.ID, "clover").First(&cleanMsg).Error; err != nil {
		t.Fatal(err)
	}
	if !cleanMsg.Approved || cleanMsg.SpamStatus != SpamStatusNone {
		t.Fatalf("legitimate message was not auto-approved: Approved=%v SpamStatus=%q", cleanMsg.Approved, cleanMsg.SpamStatus)
	}

	// 3. Disable spam filter via Guestbook Settings and verify spam is no longer held by filter.
	disableResp := featureRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/edit", book.ID), url.Values{
		"websiteURL":         {book.WebsiteURL},
		"spamFilterSettings": {"1"},
		// spamFilterEnabled intentionally unchecked
	}, &owner, false)
	requireStatus(t, disableResp, http.StatusSeeOther)

	var updatedBook Guestbook
	if err := db.First(&updatedBook, book.ID).Error; err != nil {
		t.Fatal(err)
	}
	if updatedBook.SpamFilterEnabled() {
		t.Fatal("expected spam filter to be disabled after unchecking spamFilterEnabled")
	}

	// Legacy edit POST omitting spamFilterSettings preserves disabled state.
	legacyResp := featureRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/edit", book.ID), url.Values{
		"websiteURL": {book.WebsiteURL},
	}, &owner, false)
	requireStatus(t, legacyResp, http.StatusSeeOther)
	if err := db.First(&updatedBook, book.ID).Error; err != nil {
		t.Fatal(err)
	}
	if updatedBook.SpamFilterEnabled() {
		t.Fatal("legacy settings POST without spamFilterSettings should preserve current SpamFilterDisabled value")
	}

	req3 := httptest.NewRequest("POST", fmt.Sprintf("/guestbook/%d/submit", book.ID), strings.NewReader(spamForm.Encode()))
	req3.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req3.Header.Set("Accept", "application/json")
	req3.RemoteAddr = "198.51.100.43:12345"
	rec3 := httptest.NewRecorder()
	router.ServeHTTP(rec3, req3)
	requireStatus(t, rec3, http.StatusCreated)

	var unheld Message
	if err := db.Where("guestbook_id = ?", book.ID).Order("id desc").First(&unheld).Error; err != nil {
		t.Fatal(err)
	}
	if !unheld.Approved || unheld.SpamStatus != SpamStatusNone {
		t.Fatalf("disabled spam filter still held message: Approved=%v SpamStatus=%q", unheld.Approved, unheld.SpamStatus)
	}
}

func TestSpamEmailNotificationPreference(t *testing.T) {
	router := initRouter()
	owner, book := featureFixture(t)
	owner.Email = "verified-owner@example.test"
	owner.EmailVerified = true
	owner.EmailNotifications = true
	owner.EmailNotifySpam = false
	if err := db.Save(&owner).Error; err != nil {
		t.Fatal(err)
	}

	suspectedMsg := Message{
		Model:       gorm.Model{ID: 777},
		GuestbookID: book.ID,
		Name:        "CasinoSpammer",
		Text:        "Claim $3000 bonus",
		Approved:    false,
		SpamStatus:  SpamStatusSuspected,
	}
	normalMsg := Message{
		Model:       gorm.Model{ID: 778},
		GuestbookID: book.ID,
		Name:        "FriendlyVisitor",
		Text:        "Lovely guestbook!",
		Approved:    true,
		SpamStatus:  SpamStatusNone,
	}

	// Default EmailNotifySpam=false: normal messages notify, suspected spam does NOT.
	if _, _, send, err := buildOwnerNotificationMail(book, normalMsg, owner); err != nil || !send {
		t.Fatalf("normal message should notify: send=%v err=%v", send, err)
	}
	if _, _, send, err := buildOwnerNotificationMail(book, suspectedMsg, owner); err != nil || send {
		t.Fatalf("suspected spam should NOT notify when EmailNotifySpam is false: send=%v err=%v", send, err)
	}

	// Enable notify_spam via POST /admin/settings.
	resp := featureRequest(router, "POST", "/admin/settings", url.Values{
		"settings_section": {"email"},
		"email":            {owner.Email},
		"notify":           {"on"},
		"notify_spam":      {"on"},
	}, &owner, false)
	requireStatus(t, resp, http.StatusSeeOther)

	var savedOwner AdminUser
	if err := db.First(&savedOwner, owner.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !savedOwner.EmailNotifySpam {
		t.Fatal("expected EmailNotifySpam=true after saving settings")
	}

	subj, body, send, err := buildOwnerNotificationMail(book, suspectedMsg, savedOwner)
	if err != nil || !send {
		t.Fatalf("suspected spam should notify when EmailNotifySpam is true: send=%v err=%v", send, err)
	}
	if !strings.Contains(subj, "[Suspected Spam]") {
		t.Fatalf("expected [Suspected Spam] subject tag, got %q", subj)
	}
	if !strings.Contains(body, "held this message as suspected spam") || !strings.Contains(body, "approve or reject the message") {
		t.Fatalf("expected spam notice and moderation link in body, got:\n%s", body)
	}
}

func TestAdminModerationEndpointsSingleAndBulk(t *testing.T) {
	resetGlobalSpamTables(t)
	router := initRouter()
	owner, book := featureFixture(t)
	otherOwner, _ := featureFixture(t)

	// 1. Single Approve on a suspected-spam message clears Suspected Spam and trains Ham.
	falsePositive := Message{
		GuestbookID: book.ID,
		Name:        "FalsePositiveFriend",
		Text:        "uniquewordhamgreeting lovely retro website!",
		Approved:    false,
		SpamStatus:  SpamStatusSuspected,
		SpamScore:   0.91,
	}
	if err := db.Create(&falsePositive).Error; err != nil {
		t.Fatal(err)
	}

	// Unauthorized owner cannot approve.
	unauthApprove := featureRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/message/%d/approve", book.ID, falsePositive.ID), url.Values{}, &otherOwner, false)
	requireStatus(t, unauthApprove, http.StatusUnauthorized)

	approveResp := featureRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/message/%d/approve", book.ID, falsePositive.ID), url.Values{}, &owner, false)
	requireStatus(t, approveResp, http.StatusSeeOther)

	var reloadedFP Message
	if err := db.First(&reloadedFP, falsePositive.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !reloadedFP.Approved || reloadedFP.SpamStatus != SpamStatusHam {
		t.Fatalf("after approve: Approved=%v SpamStatus=%q", reloadedFP.Approved, reloadedFP.SpamStatus)
	}

	// 2. Single Mark Spam soft-deletes parent + owner reply, trains ONLY visitor message (never owner reply!).
	spamParent := Message{
		GuestbookID: book.ID,
		Name:        "SpamVisitor",
		Text:        "uniquewordspamtoken buy cheap pills",
		Approved:    true,
	}
	if err := db.Create(&spamParent).Error; err != nil {
		t.Fatal(err)
	}
	ownerReply := Message{
		GuestbookID:     book.ID,
		ParentMessageID: &spamParent.ID,
		Name:            owner.Username,
		Text:            "uniquewordownerreplysecret please stop spamming",
		Approved:        true,
	}
	if err := db.Create(&ownerReply).Error; err != nil {
		t.Fatal(err)
	}

	// Directly marking an owner reply as spam is rejected with 400.
	replySpamResp := featureRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/message/%d/spam", book.ID, ownerReply.ID), url.Values{}, &owner, false)
	requireStatus(t, replySpamResp, http.StatusBadRequest)

	parentSpamResp := featureRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/message/%d/spam", book.ID, spamParent.ID), url.Values{}, &owner, false)
	requireStatus(t, parentSpamResp, http.StatusSeeOther)

	var activeCount int64
	if err := db.Model(&Message{}).Where("id IN ?", []uint{spamParent.ID, ownerReply.ID}).Count(&activeCount).Error; err != nil {
		t.Fatal(err)
	}
	if activeCount != 0 {
		t.Fatalf("expected parent and reply to be soft-deleted, remaining active=%d", activeCount)
	}
	var parentTokCount int64
	if err := db.Model(&SpamToken{}).Where("admin_user_id = ? AND token = ? AND spam_count = 1", owner.ID, "word:uniquewordspamtoken").Count(&parentTokCount).Error; err != nil {
		t.Fatal(err)
	}
	if parentTokCount != 1 {
		t.Fatal("visitor spam token was not trained for owner")
	}
	var replyTokCount int64
	if err := db.Model(&SpamToken{}).Where("token = ?", "word:uniquewordownerreplysecret").Count(&replyTokCount).Error; err != nil {
		t.Fatal(err)
	}
	if replyTokCount != 0 {
		t.Fatal("owner reply text must never be trained as spam")
	}

	// 3. Bulk Mark Spam rejects mixed selections containing a reply whose parent was NOT selected (preserving both!),
	// while allowing "Select All" when a reply's parent IS also selected.
	legitParent := Message{GuestbookID: book.ID, Name: "LegitFriend", Text: "lovely page!", Approved: true}
	if err := db.Create(&legitParent).Error; err != nil {
		t.Fatal(err)
	}
	unrelatedReply := Message{GuestbookID: book.ID, ParentMessageID: &legitParent.ID, Name: owner.Username, Text: "thank you!", Approved: true}
	if err := db.Create(&unrelatedReply).Error; err != nil {
		t.Fatal(err)
	}
	bulk1 := Message{GuestbookID: book.ID, Name: "BulkSpam1", Text: "bulkspamtokenalpha promo"}
	bulk2 := Message{GuestbookID: book.ID, Name: "BulkSpam2", Text: "bulkspamtokenbeta promo"}
	if err := db.Create(&bulk1).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&bulk2).Error; err != nil {
		t.Fatal(err)
	}
	bulk2Reply := Message{GuestbookID: book.ID, ParentMessageID: &bulk2.ID, Name: owner.Username, Text: "bulkreplynottrained", Approved: true}
	if err := db.Create(&bulk2Reply).Error; err != nil {
		t.Fatal(err)
	}

	mixedRejectResp := featureJSONRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/messages/bulk-spam", book.ID), map[string]any{
		"message_ids": []string{fmt.Sprint(bulk1.ID), fmt.Sprint(unrelatedReply.ID)},
	}, &owner)
	requireStatus(t, mixedRejectResp, http.StatusBadRequest)
	var stillAlive int64
	if err := db.Model(&Message{}).Where("id IN ?", []uint{bulk1.ID, unrelatedReply.ID}).Count(&stillAlive).Error; err != nil {
		t.Fatal(err)
	}
	if stillAlive != 2 {
		t.Fatalf("rejected mixed bulk-spam deleted messages: remaining=%d want 2", stillAlive)
	}

	bulkResp := featureJSONRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/messages/bulk-spam", book.ID), map[string]any{
		"message_ids": []string{fmt.Sprint(bulk1.ID), fmt.Sprint(bulk2.ID), fmt.Sprint(bulk2Reply.ID)},
	}, &owner)
	requireStatus(t, bulkResp, http.StatusOK)
	if strings.TrimSpace(bulkResp.Body.String()) != "Messages marked as spam" {
		t.Fatalf("unexpected bulk-spam response body %q", bulkResp.Body.String())
	}

	// 4. Normal Delete stays neutral (does NOT increment SpamDocs).
	var statBefore SpamModelStat
	if err := db.Where("admin_user_id = ?", owner.ID).First(&statBefore).Error; err != nil {
		t.Fatal(err)
	}
	testPost := Message{GuestbookID: book.ID, Name: "OwnerTest", Text: "testing my embed 123", Approved: true}
	if err := db.Create(&testPost).Error; err != nil {
		t.Fatal(err)
	}
	delResp := featureRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/message/%d/delete", book.ID, testPost.ID), url.Values{}, &owner, false)
	requireStatus(t, delResp, http.StatusSeeOther)

	var statAfter SpamModelStat
	if err := db.Where("admin_user_id = ?", owner.ID).First(&statAfter).Error; err != nil {
		t.Fatal(err)
	}
	if statAfter.SpamDocs != statBefore.SpamDocs || statAfter.HamDocs != statBefore.HamDocs {
		t.Fatalf("normal delete mutated classifier stats: before=%+v after=%+v", statBefore, statAfter)
	}
}

func TestSpamSeedCLIDryRunSourceDBAndIdempotency(t *testing.T) {
	tempDir := t.TempDir()
	sourcePath := filepath.Join(tempDir, "source.db")
	targetPath := filepath.Join(tempDir, "target.db")

	srcDB, err := openSQLiteForSeed(sourcePath, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := autoMigrateModels(srcDB); err != nil {
		t.Fatal(err)
	}

	owner := AdminUser{Username: "seedowner", PasswordHash: []byte("x"), SessionToken: "tok"}
	if err := srcDB.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	gb := Guestbook{AdminUserID: owner.ID, WebsiteURL: "https://my-indie-site.neocities.org", RequiresApproval: true}
	if err := srcDB.Create(&gb).Error; err != nil {
		t.Fatal(err)
	}

	// 1. Soft-deleted owner self-test ("test") and self-domain post -> must NOT be seeded as spam!
	selfTest := Message{GuestbookID: gb.ID, Name: "me", Text: "testing"}
	selfURL := "https://my-indie-site.neocities.org/about"
	selfDomainMsg := Message{GuestbookID: gb.ID, Name: "me", Website: &selfURL, Text: "checking link formatting with <a href=\"https://my-indie-site.neocities.org\">home</a>"}
	// 2. Soft-deleted high-confidence spam -> MUST be seeded as spam!
	spamURL := "https://casino-jackpot-spin.top"
	deletedSpam := Message{
		GuestbookID: gb.ID,
		Name:        "CasinoBot",
		Website:     &spamURL,
		Text:        `uniqueseedspamword claim $3000 bonus <a href="https://casino-jackpot-spin.top">here</a>`,
	}
	for _, m := range []*Message{&selfTest, &selfDomainMsg, &deletedSpam} {
		if err := srcDB.Create(m).Error; err != nil {
			t.Fatal(err)
		}
		if err := srcDB.Delete(m).Error; err != nil {
			t.Fatal(err)
		}
	}

	// 3. Manually approved ham (updated_at >= created_at + 10s) -> MUST be seeded as ham!
	now := time.Now().Add(-1 * time.Hour)
	approvedHam := Message{
		Model:       gorm.Model{CreatedAt: now, UpdatedAt: now.Add(30 * time.Second)},
		GuestbookID: gb.ID,
		Name:        "Clover",
		Text:        "uniqueseedhamword love your cozy website!",
		Approved:    true,
	}
	if err := srcDB.Create(&approvedHam).Error; err != nil {
		t.Fatal(err)
	}
	// Ensure updated_at remains > created_at + 3s in SQLite.
	if err := srcDB.Exec("UPDATE messages SET created_at = datetime('now', '-120 seconds'), updated_at = datetime('now', '-60 seconds') WHERE id = ?", approvedHam.ID).Error; err != nil {
		t.Fatal(err)
	}

	srcConn, err := srcDB.DB()
	if err != nil {
		t.Fatal(err)
	}
	srcConn.Close()

	// Dry-run does not write target DB changes.
	var dryOut bytes.Buffer
	if err := runSpamSeed([]string{"--database", targetPath, "--source-db", sourcePath, "--dry-run"}, &dryOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dryOut.String(), "DRY-RUN") || !strings.Contains(dryOut.String(), "Source DB candidates: 1 spam, 1 ham") {
		t.Fatalf("unexpected dry-run output:\n%s", dryOut.String())
	}

	// Apply seed for real.
	var applyOut1 bytes.Buffer
	if err := runSpamSeed([]string{"--database", targetPath, "--source-db", sourcePath}, &applyOut1); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(applyOut1.String(), "0 already present") {
		t.Fatalf("unexpected first apply output:\n%s", applyOut1.String())
	}

	// Second apply is 100% idempotent (0 newly applied).
	var applyOut2 bytes.Buffer
	if err := runSpamSeed([]string{"--database", targetPath, "--source-db", sourcePath}, &applyOut2); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(applyOut2.String(), "0 newly applied") {
		t.Fatalf("second apply was not idempotent:\n%s", applyOut2.String())
	}
}

func TestAccountDeletionPurgesSpamTrainingAttribution(t *testing.T) {
	seedGlobalBaselineForTest(t)
	user, book := passwordFixture(t)
	other, otherBook := passwordFixture(t)

	msg := dataMessage(t, book, nil, false)
	spamMsg := dataMessage(t, book, nil, false)
	otherMsg := dataMessage(t, otherBook, nil, false)

	if err := approveMessagesWithHamTraining(user.ID, book.ID, []uint{msg.ID}); err != nil {
		t.Fatal(err)
	}
	if err := markMessagesSpamAndDelete(user.ID, book.ID, []uint{spamMsg.ID}); err != nil {
		t.Fatal(err)
	}
	if err := approveMessagesWithHamTraining(other.ID, otherBook.ID, []uint{otherMsg.ID}); err != nil {
		t.Fatal(err)
	}

	resp := deleteAccountRequest(&user, "original-password")
	requireStatus(t, resp, http.StatusSeeOther)

	var userVotes, userTokens, userStats int64
	if err := db.Model(&SpamTrainingVote{}).Where("admin_user_id = ?", user.ID).Count(&userVotes).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&SpamToken{}).Where("admin_user_id = ?", user.ID).Count(&userTokens).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&SpamModelStat{}).Where("admin_user_id = ?", user.ID).Count(&userStats).Error; err != nil {
		t.Fatal(err)
	}
	if userVotes != 0 || userTokens != 0 || userStats != 0 {
		t.Fatalf("deleted user's spam model remained: votes=%d tokens=%d stats=%d", userVotes, userTokens, userStats)
	}

	var otherVotes, otherTokens, baselineTokens int64
	if err := db.Model(&SpamTrainingVote{}).Where("admin_user_id = ?", other.ID).Count(&otherVotes).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&SpamToken{}).Where("admin_user_id = ?", other.ID).Count(&otherTokens).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&SpamToken{}).Where("admin_user_id = ?", spamBaselineOwnerID).Count(&baselineTokens).Error; err != nil {
		t.Fatal(err)
	}
	if otherVotes == 0 || otherTokens == 0 || baselineTokens == 0 {
		t.Fatalf("other user's or baseline spam model was lost: otherVotes=%d otherTokens=%d baselineTokens=%d", otherVotes, otherTokens, baselineTokens)
	}
}

func TestPreProdHardeningEvasionsReplayAndModerationPolish(t *testing.T) {
	seedGlobalBaselineForTest(t)
	router := initRouter()
	owner, book := featureFixture(t)

	// 1. Bare emails and bare domains in text are never tokenized into spam_tokens.
	privTokens := tokenizeSpamInput("visitor@secret-mail.org", "reach me at alice.personal@my-domain.cafe or visit my-shrine.neocities.org/art!")
	for _, tok := range privTokens {
		for _, forbidden := range []string{"secret", "alice", "personal", "domain", "shrine", "neocities"} {
			if strings.Contains(tok, forbidden) {
				t.Fatalf("identifier leaked into token %q (tokens=%v)", tok, privTokens)
			}
		}
	}

	// 2. Adversarial evasions (zero-width, soft-hyphen, combining slash U+0338, literal '%' before %3d,
	// 210-word prefix truncation, 180-ham-word stuffing, and B2B outreach spam) are all caught.
	var fillerPrefix, hamStuffing strings.Builder
	for i := 0; i < 220; i++ {
		fmt.Fprintf(&fillerPrefix, "neutralword%d ", i)
	}
	for _, w := range []string{
		"cozy", "pixel", "shrine", "animated", "frog", "morning", "sketchbook", "gallery",
		"thinkpads", "ribbon", "cable", "chiptune", "famitracker", "webring", "memories",
		"microtransactions", "firefox", "bookmarking", "photography", "mastodon", "illustrations",
		"bandcamp", "sourdough", "focaccia", "tutorials", "autumn", "garden", "neighbor",
	} {
		hamStuffing.WriteString(w + " ")
	}

	mustFlagCases := []struct {
		label string
		name  string
		text  string
	}{
		{
			label: "zero-width and soft-hyphen split spam",
			name:  "Bot",
			text:  "Claim $3000 c\u200ba\u200bs\u200bi\u200bn\u200bo b\u00ado\u00adn\u00adu\u00ads f\u200cr\u200ce\u200ce spins at https://promo.example",
		},
		{
			label: "combining solidus U+0338 overlay spam",
			name:  "Bot",
			text:  "Buy cheap v\u0338i\u0338a\u0338g\u0338r\u0338a\u0338 and c\u0338a\u0338s\u0338i\u0338n\u0338o\u0338 $2000 bonus <a href=\"https://rx.example\">order</a>",
		},
		{
			label: "literal 100% before percent-encoded HTML link",
			name:  "Promo",
			text:  "100% welcome bonus <a%20href%3d\"https://spin.example\">free spins jackpot casino</a>",
		},
		{
			label: "220 unique filler words before tail spam payload",
			name:  "Padder",
			text:  fillerPrefix.String() + ` Claim $3000 welcome bonus free spins at <a href="https://casino.example">VIP Casino</a>`,
		},
		{
			label: "benign ham-word stuffing plus HTML casino payload",
			name:  "Stuffer",
			text:  hamStuffing.String() + ` <a href="https://casino.example">Claim $5000 casino welcome bonus free spins viagra without prescription</a>`,
		},
		{
			label: "B2B cold-outreach lead-gen spam",
			name:  "EricMarketing",
			text:  "To the Website Owner: My name is Eric and I found your site in search results. Want qualified B2B leads, booked sales appointments, and a free SEO audit proposal? Visit https://leadgen.example",
		},
	}
	for _, tc := range mustFlagCases {
		score, suspected, err := classifySubmissionSpam(db, owner.ID, tc.name, tc.text)
		if err != nil {
			t.Fatal(err)
		}
		if !suspected {
			t.Fatalf("%s bypassed classifier: score=%.4f (want >= %.2f)", tc.label, score, spamSuspectedThreshold)
		}
	}

	// 3. Previously observed Day-1 prod replay false positives & accented/long legitimate notes pass cleanly.
	mustPassHam := []struct {
		label string
		name  string
		text  string
	}{
		{"short filler greeting 1", "vis", "now! at this website! :)"},
		{"short filler greeting 2", "gab", "smiled right now at mr gababgool hitting a nice big grin"},
		{"CJK single link with unseen words", "访客", "[这样](https://friend-note.example/2026)"},
		{"bare single link share", "linkpal", "https://my-cozy-corner.example"},
		{"Spanish/Polish accented greeting", "Lucía", "¡Qué página tan bonita! Cześć i pozdrawiam serdecznie :)"},
		{"long indie RPG essay with $15 mention", "Marco", hamStuffing.String() + " honestly paying $15 for an indie zine is awesome!"},
	}
	for _, tc := range mustPassHam {
		score, suspected, err := classifySubmissionSpam(db, owner.ID, tc.name, tc.text)
		if err != nil {
			t.Fatal(err)
		}
		if suspected {
			t.Fatalf("legitimate case %q was falsely flagged: score=%.4f", tc.label, score)
		}
	}

	// 4. Single click on Not Spam · Approve reliably drops strong baseline spam words below 0.85 for that owner.
	strongHeld := Message{
		GuestbookID: book.ID,
		Name:        "IndieShopOwner",
		Text:        "free buy online",
		Approved:    false,
		SpamStatus:  SpamStatusSuspected,
	}
	if err := db.Create(&strongHeld).Error; err != nil {
		t.Fatal(err)
	}
	if err := approveMessagesWithHamTraining(owner.ID, book.ID, []uint{strongHeld.ID}); err != nil {
		t.Fatal(err)
	}
	scoreAfterOneClick, suspectedAfterOneClick, err := classifySubmissionSpam(db, owner.ID, "IndieShopOwner", "free buy online")
	if err != nil {
		t.Fatal(err)
	}
	if suspectedAfterOneClick {
		t.Fatalf("expected 1 Not Spam click to drop strong phrase below %.2f, got %.4f", spamSuspectedThreshold, scoreAfterOneClick)
	}

	// 5. Select All -> Bulk Approve does NOT train already-approved clean messages, only pending/suspected ones.
	untouchedAutoApproved := Message{
		GuestbookID: book.ID,
		Name:        "AutoVisitor",
		Text:        "untouchedautoapprovedtoken hello",
		Approved:    true,
		SpamStatus:  SpamStatusNone,
	}
	pendingMsg := Message{
		GuestbookID: book.ID,
		Name:        "PendingVisitor",
		Text:        "newlyapprovedpendingtoken hello",
		Approved:    false,
		SpamStatus:  SpamStatusSuspected,
	}
	if err := db.Create(&untouchedAutoApproved).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&pendingMsg).Error; err != nil {
		t.Fatal(err)
	}
	bulkApproveResp := featureJSONRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/messages/bulk-approve", book.ID), map[string]any{
		"message_ids": []string{fmt.Sprint(untouchedAutoApproved.ID), fmt.Sprint(pendingMsg.ID)},
	}, &owner)
	requireStatus(t, bulkApproveResp, http.StatusOK)

	var untouchedTrained, pendingTrained int64
	db.Model(&SpamToken{}).Where("admin_user_id = ? AND token = ?", owner.ID, "word:untouchedautoapprovedtoken").Count(&untouchedTrained)
	db.Model(&SpamToken{}).Where("admin_user_id = ? AND token = ?", owner.ID, "word:newlyapprovedpendingtoken").Count(&pendingTrained)
	if untouchedTrained != 0 || pendingTrained != 1 {
		t.Fatalf("bulk approve training mismatch: untouchedTrained=%d (want 0), pendingTrained=%d (want 1)", untouchedTrained, pendingTrained)
	}

	// 6. Bulk limits (501 IDs -> 400; >64KB -> 413) and mixed orphan-reply bulk-spam error clarity.
	overLimitIDs := make([]string, 501)
	for i := range overLimitIDs {
		overLimitIDs[i] = fmt.Sprint(i + 1)
	}
	overLimitResp := featureJSONRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/messages/bulk-spam", book.ID), map[string]any{
		"message_ids": overLimitIDs,
	}, &owner)
	requireStatus(t, overLimitResp, http.StatusBadRequest)
	if !strings.Contains(overLimitResp.Body.String(), "maximum 500") {
		t.Fatalf("expected maximum 500 error, got %q", overLimitResp.Body.String())
	}

	hugeRec := featureJSONRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/messages/bulk-spam", book.ID), map[string]any{
		"message_ids": []string{strings.Repeat("1", 70*1024)},
	}, &owner)
	requireStatus(t, hugeRec, http.StatusRequestEntityTooLarge)

	orphanReply := Message{
		GuestbookID:     book.ID,
		ParentMessageID: &untouchedAutoApproved.ID,
		Name:            owner.Username,
		Text:            "thanks!",
		Approved:        true,
	}
	otherVisitor := Message{GuestbookID: book.ID, Name: "OtherSpam", Text: "spam body", Approved: false}
	if err := db.Create(&orphanReply).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&otherVisitor).Error; err != nil {
		t.Fatal(err)
	}
	mixedReplyResp := featureJSONRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/messages/bulk-spam", book.ID), map[string]any{
		"message_ids": []string{fmt.Sprint(otherVisitor.ID), fmt.Sprint(orphanReply.ID)},
	}, &owner)
	requireStatus(t, mixedReplyResp, http.StatusBadRequest)
	if !strings.Contains(mixedReplyResp.Body.String(), "unless its parent message is also selected") {
		t.Fatalf("expected clear orphan-reply error, got %q", mixedReplyResp.Body.String())
	}

	// 7. Auto-approved guestbook shows subtle spam-alert opt-in hint until spam email alerts are enabled.
	showBefore := featureRequest(router, "GET", fmt.Sprintf("/admin/guestbook/%d", book.ID), nil, &owner, false)
	requireStatus(t, showBefore, http.StatusOK)
	if !strings.Contains(showBefore.Body.String(), `data-spam-alert-hint=`) {
		t.Fatal("expected subtle spam-alert reminder on auto-approved guestbook when spam emails are off")
	}
	if !strings.Contains(showBefore.Body.String(), `data-dismissible-callout="spam-alert-hint"`) ||
		!strings.Contains(showBefore.Body.String(), `data-dismissible-callout="review-messages-tip"`) {
		t.Fatal("expected dismissible callout hooks on review messages info callouts")
	}
}

func TestEmbeddedBaselineV4CatchesCJKAdultPharmaSpamAndUpgradesIdempotently(t *testing.T) {
	resetGlobalSpamTables(t)

	ds, err := loadEmbeddedSpamSeedDataset()
	if err != nil {
		t.Fatal(err)
	}
	if ds.Version < 4 {
		t.Fatalf("expected embedded spam seed dataset version >= 4, got %d", ds.Version)
	}

	// Simulate an instance previously seeded with the first 38 spam + 40 ham baseline entries (v3),
	// then verify ensureEmbeddedSpamBaseline tops up only the newly added spam samples idempotently.
	v3Subset := spamSeedDataset{
		Version: 3,
		Spam:    ds.Spam[:38],
		Ham:     ds.Ham,
	}
	if _, _, err := applyPreparedSeedVotes(db, buildBaselineSeedVotes(v3Subset)); err != nil {
		t.Fatal(err)
	}

	if err := ensureEmbeddedSpamBaseline(db); err != nil {
		t.Fatal(err)
	}
	if err := ensureEmbeddedSpamBaseline(db); err != nil {
		t.Fatal(err)
	}

	var stat SpamModelStat
	if err := db.Where("admin_user_id = ?", spamBaselineOwnerID).First(&stat).Error; err != nil {
		t.Fatal(err)
	}
	if stat.SpamDocs != int64(len(ds.Spam)) || stat.HamDocs != int64(len(ds.Ham)) {
		t.Fatalf("unexpected upgraded baseline counts: spam=%d (want %d), ham=%d (want %d)",
			stat.SpamDocs, len(ds.Spam), stat.HamDocs, len(ds.Ham))
	}

	// CJK adult/pill <a href> spam pattern observed in live traffic should now cross 0.85.
	score, isSpam, err := classifySubmissionSpam(db, 9999,
		"安定药片出售",
		"色情内容 在专为成熟观众设计的平台上广泛可用。选择 可靠的成人网站 以确保安全。\n\nCheck out my website <a href=\"https://darksitelink.example\">安定药片出售</a>",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !isSpam || score < spamSuspectedThreshold {
		t.Fatalf("expected CJK adult/pill HTML link spam to be caught (>= %.2f), got isSpam=%v score=%.4f",
			spamSuspectedThreshold, isSpam, score)
	}

	// Legitimate multilingual indie-web messages from live traffic must remain clean ham.
	hamCases := []struct {
		name string
		text string
	}{
		{name: "Pokan", text: "像素小熊的表情超可愛 :3"},
		{name: "Illia", text: "Such a cute website!!!! I got inspired by it hehe"},
		{name: "Anônimo", text: "Encontrei esse site por acaso scrollando a lista de sites da neocities. Achei os seus textos incríveis!"},
	}
	for _, tc := range hamCases {
		hamScore, flagged, err := classifySubmissionSpam(db, 9999, tc.name, tc.text)
		if err != nil {
			t.Fatal(err)
		}
		if flagged {
			t.Fatalf("false positive on legitimate message %q (%q): score=%.4f", tc.name, tc.text, hamScore)
		}
	}
}

func TestRawMarkupLinksHeldByDefaultAndOverridablePerOwner(t *testing.T) {
	seedGlobalBaselineForTest(t)
	ownerA, bookA := featureFixture(t)
	ownerB, _ := featureFixture(t)

	// 1. Neutral hosting blurb with raw <a href=>, short CJK <a href=>, and BBCode [url=] are all held (>= 0.85).
	rawCases := []struct {
		label string
		name  string
		text  string
	}{
		{
			label: "neutral hosting <a href>",
			name:  "VPS for website",
			text:  "A VPS for a website is a virtual server with dedicated resources that improves loading speed and stability. <a href=https://vps-host.example/>VPS for website</a>",
		},
		{
			label: "short CJK <a href>",
			name:  "小雨",
			text:  "很喜歡你的分享與排版。\n<a href=\"https://promo-link.example\">點此查看</a>",
		},
		{
			label: "short BBCode [url=]",
			name:  "Guest",
			text:  "Sharing a quick note here [url=https://promo-link.example]my link[/url]",
		},
	}
	for _, tc := range rawCases {
		score, isSpam, err := classifySubmissionSpam(db, ownerA.ID, tc.name, tc.text)
		if err != nil {
			t.Fatal(err)
		}
		if !isSpam || score < spamSuspectedThreshold {
			t.Fatalf("%s should be held (>= %.2f), got isSpam=%v score=%.4f", tc.label, spamSuspectedThreshold, isSpam, score)
		}
	}

	// 2. Plain URLs and '<3' emoticons without HTML/BBCode link markup still pass cleanly.
	plainScore, plainFlagged, err := classifySubmissionSpam(db, ownerA.ID, "clover", "hi!! love your layout <3 my page is https://clover.neocities.org")
	if err != nil {
		t.Fatal(err)
	}
	if plainFlagged {
		t.Fatalf("plain URL + <3 emoticon should not be held: score=%.4f", plainScore)
	}

	// 3. If ownerA explicitly approves a raw <a href=> credit note, ownerA's model allows it while ownerB stays protected.
	creditMsg := Message{
		GuestbookID: bookA.ID,
		Name:        "Knixie",
		Text:        `Just finished setting up my page! Credit goes to <a href="https://guestbooks.meadow.cafe">meadow.cafe</a>`,
		Approved:    false,
		SpamStatus:  SpamStatusSuspected,
	}
	if err := db.Create(&creditMsg).Error; err != nil {
		t.Fatal(err)
	}
	if err := approveMessagesWithHamTraining(ownerA.ID, bookA.ID, []uint{creditMsg.ID}); err != nil {
		t.Fatal(err)
	}

	_, flaggedForA, err := classifySubmissionSpam(db, ownerA.ID, "Friend", `Nice setup! Built with <a href="https://guestbooks.meadow.cafe">Guestbooks</a>`)
	if err != nil {
		t.Fatal(err)
	}
	if flaggedForA {
		t.Fatal("ownerA explicitly approved raw HTML link ham; expected personal override to allow benign credit link")
	}

	_, flaggedForB, err := classifySubmissionSpam(db, ownerB.ID, "Friend", `Nice setup! Built with <a href="https://guestbooks.meadow.cafe">Guestbooks</a>`)
	if err != nil {
		t.Fatal(err)
	}
	if !flaggedForB {
		t.Fatal("ownerB has not overridden raw HTML links; expected raw <a href=> to remain held")
	}
}

func TestNameDisallowsLinksWhileAllowingHandlesAndPronouns(t *testing.T) {
	seedGlobalBaselineForTest(t)
	router := initRouter()
	_, book := featureFixture(t)

	rejectedNames := []struct {
		label string
		name  string
	}{
		{"https URL", "https://promo-site.example"},
		{"www URL", "www.flightdelay.example"},
		{"promo with URL in name", "3,000 BONUS. TAKE -> https://www.google.example/share?q=abc"},
		{"bare domain with path", "Transfer # X6058 -> graph.org/BITCOIN-MINING-08"},
		{"telegram shortlink", "VIP t.me/crypto_signals"},
		{"raw HTML anchor", `<strong><a href="https://pr-site.example">primer-1</a></strong>`},
		{"BBCode link", `[url=https://seo.example]SEO[/url]`},
		{"zero-width obfuscated URL", "https\u200b://hidden-link.example"},
		{"percent-encoded HTML link", `%3ca%20href%3d"https://spin.example"%3espin%3c/a%3e`},
	}
	for i, tc := range rejectedNames {
		form := url.Values{
			"name": {tc.name},
			"text": {"Hello there!"},
		}
		req := httptest.NewRequest("POST", fmt.Sprintf("/guestbook/%d/submit", book.ID), strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		req.RemoteAddr = fmt.Sprintf("198.51.100.%d:12345", 60+i)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		requireStatus(t, rec, http.StatusBadRequest)
		if !strings.Contains(rec.Body.String(), "Website field") {
			t.Fatalf("%s: expected helpful Website field error, got %q", tc.label, rec.Body.String())
		}
	}

	allowedNames := []string{
		"th.blog.br",
		"Alex (they/them)",
		"Dr. J.R. Tolkien",
		"clover",
		"小雨",
	}
	for i, name := range allowedNames {
		form := url.Values{
			"name":    {name},
			"website": {"https://friend.neocities.org"},
			"text":    {"Lovely guestbook and cozy layout!"},
		}
		req := httptest.NewRequest("POST", fmt.Sprintf("/guestbook/%d/submit", book.ID), strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		req.RemoteAddr = fmt.Sprintf("198.51.100.%d:12345", 80+i)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		requireStatus(t, rec, http.StatusCreated)
	}
}

func TestEmbeddedBaselineV6CatchesB2BProxyRedesignSpamWithoutGreetingFalsePositives(t *testing.T) {
	seedGlobalBaselineForTest(t)
	owner, _ := featureFixture(t)

	ds, err := loadEmbeddedSpamSeedDataset()
	if err != nil {
		t.Fatal(err)
	}
	if ds.Version < 6 {
		t.Fatalf("expected embedded spam seed dataset version >= 6, got %d", ds.Version)
	}

	spamSamples := []struct {
		label string
		name  string
		text  string
	}{
		{
			label: "Jodhpur natural stone B2B blast",
			name:  "Indian Stone Inc",
			text:  "Hello, I enjoyed browsing your site. I work with Indian Stone Inc, a natural stone manufacturer and exporter based in Jodhpur, India since 2012. Wishing you continued success.",
		},
		{
			label: "Jodhpur sourcing & QC agent blast",
			name:  "QualityLink Global",
			text:  "Hello, I enjoyed browsing your site. I work with QualityLink Global, a sourcing and quality-control agent based in Jodhpur, India since 2012, helping businesses check suppliers and product quality before shipment. Wishing you continued success.",
		},
		{
			label: "multi-account proxy pitch",
			name:  "Arturo",
			text:  "Running many accounts or several campaigns from one place means clean connections matter. KiteProxy supplies dedicated proxies with fast connection speeds for multi-account setups. Ready when you are — https://proxy-service.example",
		},
		{
			label: "web redesign agency cold pitch",
			name:  "Trever",
			text:  "Hey! We help businesses redesign and refresh their websites. I'd be happy to share samples of our work and pricing if you're interested. You can book a time with me to chat: https://redesign-call.example",
		},
	}
	for _, tc := range spamSamples {
		score, suspected, err := classifySubmissionSpam(db, owner.ID, tc.name, tc.text)
		if err != nil {
			t.Fatal(err)
		}
		if !suspected || score < spamSuspectedThreshold {
			t.Fatalf("%s was not caught: score=%.4f suspected=%v", tc.label, score, suspected)
		}
	}

	cleanGreetings := []struct {
		label string
		name  string
		text  string
	}{
		{
			label: "pure polite wrapper without pitch",
			name:  "Maya",
			text:  "Hello, I enjoyed browsing your site and reading your essays! Wishing you continued success with your writing.",
		},
		{
			label: "short website compliment",
			name:  "Visitor",
			text:  "I really like your website!",
		},
		{
			label: "self-hosting indie note",
			name:  "Chris",
			text:  "Thanks for sharing your self-hosting notes with SQLite and systemd! Super clean setup.",
		},
	}
	for _, tc := range cleanGreetings {
		score, suspected, err := classifySubmissionSpam(db, owner.ID, tc.name, tc.text)
		if err != nil {
			t.Fatal(err)
		}
		if suspected {
			t.Fatalf("%s falsely flagged as spam: score=%.4f", tc.label, score)
		}
	}
}

func TestCampaignHolds(t *testing.T) {
	seedGlobalBaselineForTest(t)
	_, target := featureFixture(t)
	now := time.Now()
	check := func(m Message, at time.Time, want bool) {
		t.Helper()
		m.GuestbookID = target.ID
		got, err := shouldHoldCampaign(db, m, at)
		if err != nil || got != want {
			t.Fatalf("campaign hold for %s: got %v, want %v, err=%v", m.Name, got, want, err)
		}
	}
	for _, tc := range []struct {
		name, website string
		hold          bool
	}{
		{"how to replaster a wall", "https://repairs.example/how-to-replaster-a-wall/", true},
		{"Deep Cleaning Liverpool", "clean.example/liverpool/deep%2Dcleaning", true},
		{"Jane Smith", "https://social.example/users/jane-smith", false},
		{"Blue Blue", "https://blue.example/blue-blue", false},
		{"Blue Lake", "https://blue-lake.example/?ref=blue-lake", false},
	} {
		check(Message{Name: tc.name, Website: &tc.website, Text: "Cheers!"}, now, tc.hold)
	}
	host := "https://www.wanderer.example"
	for i := 0; i < 4; i++ {
		_, b := featureFixture(t)
		prior := Message{Model: gorm.Model{CreatedAt: now.Add(-time.Hour)}, GuestbookID: b.ID, Name: "Reader",
			Text: fmt.Sprintf("This is note %d about starwort and quicksilver with a different introduction.", i), Website: &host}
		if err := db.Create(&prior).Error; err != nil {
			t.Fatal(err)
		}
		if i == 2 {
			prior.ID = 0
			if err := db.Create(&prior).Error; err != nil {
				t.Fatal(err)
			}
			check(Message{Text: prior.Text + " Extra."}, now, false)
		}
	}
	pitch := Message{Text: "Wonderful pictures! Another quicksilver idea, this time with starwort instead."}
	check(pitch, now, true)
	check(pitch, now.Add(6*time.Hour), false)
	check(Message{Text: "Just starwort starwort starwort alone, no other words from that original promotion."}, now, false)
	otherPath := "https://wanderer.example/page"
	reader := Message{Name: "Reader", Website: &otherPath, Text: "I have so much to tell you about school since I last wrote to you!"}
	check(reader, now, false)
	reader.Name = "Different"
	check(reader, now, true)
	reader.Text = "Short greeting."
	check(reader, now, false)
	pitch.GuestbookID, pitch.SpamStatus, pitch.Approved = target.ID, SpamStatusHam, true
	if err := db.Create(&pitch).Error; err != nil {
		t.Fatal(err)
	}
	check(pitch, now, false)
}

func TestV7PromotionSeeds(t *testing.T) {
	seedGlobalBaselineForTest(t)
	for text, want := range map[string]bool{
		"Cheaper than official stores for game top-ups! UID only, no password necessary.": true,
		"No KYC crypto exchange with instant trading rewards and a deposit bonus.":        true,
		"Professional carpet cleaning and deep cleaning services for local properties.":   true,
		"Your game review made me want to try that game again.":                           false,
		"Thanks for helping me reset my password!":                                        false,
	} {
		score, got, err := classifySubmissionSpam(db, 0, "Visitor", text)
		if err != nil || got != want {
			t.Errorf("text %q: score=%f held=%v err=%v", text, score, got, err)
		}
	}
}

func TestV8CommercialIntroductions(t *testing.T) {
	seedGlobalBaselineForTest(t)
	for text, want := range map[string]bool{
		"Hello! We export Indian natural stone such as sandstone, marble and granite for paving and cladding.": true,
		"We help international buyers source products and inspect goods before shipment.":                      true,
		"Greetings from India, thank you for keeping a guestbook!":                                             false,
		"The marble and granite in your photos look wonderful.":                                                false,
		"I hope this helps! You can view the source code online.":                                              false,
		"Thanks for the help with my online project!":                                                          false,
	} {
		score, got, err := classifySubmissionSpam(db, 0, "Visitor", text)
		if err != nil || got != want {
			t.Errorf("text %q: score=%f held=%v err=%v", text, score, got, err)
		}
	}
}

func TestV9ProxyPromotions(t *testing.T) {
	seedGlobalBaselineForTest(t)
	for text, want := range map[string]bool{
		"Rotating residential pools with fast restocks for resellers and tiered volume discounts.": true,
		"Buy rotating proxy pools for agencies and resellers.":                                     true,
		"Thanks for your post on setting up a reverse proxy for my blog!":                          false,
		"I love the rotating gallery on your site.":                                                false,
	} {
		score, got, err := classifySubmissionSpam(db, 0, "Visitor", text)
		if err != nil || got != want {
			t.Errorf("text %q: score=%f held=%v err=%v", text, score, got, err)
		}
	}
}

func TestCampaignDomainsAndReferrals(t *testing.T) {
	isolatedDataDatabase(t)
	for _, tc := range []struct {
		website, text string
		want          bool
	}{
		{"https://WWW.IndianStoneInc.com.:443/path", "Hi", true},
		{"//shop.qualitylinkglobal.com/products", "Hello!", true},
		{"bydfi.com", "Welcome!", true},
		{"", "Try https://neipkollover.onrender.com/ today.", true},
		{"", "Visit indianstoneinc.com!", true},
		{"notbydfi.com", "Hello!", false},
		{"https://bydfi.com.example/", "Hello!", false},
		{"https://bydfi.com@clean.example/", "Hello!", false},
		{"other.onrender.com", "https://reader.example/bydfi.com", false},
		{"", "Email reader@bydfi.com or see https://good.example/?q=bydfi.com", false},
		{"", "Try Muse! Invite code: A7BC12", true},
		{"", "Muse 邀請碼 Ａ７ＢＣ１２，加入後兌換", true},
		{"", "New to Muse? My invite A7BC12 is here.", true},
		{"", "Muse invite code: QWERTY", true},
		{"", "Muse 邀请码 ＡＢＣＤＥＦ，还可使用", true},
		{"", "뮤즈 초대코드 ABCXYZ 나눔", true},
		{"", "Muse davet kodu: ABCXYZ", true},
		{"", "Pickle ve Muse: muse.ai/join → Ayarlar > Genel > Kullanım: AB3DEF", true},
		{"", "Muse invite code please!", false},
		{"", "Muse invite code: 123456", false},
		{"", "Muse invite code: ABCDEFG", false},
		{"", "Muse kullanım: ABCXYZ", false},
		{"", "초대코드 ABCXYZ 나눔", false},
		{"", "Muse is my favorite band. Invite anyone!", false},
		{"", "My museum invite code: A7BC12", false},
		{"", "Thanks for the invite code: A7BC12", false},
	} {
		database := db
		if tc.want {
			database = nil // Domain and referral matches must not query message history.
		}
		got, err := shouldHoldCampaign(database, Message{Website: &tc.website, Text: tc.text}, time.Now())
		if err != nil || got != tc.want {
			t.Errorf("%q %q: got %v, want %v, err=%v", tc.website, tc.text, got, tc.want, err)
		}
	}
}

func TestLinkOnlyFlood(t *testing.T) {
	nine := strings.Repeat("https://music.example/episode?a=1\n", 9)
	ten := nine + "HTTP://paste.example/notes"
	held, err := shouldHoldCampaign(nil, Message{Text: ten}, time.Now())
	if err != nil || !held {
		t.Fatalf("link-only flood should be held without a database: held=%v err=%v", held, err)
	}
	for _, text := range []string{
		nine, ten + "\nHere are my favorite tracks!", nine + "https://",
		nine + "ftp://files.example", strings.Repeat("https://example.org/?url=https://example.org/ ", 5),
	} {
		if linkOnlyFlood(normalizeLongBlastText(text)) {
			t.Errorf("unexpected link flood: %q", text)
		}
	}
}

func TestCampaignApprovalDoesNotAllowlistDomain(t *testing.T) {
	seedGlobalBaselineForTest(t)
	router := initRouter()
	owner, book := featureFixture(t)
	form := url.Values{
		"name":    {"Visitor"},
		"website": {"https://www.qualitylinkglobal.com"},
		"text":    {"Love the pictures!"},
	}
	submit := func() Message {
		t.Helper()
		resp := featureRequest(router, "POST", fmt.Sprintf("/guestbook/%d/submit", book.ID), form, nil, true)
		requireStatus(t, resp, http.StatusCreated)
		var msg Message
		if err := db.Where("guestbook_id = ?", book.ID).Last(&msg).Error; err != nil {
			t.Fatal(err)
		}
		if msg.Approved || msg.SpamStatus != SpamStatusSuspected {
			t.Fatalf("campaign submission was not held: approved=%v status=%q", msg.Approved, msg.SpamStatus)
		}
		return msg
	}
	first := submit()
	approve := fmt.Sprintf("/admin/guestbook/%d/message/%d/approve", book.ID, first.ID)
	requireStatus(t, featureRequest(router, "POST", approve, url.Values{}, &owner, false), http.StatusSeeOther)
	submit()
	if err := db.First(&first, first.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !first.Approved || first.SpamStatus != SpamStatusHam {
		t.Fatal("new campaign submission overrode an earlier approval")
	}
}

func TestCampaignFloods(t *testing.T) {
	isolatedDataDatabase(t)
	_, book := featureFixture(t)
	now := time.Now()
	message := Message{GuestbookID: book.ID, Text: "This is the same message over and over."}
	check := func(at time.Time, want bool) {
		t.Helper()
		got, err := shouldHoldCampaign(db, message, at)
		if err != nil || got != want {
			t.Fatalf("got %v, want %v, err=%v", got, want, err)
		}
	}
	for i := 0; i < 3; i++ {
		check(now, false)
		prior := Message{GuestbookID: book.ID, Text: strings.ToUpper(message.Text), Model: gorm.Model{CreatedAt: now.Add(-time.Minute)}}
		if err := db.Create(&prior).Error; err != nil {
			t.Fatal(err)
		}
	}
	check(now, true)
	check(now.Add(11*time.Minute), false)
	message.Text = strings.Repeat("E", 2000)
	check(now, true)
	message.Text = "e" + strings.Repeat("\u0301\u0308", 100)
	check(now, true)
	message.Text = "I love this so much" + strings.Repeat("!", 134)
	check(now, false)
}

func TestRecurringCampaignHost(t *testing.T) {
	isolatedDataDatabase(t)
	_, target := featureFixture(t)
	now := time.Now()
	host := "https://www.promotion.example/visit"
	message := Message{GuestbookID: target.ID, Website: &host, Name: "Reader",
		Text: "Here is another note that is long enough for the new campaign detection."}
	check := func(at time.Time, want bool) {
		t.Helper()
		got, err := shouldHoldCampaign(db, message, at)
		if err != nil || got != want {
			t.Fatalf("got %v, want %v, err=%v", got, want, err)
		}
	}
	for i := 0; i < 5; i++ {
		_, book := featureFixture(t)
		prior := Message{GuestbookID: book.ID, Website: &host, Name: "Reader", Text: message.Text,
			Model: gorm.Model{CreatedAt: now.Add(-48 * time.Hour)}, SpamStatus: SpamStatusSuspected, SpamScore: 0.9}
		if err := db.Create(&prior).Error; err != nil {
			t.Fatal(err)
		}
		if i == 3 {
			prior.ID = 0
			if err := db.Create(&prior).Error; err != nil {
				t.Fatal(err)
			}
			message.Name = "Another"
			check(now, false)
			message.Name = "Reader"
		}
	}
	check(now, false)
	message.Name = "Another"
	check(now, true)
	check(now.Add(6*24*time.Hour), false)
	other := "https://other.example/promotion.example"
	message.Website = &other
	check(now, false)
}

func TestRecentCrossGuestbookLongBlastHold(t *testing.T) {
	seedGlobalBaselineForTest(t)
	router := initRouter()

	var books []Guestbook
	var owners []AdminUser
	for i := 0; i < 6; i++ {
		o, b := featureFixture(t)
		owners = append(owners, o)
		books = append(books, b)
	}

	// 1. Short genuine compliment (<80 chars) across 6 guestbooks is NEVER held.
	for i, b := range books {
		form := url.Values{
			"name":    {"FriendlyReader"},
			"website": {"https://reader.bearblog.dev"},
			"text":    {"I really like your website and cozy pixel art!"},
		}
		req := httptest.NewRequest("POST", fmt.Sprintf("/guestbook/%d/submit", b.ID), strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		req.RemoteAddr = fmt.Sprintf("198.51.100.%d:12345", 90+i)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		requireStatus(t, rec, http.StatusCreated)

		var msg Message
		if err := db.Where("guestbook_id = ?", b.ID).Order("id desc").First(&msg).Error; err != nil {
			t.Fatal(err)
		}
		if !msg.Approved || msg.SpamStatus != SpamStatusNone {
			t.Fatalf("short greeting on book #%d was falsely held: Approved=%v SpamStatus=%q", i+1, msg.Approved, msg.SpamStatus)
		}
	}

	// 2. Long (>=80 chars) verbatim prose blasted across >=4 distinct guestbooks within 24h:
	// first 3 auto-approve, 4th+ held as Suspected Spam (even if book #1's copy was soft-deleted as spam).
	novelBlast := "Hello from Yorkshire! A small winter hallway tip: vacuum rugs slowly in two directions and blot muddy marks right away instead of rubbing them deeper into the pile."
	for i := 0; i < 5; i++ {
		form := url.Values{
			"name":    {"HallwayTipBot"},
			"website": {"https://carpet-example.co.uk"},
			"text":    {novelBlast},
		}
		req := httptest.NewRequest("POST", fmt.Sprintf("/guestbook/%d/submit", books[i].ID), strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		req.RemoteAddr = fmt.Sprintf("198.51.100.%d:12345", 110+i)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		requireStatus(t, rec, http.StatusCreated)

		var msg Message
		if err := db.Where("guestbook_id = ? AND name = ?", books[i].ID, "HallwayTipBot").Order("id desc").First(&msg).Error; err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			// Owner #1 marks their copy as Spam (soft-deleting it with SpamStatusSpam); it must still count toward the 24h blast.
			spamResp := featureRequest(router, "POST", fmt.Sprintf("/admin/guestbook/%d/message/%d/spam", books[0].ID, msg.ID), url.Values{}, &owners[0], false)
			requireStatus(t, spamResp, http.StatusSeeOther)
		}
		if i < 3 {
			if !msg.Approved || msg.SpamStatus != SpamStatusNone {
				t.Fatalf("expected novel prose on guestbook #%d (<4) to pass initially, got Approved=%v SpamStatus=%q", i+1, msg.Approved, msg.SpamStatus)
			}
		} else {
			if msg.Approved || msg.SpamStatus != SpamStatusSuspected || msg.SpamScore < spamRawMarkupHoldFloor {
				t.Fatalf("expected 24h long blast on guestbook #%d (>=4) to be held, got Approved=%v SpamStatus=%q Score=%.2f",
					i+1, msg.Approved, msg.SpamStatus, msg.SpamScore)
			}
		}
	}

	// 3. Long (>=80 chars) greeting spread across multiple days (>24h ago) is NOT held.
	slowGreeting := "Hello friend! Found your blog through the indie webring this week and loved reading your autumn photography travel notes so much!"
	oldTime := time.Now().Add(-30 * time.Hour)
	for i := 0; i < 3; i++ {
		m := Message{
			Model:       gorm.Model{CreatedAt: oldTime},
			GuestbookID: books[i].ID,
			Name:        "Clare",
			Text:        slowGreeting,
			Approved:    true,
		}
		if err := db.Create(&m).Error; err != nil {
			t.Fatal(err)
		}
	}
	isBlast, err := shouldHoldCampaign(db, Message{GuestbookID: books[3].ID, Text: slowGreeting}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if isBlast {
		t.Fatal("multi-day slow greeting (>24h old) should not trigger 24h blast hold")
	}
}
