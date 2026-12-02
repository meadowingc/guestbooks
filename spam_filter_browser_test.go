//go:build browser

package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

func TestSpamFilterBrowserJourney(t *testing.T) {
	seedGlobalBaselineForTest(t)
	resetTestRouter()

	page := browser.MustPage(testBaseURL).Timeout(60 * time.Second)
	defer page.MustClose()

	username := fmt.Sprintf("spam_journey_%d", time.Now().UnixNano())
	password := "journey-spam-password"

	// 1. Sign up and accept cookie notice.
	page.MustNavigate(testBaseURL + "/admin/signup").MustWaitLoad()
	page.MustElement("input[name='username']").MustInput(username)
	page.MustElement("input[name='password']").MustInput(password)
	page.MustElement("input[type='checkbox']").MustClick()
	submitBrowserForm(page, "form.auth-form")

	// 2. Create an auto-approved guestbook; verify spamFilterEnabled is checked by default.
	page.MustNavigate(testBaseURL + "/admin/guestbook/new").MustWaitLoad()
	if btn, err := page.Timeout(2 * time.Second).Element("#accept-cookies"); err == nil && btn != nil {
		_ = btn.Click("left", 1)
	}
	checked := page.MustElement("#spamFilterEnabled").MustProperty("checked").Bool()
	if !checked {
		t.Fatal("expected #spamFilterEnabled to be checked by default on new guestbook form")
	}
	page.MustElement("input[name='websiteURL']").MustInput("https://spam-journey.example")
	submitBrowserForm(page, "#guestbook-edit-form")

	var user AdminUser
	if err := db.Where("username = ?", username).First(&user).Error; err != nil {
		t.Fatal(err)
	}
	var book Guestbook
	if err := db.Where("admin_user_id = ?", user.ID).First(&book).Error; err != nil {
		t.Fatal(err)
	}
	publicURL := fmt.Sprintf("%s/guestbook/%d", testBaseURL, book.ID)

	// 3. Submit 1 genuine greeting + 3 spam messages via the public guestbook form.
	page.MustNavigate(publicURL)
	waitForGuestbook(page)
	page.MustElement("#guestbooks___guestbook-form input[name='name']").MustInput("clover")
	page.MustElement("#guestbooks___guestbook-form input[name='website']").MustInput("https://clover.neocities.org")
	page.MustElement("#guestbooks___guestbook-form textarea[name='text']").MustInput("hi!! love your cozy pixel art layout so much <3")
	page.MustElement("#guestbooks___guestbook-form input[type='submit']").MustClick()
	page.MustWait(`() => document.querySelector("#guestbooks___guestbook-messages-container")?.textContent.includes("cozy pixel art layout")`)

	page.MustNavigate(publicURL)
	waitForGuestbook(page)
	page.MustElement("#guestbooks___guestbook-form input[name='name']").MustInput("VIPCasinoBot")
	page.MustElement("#guestbooks___guestbook-form input[name='website']").MustInput("https://casino-promo.example")
	page.MustElement("#guestbooks___guestbook-form textarea[name='text']").MustInput(`Claim your $3000 welcome bonus and free spins <a href="https://casino-promo.example">Casino</a>!`)
	page.MustElement("#guestbooks___guestbook-form input[type='submit']").MustClick()
	time.Sleep(300 * time.Millisecond)

	page.MustNavigate(publicURL)
	waitForGuestbook(page)
	if strings.Contains(page.MustElement("#guestbooks___guestbook-messages-container").MustText(), "VIPCasinoBot") {
		t.Fatal("suspected spam message was rendered on public guestbook page")
	}
	page.MustElement("#guestbooks___guestbook-form input[name='name']").MustInput("SingleSpamModalBot")
	page.MustElement("#guestbooks___guestbook-form textarea[name='text']").MustInput(`Сheck оut tһеse $1500 payouts һere right nоw at https://reward-hub.example`)
	page.MustElement("#guestbooks___guestbook-form input[type='submit']").MustClick()
	time.Sleep(300 * time.Millisecond)

	page.MustNavigate(publicURL)
	waitForGuestbook(page)
	page.MustElement("#guestbooks___guestbook-form input[name='name']").MustInput("FalsePositiveCandidate")
	page.MustElement("#guestbooks___guestbook-form input[name='website']").MustInput("https://seo-rank.example")
	page.MustElement("#guestbooks___guestbook-form textarea[name='text']").MustInput(`Buy 10,000 high DA dofollow backlinks for $29 at [url=https://seo-rank.example]Cheap SEO[/url]!`)
	page.MustElement("#guestbooks___guestbook-form input[type='submit']").MustClick()
	time.Sleep(300 * time.Millisecond)

	// 4. Verify dashboard list shows "3 suspected spam" badge.
	page.MustNavigate(testBaseURL + "/admin/").MustWaitLoad()
	if !strings.Contains(strings.ToLower(page.MustElement("body").MustText()), "3 suspected spam") {
		t.Fatal("expected '3 suspected spam' badge on /admin/ guestbook list")
	}

	// 5. Open Review Messages page, approve FalsePositiveCandidate, test single-message "Mark as Spam" modal, and bulk-mark VIPCasinoBot.
	adminGuestbookURL := fmt.Sprintf("%s/admin/guestbook/%d", testBaseURL, book.ID)
	page.MustNavigate(adminGuestbookURL).MustWaitLoad()
	bodyTextLower := strings.ToLower(page.MustElement("body").MustText())
	for _, want := range []string{"3 messages held as suspected spam", "spam filter on", "suspected spam"} {
		if !strings.Contains(bodyTextLower, want) {
			t.Fatalf("expected %q on Review Messages page", want)
		}
	}

	var fpMsg, singleSpamMsg, casinoMsg Message
	if err := db.Where("guestbook_id = ? AND name = ?", book.ID, "FalsePositiveCandidate").First(&fpMsg).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("guestbook_id = ? AND name = ?", book.ID, "SingleSpamModalBot").First(&singleSpamMsg).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("guestbook_id = ? AND name = ?", book.ID, "VIPCasinoBot").First(&casinoMsg).Error; err != nil {
		t.Fatal(err)
	}

	approveSelector := fmt.Sprintf("form[action='/admin/guestbook/%d/message/%d/approve']", book.ID, fpMsg.ID)
	submitBrowserForm(page, approveSelector)

	bodyAfterApprove := page.MustElement("body").MustText()
	if !strings.Contains(bodyAfterApprove, "2 messages held as suspected spam") {
		t.Fatal("expected suspected spam count to drop to 2 after approving false positive")
	}

	// Verify per-message Spam button shows "Mark as Spam" modal (not "Confirm Deletion") and submits cleanly.
	singleSpamBtnSelector := fmt.Sprintf("form[action='/admin/guestbook/%d/message/%d/spam'] button[type='submit']", book.ID, singleSpamMsg.ID)
	page.MustElement(singleSpamBtnSelector).MustClick()
	modalDialogText := page.MustElement("#confirm-btn").MustParent().MustParent().MustText()
	if !strings.Contains(modalDialogText, "Mark as Spam") || strings.Contains(modalDialogText, "Confirm Deletion") {
		t.Fatalf("expected per-message Spam button to open 'Mark as Spam' modal, got: %q", modalDialogText)
	}
	page.MustElement("#confirm-btn").MustClick()
	page.MustWait(`() => !document.body.textContent.includes("SingleSpamModalBot")`)

	// Bulk-mark VIPCasinoBot as spam via modal.
	var statBefore SpamModelStat
	if err := db.Where("admin_user_id = ?", user.ID).First(&statBefore).Error; err != nil {
		t.Fatal(err)
	}
	casinoCheckboxSelector := fmt.Sprintf(".message-checkbox[data-message-id='%d']", casinoMsg.ID)
	page.MustElement(casinoCheckboxSelector).MustClick()
	page.MustElement("#bulk-spam-btn").MustClick()
	page.MustElement("#confirm-bulk-spam").MustClick()
	page.MustWait(`() => !document.body.textContent.includes("VIPCasinoBot")`)
	page.MustNavigate(adminGuestbookURL).MustWaitLoad()
	if strings.Contains(page.MustElement("body").MustText(), "VIPCasinoBot") {
		t.Fatal("VIPCasinoBot still visible after bulk mark spam")
	}

	var statAfter SpamModelStat
	if err := db.Where("admin_user_id = ?", user.ID).First(&statAfter).Error; err != nil {
		t.Fatal(err)
	}
	if statAfter.SpamDocs != statBefore.SpamDocs+1 {
		t.Fatalf("expected owner SpamDocs to increment by 1 after bulk spam, got %d -> %d", statBefore.SpamDocs, statAfter.SpamDocs)
	}

	// 6. Verify User Settings -> notify_spam checkbox defaults to unchecked and persists when checked.
	page.MustNavigate(testBaseURL + "/admin/settings").MustWaitLoad()
	if page.MustElement("#notify_spam").MustProperty("checked").Bool() {
		t.Fatal("expected #notify_spam to default to unchecked")
	}
	page.MustElement("#email-settings-form input[name='email']").MustInput("spam-journey@example.test")
	page.MustElement("#notify").MustClick()
	page.MustElement("#notify_spam").MustClick()
	submitBrowserForm(page, "#email-settings-form")
	page.MustNavigate(testBaseURL + "/admin/settings").MustWaitLoad()
	if !page.MustElement("#notify_spam").MustProperty("checked").Bool() {
		t.Fatal("expected #notify_spam to remain checked after saving settings")
	}

	// 7. Disable spam filter in Guestbook Settings and verify badge updates to "Spam filter off".
	page.MustNavigate(fmt.Sprintf("%s/admin/guestbook/%d/edit", testBaseURL, book.ID)).MustWaitLoad()
	page.MustElement("#spamFilterEnabled").MustClick()
	submitBrowserForm(page, "#guestbook-edit-form")
	page.MustNavigate(adminGuestbookURL).MustWaitLoad()
	if !strings.Contains(strings.ToLower(page.MustElement("body").MustText()), "spam filter off") {
		t.Fatal("expected 'Spam filter off' badge after disabling per-guestbook spam filter")
	}
}

