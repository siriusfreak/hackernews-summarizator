package bot

// Telegram update wire format — minimal fields we actually need.
// See https://core.telegram.org/bots/api#update
type Update struct {
	UpdateID          int64    `json:"update_id"`
	Message           *Message `json:"message,omitempty"`
	EditedMessage     *Message `json:"edited_message,omitempty"`
	ChannelPost       *Message `json:"channel_post,omitempty"`
	EditedChannelPost *Message `json:"edited_channel_post,omitempty"`
	// CallbackQuery is a press of an inline button (the research button under
	// a feed post).
	CallbackQuery *CallbackQuery `json:"callback_query,omitempty"`
}

// firstMessage returns whichever message-shaped field is populated.
// We treat edits the same as fresh posts.
func (u Update) firstMessage() *Message {
	switch {
	case u.Message != nil:
		return u.Message
	case u.ChannelPost != nil:
		return u.ChannelPost
	case u.EditedMessage != nil:
		return u.EditedMessage
	case u.EditedChannelPost != nil:
		return u.EditedChannelPost
	}
	return nil
}

type Message struct {
	MessageID       int64    `json:"message_id"`
	From            *User    `json:"from,omitempty"`
	Chat            Chat     `json:"chat"`
	Date            int64    `json:"date"`
	Text            string   `json:"text,omitempty"`
	Entities        []Entity `json:"entities,omitempty"`
	Caption         string   `json:"caption,omitempty"`
	CaptionEntities []Entity `json:"caption_entities,omitempty"`
}

type User struct {
	ID    int64 `json:"id"`
	IsBot bool  `json:"is_bot"`
}

type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"` // "private" | "group" | "supergroup" | "channel"
}

type Entity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
	URL    string `json:"url,omitempty"` // only for "text_link"
}

// CallbackQuery is an inline-button press.
// See https://core.telegram.org/bots/api#callbackquery
type CallbackQuery struct {
	ID   string `json:"id"`
	From User   `json:"from"`
	// Message is the post the button is attached to. For a post Telegram no
	// longer returns in full it is an InaccessibleMessage — date 0, but chat
	// and message_id still set, which is all the handler reads. nil for
	// buttons on inline-mode messages.
	Message *Message `json:"message,omitempty"`
	Data    string   `json:"data,omitempty"`
}
