package lineworks

import (
	"time"

	lw "github.com/nextlevelbuilder/goclaw/internal/lineworks"
)

func ClientAdapter(c *lw.Client) botClient { return &clientAdapter{Client: c} }

// ForgetSent is what a new request from asker does.
func (c *Channel) ForgetSent(chatID, asker string) { c.forgetSent(chatID, asker) }

// Age makes asker's current request an hour old.
func (c *Channel) Age(chatID, asker string) {
	c.requestState(chatID, asker).at = time.Now().Add(-time.Hour)
}

// SetFilesTimeout shortens the time all uploads of a reply may take.
func (c *Channel) SetFilesTimeout(d time.Duration) { c.filesTimeout = d }

// RememberAsker records what an inbound group message would.
func (c *Channel) RememberAsker(chatID, userID string) {
	c.groupChats.Store(chatID, struct{}{})
	c.newRequest(chatID, userID)
}