func TestSpamFilterMobileViewportAndOptInHint(t *testing.T) {
	seedGlobalBaselineForTest(t)
	resetTestRouter()

	page := browser.MustPage(testBaseURL).Timeout(60 * time.Second)
	defer page.MustClose()
	page.MustSetViewport(390, 1080, 2, true)

	username := fmt.Sprintf("spam_mobile_%d", time.Now().UnixNano())
	password := "mobile-spam-password"

	page.MustNavigate(testBaseURL + "/admin/signup").MustWaitLoad()
	page.MustElement("input[name='username']").MustInput(username)
	page.MustElement("input[name='password']").MustInput(password)
	page.MustElement("input[type='checkbox']").MustClick()
	submitBrowserForm(page, "form.auth-form")

	page.MustNavigate(testBaseURL + "/admin/guestbook/new").MustWaitLoad()
	if btn, err := page.Timeout(2 * time.Second).Element("#accept-cookies"); err == nil && btn != nil {
		_ = btn.Click("left", 1)
	}
	page.MustElement("input[name='websiteURL']").MustInput("https://cozy-shrine.neocities.org")
	submitBrowserForm(page, "#guestbook-edit-form")

	var user AdminUser
	if err := db.Where("username = ?", username).First(&user).Error; err != nil {
		t.Fatal(err)
	}
	var book Guestbook
	if err := db.Where("admin_user_id = ?", user.ID).First(&book).Error; err != nil {
		t.Fatal(err)
	}

	publicURL := fmt.Sprintf("%s/guestbook/%d", testBaseURL, book.ID)
	page.MustNavigate(publicURL)
	waitForGuestbook(page)
	page.MustElement("#guestbooks___guestbook-form input[name='name']").MustInput("clover")
	page.MustElement("#guestbooks___guestbook-form textarea[name='text']").MustInput("hi!! love your cozy autumn pixel art layout so much <3")
	page.MustElement("#guestbooks___guestbook-form input[type='submit']").MustClick()
	page.MustWait(`() => document.querySelector("#guestbooks___guestbook-messages-container")?.textContent.includes("cozy autumn pixel art")`)

	page.MustNavigate(publicURL)
	waitForGuestbook(page)
	longURLSpam := `Claim $3000 free spins welcome bonus right now at https://super-long-unbroken-casino-promotion-mirror-domain-example.example/welcome/bonus/claim/instant-crypto-payout-2026-vip-jackpot-spins <a href="https://casino.example">Mega Casino</a>!`
	page.MustElement("#guestbooks___guestbook-form input[name='name']").MustInput("VIPCasinoBot")
	page.MustElement("#guestbooks___guestbook-form textarea[name='text']").MustInput(longURLSpam)
	page.MustElement("#guestbooks___guestbook-form input[type='submit']").MustClick()
	page.MustWait(`() => document.querySelector("#guestbooks___guestbook-form textarea[name='text']")?.value === ""`)

	adminGuestbookURL := fmt.Sprintf("%s/admin/guestbook/%d", testBaseURL, book.ID)
	page.MustNavigate(adminGuestbookURL).MustWaitLoad()
	page.MustEval(`() => { const b = document.getElementById('cookie-banner'); if (b) b.style.display = 'none'; }`)

	hintAttr := page.MustElement("[data-spam-alert-hint]").MustAttribute("data-spam-alert-hint")
	if hintAttr == nil || (*hintAttr != "opt-in" && *hintAttr != "unavailable") {
		t.Fatalf("expected [data-spam-alert-hint] on auto-approved guestbook, got %v", hintAttr)
	}

	overflow := page.MustEval(`() => {
		const p = document.querySelector('.message-suspected-spam p');
		return {
			innerWidth: window.innerWidth,
			docScrollWidth: document.documentElement.scrollWidth,
			paraScrollWidth: p ? p.scrollWidth : -1,
			paraClientWidth: p ? p.clientWidth : -1
		};
	}`)
	docScrollWidth := overflow.Get("docScrollWidth").Int()
	innerWidth := overflow.Get("innerWidth").Int()
	paraScrollWidth := overflow.Get("paraScrollWidth").Int()
	paraClientWidth := overflow.Get("paraClientWidth").Int()
	if paraScrollWidth > paraClientWidth || docScrollWidth > innerWidth {
		t.Fatalf("mobile horizontal overflow detected: innerWidth=%d docScrollWidth=%d paraClientWidth=%d paraScrollWidth=%d",
			innerWidth, docScrollWidth, paraClientWidth, paraScrollWidth)
	}

	if outPath := os.Getenv("SPAM_MOBILE_SCREENSHOT_OUT"); outPath != "" {
		time.Sleep(350 * time.Millisecond)
		img, err := page.Screenshot(true, &proto.PageCaptureScreenshot{Format: proto.PageCaptureScreenshotFormatPng})
		if err != nil {
			t.Fatalf("screenshot: %v", err)
		}
		if err := os.WriteFile(outPath, img, 0o644); err != nil {
			t.Fatalf("write screenshot: %v", err)
		}
	}

	// Dismiss both blue info callouts via their × buttons and verify persistence across reload in localStorage.
	page.MustElement(`[data-dismissible-callout="spam-alert-hint"] .callout-dismiss`).MustClick()
	page.MustElement(`[data-dismissible-callout="review-messages-tip"] .callout-dismiss`).MustClick()
	hiddenImmediate := page.MustEval(`() => ({
		alertHidden: document.querySelector('[data-dismissible-callout="spam-alert-hint"]')?.offsetParent === null,
		tipHidden: document.querySelector('[data-dismissible-callout="review-messages-tip"]')?.offsetParent === null,
		warningVisible: document.querySelector('.callout-warning')?.offsetParent !== null
	})`)
	if !hiddenImmediate.Get("alertHidden").Bool() || !hiddenImmediate.Get("tipHidden").Bool() || !hiddenImmediate.Get("warningVisible").Bool() {
		t.Fatalf("unexpected callout visibility right after dismiss: %s", hiddenImmediate.String())
	}

	page.MustNavigate(adminGuestbookURL).MustWaitLoad()
	hiddenAfterReload := page.MustEval(`() => ({
		alertHidden: document.querySelector('[data-dismissible-callout="spam-alert-hint"]')?.offsetParent === null,
		tipHidden: document.querySelector('[data-dismissible-callout="review-messages-tip"]')?.offsetParent === null,
		warningVisible: document.querySelector('.callout-warning')?.offsetParent !== null
	})`)
	if !hiddenAfterReload.Get("alertHidden").Bool() || !hiddenAfterReload.Get("tipHidden").Bool() || !hiddenAfterReload.Get("warningVisible").Bool() {
		t.Fatalf("dismissed callouts did not stay hidden across reload: %s", hiddenAfterReload.String())
	}
	if outPath := os.Getenv("SPAM_MOBILE_DISMISSED_SCREENSHOT_OUT"); outPath != "" {
		page.MustEval(`() => { const b = document.getElementById('cookie-banner'); if (b) b.style.display = 'none'; }`)
		time.Sleep(350 * time.Millisecond)
		img, err := page.Screenshot(true, &proto.PageCaptureScreenshot{Format: proto.PageCaptureScreenshotFormatPng})
		if err != nil {
			t.Fatalf("dismissed screenshot: %v", err)
		}
		if err := os.WriteFile(outPath, img, 0o644); err != nil {
			t.Fatalf("write dismissed screenshot: %v", err)
		}
	}
}
