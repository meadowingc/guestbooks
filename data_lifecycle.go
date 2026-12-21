package main

import (
	"errors"
	"fmt"

	"gorm.io/gorm"
)

var ErrInvalidMessageSelection = errors.New("invalid message selection")
var ErrAccountHasForeignReplies = errors.New("account messages have replies in other guestbooks")
var ErrAccountChanged = errors.New("account changed during deletion")
var ErrAdminSessionInvalid = errors.New("admin session is no longer valid")
var ErrSpamReplyNotAllowed = errors.New("cannot mark an owner reply as spam")
var ErrSpamOrphanReplySelected = errors.New("cannot mark an owner reply as spam without its parent message")

func activeGuestbooksQuery(tx *gorm.DB) *gorm.DB {
	return tx.Model(&Guestbook{}).Where(`EXISTS (
		SELECT 1 FROM admin_users AS owner
		WHERE owner.id = guestbooks.admin_user_id AND owner.deleted_at IS NULL
	)`)
}

// Pending messages remain visible to moderation; only ancestor visibility is scoped.
func activeMessagesQuery(tx *gorm.DB) *gorm.DB {
	return tx.Model(&Message{}).
		Where(`EXISTS (
			SELECT 1 FROM guestbooks AS book
			JOIN admin_users AS owner ON owner.id = book.admin_user_id AND owner.deleted_at IS NULL
			WHERE book.id = messages.guestbook_id AND book.deleted_at IS NULL
		)`).
		Where(`(messages.parent_message_id IS NULL OR EXISTS (
			SELECT 1 FROM messages AS root
			WHERE root.id = messages.parent_message_id
			AND root.guestbook_id = messages.guestbook_id
			AND root.parent_message_id IS NULL AND root.deleted_at IS NULL
		))`)
}

func requireActiveGuestbook(tx *gorm.DB, guestbookID uint) error {
	if guestbookID == 0 {
		return gorm.ErrRecordNotFound
	}
	var book Guestbook
	return activeGuestbooksQuery(tx).Select("guestbooks.id").
		Where("guestbooks.id = ?", guestbookID).First(&book).Error
}

func deduplicateMessageIDs(messageIDs []uint) ([]uint, map[uint]bool, error) {
	if len(messageIDs) == 0 {
		return nil, nil, ErrInvalidMessageSelection
	}
	selected := make(map[uint]bool, len(messageIDs))
	ids := make([]uint, 0, len(messageIDs))
	for _, id := range messageIDs {
		if id == 0 {
			return nil, nil, ErrInvalidMessageSelection
		}
		if !selected[id] {
			selected[id] = true
			ids = append(ids, id)
		}
	}
	return ids, selected, nil
}

func softDeleteMessages(guestbookID uint, messageIDs []uint) error {
	ids, selected, err := deduplicateMessageIDs(messageIDs)
	if err != nil {
		return err
	}
	return writeTransaction(db, func(tx *gorm.DB) error {
		return softDeleteMessagesTx(tx, guestbookID, ids, selected)
	})
}

