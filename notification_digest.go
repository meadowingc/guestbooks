package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"guestbook/constants"

	"gorm.io/gorm"
)

const notificationInterval = 40 * time.Minute

// Called in the message write transaction so concurrent posts cannot both
// send immediately. Only the first deferred post needs to update the window.
func reserveNotification(tx *gorm.DB, message Message, now time.Time) (bool, error) {
	var window NotificationWindow
	if err := tx.Where("guestbook_id = ?", message.GuestbookID).Find(&window).Error; err != nil {
		return false, err
	}
	if window.FirstPendingID != 0 {
		return false, nil
	}
	if window.DueAt > now.Unix() {
		return false, tx.Model(&window).Update("first_pending_id", message.ID).Error
	}
	due := now.Add(notificationInterval).Unix()
	if window.GuestbookID == 0 {
		window = NotificationWindow{GuestbookID: message.GuestbookID, DueAt: due}
		return true, tx.Create(&window).Error
	}
	return true, tx.Model(&window).Update("due_at", due).Error
}

type notificationDigest struct {
	book     Guestbook
	owner    AdminUser
	messages []Message
	total    int64
}

// Claim a due window under the same writer lock as submissions. Never hold
// that lock while contacting the mail provider.
func claimDigest(tx *gorm.DB, bookID uint, now time.Time) (notificationDigest, error) {
	var digest notificationDigest
	var window NotificationWindow
	result := tx.Where("guestbook_id = ? AND due_at <= ?", bookID, now.Unix()).Find(&window)
	if result.Error != nil || result.RowsAffected == 0 {
		return digest, result.Error
	}
	if window.FirstPendingID == 0 {
		return digest, tx.Delete(&window).Error
	}
	if err := tx.Select("id", "admin_user_id", "website_url").Where("id = ?", bookID).Find(&digest.book).Error; err != nil {
		return digest, err
	}
	if err := tx.Select("email", "email_verified", "email_notifications", "email_notify_spam").
		Where("id = ?", digest.book.AdminUserID).Find(&digest.owner).Error; err != nil {
		return digest, err
	}
	if digest.book.ID == 0 || !digest.owner.notificationsEnabled() {
		return digest, tx.Delete(&window).Error
	}
	pending := tx.Model(&Message{}).
		Where("guestbook_id = ? AND id >= ? AND parent_message_id IS NULL AND spam_status != ?", bookID, window.FirstPendingID, SpamStatusSpam)
	if !digest.owner.EmailNotifySpam {
		pending = pending.Where("spam_status != ?", SpamStatusSuspected)
	}
	if err := pending.Count(&digest.total).Error; err != nil {
		return digest, err
	}
	if digest.total == 0 {
		return digest, tx.Delete(&window).Error
	}
	if err := pending.Select("id", "name", "text", "website", "approved", "spam_status").
		Order("id DESC").Limit(3).Find(&digest.messages).Error; err != nil {
		return digest, err
	}
	window.FirstPendingID = 0
	window.DueAt = now.Add(notificationInterval).Unix()
	return digest, tx.Model(&window).Select("first_pending_id", "due_at").Updates(&window).Error
}

func (d notificationDigest) mail() (string, string) {
	link := fmt.Sprintf("%s/admin/guestbook/%d", PublicURL(), d.book.ID)
	subject := fmt.Sprintf("[Guestbooks] %d new messages on '%s'", d.total, d.book.WebsiteURL)
	if d.total == 1 {
		subject = fmt.Sprintf("[Guestbooks] New message on '%s'", d.book.WebsiteURL)
	}
	var body strings.Builder
	fmt.Fprintf(&body, "New messages on your guestbook '%s' (newest first):\n", d.book.WebsiteURL)
	for _, message := range d.messages {
		fmt.Fprintf(&body, "\nFrom: %s\n", message.Name)
		if message.Website != nil {
			fmt.Fprintf(&body, "Website: %s\n", *message.Website)
		}
		if message.IsSuspectedSpam() {
			body.WriteString("[Suspected Spam]\n")
		}
		fmt.Fprintf(&body, "===BEGIN MESSAGE===\n%s\n===END MESSAGE===\n", message.Text)
		if !message.Approved {
			fmt.Fprintf(&body, "Needs approval: %s/message/%d/edit\n", link, message.ID)
		}
	}
	if more := d.total - int64(len(d.messages)); more > 0 {
		fmt.Fprintf(&body, "\nYou have %d more on this guestbook.\n", more)
	}
	fmt.Fprintf(&body, "\nView all messages: %s\n", link)
	if appConfig.SupportURL != "" {
		fmt.Fprintf(&body, "Support: %s\n", appConfig.SupportURL)
	}
	return subject, body.String()
}

func flushNotificationDigests(ctx context.Context, now time.Time) {
	database := db.WithContext(ctx)
	var ids []uint
	if err := database.Model(&NotificationWindow{}).Where("due_at <= ?", now.Unix()).Pluck("guestbook_id", &ids).Error; err != nil {
		log.Printf("Find due notifications: %v", err)
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		var digest notificationDigest
		err := writeTransaction(database, func(tx *gorm.DB) error {
			var err error
			digest, err = claimDigest(tx, id, now)
			return err
		})
		if err != nil {
			log.Printf("Prepare digest for guestbook=%d: %v", id, err)
			continue
		}
		if digest.total == 0 {
			continue
		}
		subject, body := digest.mail()
		if err := queueMail(fmt.Sprintf("digest for guestbook=%d", id), func(ctx context.Context) error {
			return SendMailContext(ctx, []string{digest.owner.Email}, subject, body)
		}); err != nil {
			log.Printf("Queue digest for guestbook=%d: %s", id, safeMailError(err))
		}
	}
}

func startNotificationDigests(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	if constants.DEBUG_MODE || !emailDeliveryEnabled() {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			flushNotificationDigests(ctx, time.Now())
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return done
}