func softDeleteMessagesTx(tx *gorm.DB, guestbookID uint, ids []uint, selected map[uint]bool) error {
	if err := requireActiveGuestbook(tx, guestbookID); err != nil {
		return err
	}
	for start := 0; start < len(ids); start += 500 {
		batch := ids[start:min(start+500, len(ids))]
		var count int64
		if err := activeMessagesQuery(tx).Where("messages.guestbook_id = ? AND messages.id IN ?", guestbookID, batch).
			Count(&count).Error; err != nil {
			return err
		}
		if count != int64(len(batch)) {
			return ErrInvalidMessageSelection
		}
	}

	// Include deleted intermediate ancestors so even historical deep replies cascade.
	var messages []Message
	if err := tx.Unscoped().Select("id", "parent_message_id", "deleted_at").
		Where("guestbook_id = ?", guestbookID).Find(&messages).Error; err != nil {
		return err
	}
	children := make(map[uint][]uint)
	active := make(map[uint]bool, len(messages))
	for _, message := range messages {
		active[message.ID] = !message.DeletedAt.Valid
		if message.ParentMessageID != nil {
			children[*message.ParentMessageID] = append(children[*message.ParentMessageID], message.ID)
		}
	}
	for i := 0; i < len(ids); i++ {
		for _, child := range children[ids[i]] {
			if !selected[child] {
				selected[child] = true
				ids = append(ids, child)
			}
		}
	}
	deletions := make([]uint, 0, len(ids))
	for _, id := range ids {
		if active[id] {
			deletions = append(deletions, id)
		}
	}
	for start := 0; start < len(deletions); start += 500 {
		batch := deletions[start:min(start+500, len(deletions))]
		result := tx.Where("guestbook_id = ? AND id IN ?", guestbookID, batch).Delete(&Message{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != int64(len(batch)) {
			return fmt.Errorf("message deletion affected %d rows, expected %d", result.RowsAffected, len(batch))
		}
	}
	return nil
}

func requireOwnedActiveGuestbook(tx *gorm.DB, adminUserID uint, guestbookID uint) error {
	if adminUserID == 0 || guestbookID == 0 {
		return gorm.ErrRecordNotFound
	}
	var book Guestbook
	return activeGuestbooksQuery(tx).Select("guestbooks.id").
		Where("guestbooks.id = ? AND guestbooks.admin_user_id = ?", guestbookID, adminUserID).
		First(&book).Error
}

func loadOwnedSelectedMessagesTx(tx *gorm.DB, guestbookID uint, ids []uint) ([]Message, error) {
	selectedMsgs := make([]Message, 0, len(ids))
	for start := 0; start < len(ids); start += 500 {
		batch := ids[start:min(start+500, len(ids))]
		var batchMsgs []Message
		if err := activeMessagesQuery(tx).
			Where("messages.guestbook_id = ? AND messages.id IN ?", guestbookID, batch).
			Order("messages.id asc").
			Find(&batchMsgs).Error; err != nil {
			return nil, err
		}
		if len(batchMsgs) != len(batch) {
			return nil, ErrInvalidMessageSelection
		}
		selectedMsgs = append(selectedMsgs, batchMsgs...)
	}
	return selectedMsgs, nil
}

func approveMessagesWithHamTraining(adminUserID uint, guestbookID uint, messageIDs []uint) error {
	ids, _, err := deduplicateMessageIDs(messageIDs)
	if err != nil {
		return err
	}
	return writeTransaction(db, func(tx *gorm.DB) error {
		if err := requireOwnedActiveGuestbook(tx, adminUserID, guestbookID); err != nil {
			return err
		}
		messages, err := loadOwnedSelectedMessagesTx(tx, guestbookID, ids)
		if err != nil {
			return err
		}
		for _, msg := range messages {
			shouldTrainHam := msg.ParentMessageID == nil &&
				(!msg.Approved || msg.SpamStatus == SpamStatusSuspected || msg.SpamStatus == SpamStatusSpam)
			if msg.Approved && !shouldTrainHam {
				continue
			}
			updates := map[string]any{"approved": true}
			if shouldTrainHam {
				updates["spam_status"] = SpamStatusHam
			}
			res := tx.Model(&Message{}).Where("id = ? AND guestbook_id = ?", msg.ID, guestbookID).Updates(updates)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return ErrInvalidMessageSelection
			}
			if shouldTrainHam {
				if err := recordMessageSpamVerdictTx(tx, adminUserID, msg, SpamStatusHam); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func markMessagesSpamAndDelete(adminUserID uint, guestbookID uint, messageIDs []uint) error {
	ids, _, err := deduplicateMessageIDs(messageIDs)
	if err != nil {
		return err
	}
	return writeTransaction(db, func(tx *gorm.DB) error {
		if err := requireOwnedActiveGuestbook(tx, adminUserID, guestbookID); err != nil {
			return err
		}
		messages, err := loadOwnedSelectedMessagesTx(tx, guestbookID, ids)
		if err != nil {
			return err
		}
		visitorIDs := make([]uint, 0, len(messages))
		visitorSelected := make(map[uint]bool, len(messages))
		for _, msg := range messages {
			if msg.ParentMessageID != nil {
				continue
			}
			visitorIDs = append(visitorIDs, msg.ID)
			visitorSelected[msg.ID] = true
		}
		if len(visitorIDs) == 0 {
			return ErrSpamReplyNotAllowed
		}
		for _, msg := range messages {
			if msg.ParentMessageID != nil {
				if !visitorSelected[*msg.ParentMessageID] {
					return ErrSpamOrphanReplySelected
				}
				continue
			}
			res := tx.Model(&Message{}).
				Where("id = ? AND guestbook_id = ?", msg.ID, guestbookID).
				Updates(map[string]any{"approved": false, "spam_status": SpamStatusSpam})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return ErrInvalidMessageSelection
			}
			if err := recordMessageSpamVerdictTx(tx, adminUserID, msg, SpamStatusSpam); err != nil {
				return err
			}
		}
		return softDeleteMessagesTx(tx, guestbookID, visitorIDs, visitorSelected)
	})
}

// createGuestbookForSession inserts the guestbook only while the owner's
// session still exists. Sharing the write lock with hardDeleteAccount ensures a
// concurrent account deletion either sees the new guestbook or prevents it.
func createGuestbookForSession(user *AdminUser, guestbook *Guestbook) error {
	return writeTransaction(db, func(tx *gorm.DB) error {
		var owners int64
		if err := tx.Model(&AdminUser{}).Where("id = ? AND session_token = ?", user.ID, user.SessionToken).
			Count(&owners).Error; err != nil {
			return err
		}
		if owners != 1 {
			return ErrAdminSessionInvalid
		}
		guestbook.AdminUserID = user.ID
		return tx.Create(guestbook).Error
	})
}

// hardDeleteAccount permanently removes the account, its guestbooks and every
// message in them, including soft-deleted rows. The password hash and session
// token guard against deleting an account whose credentials changed meanwhile.
func hardDeleteAccount(user *AdminUser) ([]uint, error) {
	var guestbookIDs []uint
	err := writeTransaction(db, func(tx *gorm.DB) error {
		guestbookIDs = nil
		if err := tx.Unscoped().Model(&Guestbook{}).Where("admin_user_id = ?", user.ID).
			Pluck("id", &guestbookIDs).Error; err != nil {
			return err
		}
		if len(guestbookIDs) > 0 {
			ownedMessages := tx.Unscoped().Model(&Message{}).Select("id").Where("guestbook_id IN ?", guestbookIDs)
			var foreignReplies int64
			if err := tx.Unscoped().Model(&Message{}).
				Where("guestbook_id NOT IN ? AND parent_message_id IN (?)", guestbookIDs, ownedMessages).
				Count(&foreignReplies).Error; err != nil {
				return err
			}
			if foreignReplies != 0 {
				return ErrAccountHasForeignReplies
			}
			if tx.Migrator().HasTable(&SpamTrainingVote{}) {
				if err := tx.Where("message_id IN (?)", ownedMessages).Delete(&SpamTrainingVote{}).Error; err != nil {
					return err
				}
			}
			if err := tx.Where("guestbook_id IN ?", guestbookIDs).Delete(&NotificationWindow{}).Error; err != nil {
				return err
			}
			if err := tx.Unscoped().Where("guestbook_id IN ?", guestbookIDs).Delete(&Message{}).Error; err != nil {
				return err
			}
			if err := tx.Unscoped().Where("admin_user_id = ?", user.ID).Delete(&Guestbook{}).Error; err != nil {
				return err
			}
		}
		if tx.Migrator().HasTable(&SpamTrainingVote{}) {
			if err := tx.Where("admin_user_id = ?", user.ID).Delete(&SpamTrainingVote{}).Error; err != nil {
				return err
			}
		}
		if tx.Migrator().HasTable(&SpamToken{}) {
			if err := tx.Where("admin_user_id = ?", user.ID).Delete(&SpamToken{}).Error; err != nil {
				return err
			}
		}
		if tx.Migrator().HasTable(&SpamModelStat{}) {
			if err := tx.Where("admin_user_id = ?", user.ID).Delete(&SpamModelStat{}).Error; err != nil {
				return err
			}
		}
		result := tx.Unscoped().
			Where("id = ? AND password_hash = ? AND session_token = ?", user.ID, string(user.PasswordHash), user.SessionToken).
			Delete(&AdminUser{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrAccountChanged
		}

		var remaining int64
		if len(guestbookIDs) > 0 {
			if err := tx.Unscoped().Model(&Message{}).Where("guestbook_id IN ?", guestbookIDs).Count(&remaining).Error; err != nil {
				return err
			}
			if remaining != 0 {
				return fmt.Errorf("account deletion left %d messages", remaining)
			}
		}
		if err := tx.Unscoped().Model(&Guestbook{}).Where("admin_user_id = ?", user.ID).Count(&remaining).Error; err != nil {
			return err
		}
		if remaining != 0 {
			return fmt.Errorf("account deletion left %d guestbooks", remaining)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return guestbookIDs, nil
}

func softDeleteGuestbook(guestbookID uint) error {
	return writeTransaction(db, func(tx *gorm.DB) error {
		if err := requireActiveGuestbook(tx, guestbookID); err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&Message{}).Where("guestbook_id = ?", guestbookID).Count(&count).Error; err != nil {
			return err
		}
		result := tx.Where("guestbook_id = ?", guestbookID).Delete(&Message{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != count {
			return fmt.Errorf("guestbook message deletion affected %d rows, expected %d", result.RowsAffected, count)
		}
		if err := tx.Where("guestbook_id = ?", guestbookID).Delete(&NotificationWindow{}).Error; err != nil {
			return err
		}
		result = tx.Where("id = ?", guestbookID).Delete(&Guestbook{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
}
