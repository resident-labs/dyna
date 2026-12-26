package contract

import "time"

const (
	MethodQuestionAsk      Method = "question.ask"
	MethodQuestionAnswer   Method = "question.answer"
	MethodQuestionWithdraw Method = "question.withdraw"
	MethodQuestionList     Method = "question.list"
)

// QuestionState is where a question stands. The session that asked can withdraw it, and a close withdraws what is still pending.
type QuestionState string

const (
	QuestionStatePending   QuestionState = "pending"
	QuestionStateAnswered  QuestionState = "answered"
	QuestionStateWithdrawn QuestionState = "withdrawn"
)

// Question is one question a session asked the owner, under its ask-owner grant.
type Question struct {
	ID       QuestionID    `json:"id"`
	Room     RoomID        `json:"room"`
	Session  SessionID     `json:"session"`
	Text     string        `json:"text"`
	State    QuestionState `json:"state"`
	Answer   string        `json:"answer,omitempty"`
	Asked    time.Time     `json:"asked"`
	Answered time.Time     `json:"answered,omitzero"`
	// Meanwhile is what the session does while it waits, or with Blocked, why it can do nothing. A question from before
	// it was required has none.
	Meanwhile string `json:"meanwhile,omitempty"`
	Blocked   bool   `json:"blocked,omitempty"`
}

// QuestionAskRequest needs Meanwhile: a question never becomes a stop. Blocked says nothing safe is left to do until the
// answer, and Meanwhile then says why.
type QuestionAskRequest struct {
	Text      string `json:"text"`
	Meanwhile string `json:"meanwhile"`
	Blocked   bool   `json:"blocked,omitempty"`
	ClientID  string `json:"clientId,omitempty"`
}
type QuestionAskResponse struct {
	Question Question `json:"question"`
}

// QuestionAnswerRequest answers a question. Home is where the owner answered, so the session's reply goes there: the
// room feed, or the session's DM when it is empty.
type QuestionAnswerRequest struct {
	Home Conversation `json:"home,omitzero"`
	ID   QuestionID   `json:"id"`
	Text string       `json:"text"`
}
type QuestionAnswerResponse struct{}

// QuestionWithdrawRequest takes back a waiting question. Nobody is woken.
type QuestionWithdrawRequest struct {
	ID QuestionID `json:"id"`
}
type QuestionWithdrawResponse struct{}

// QuestionListRequest names a room. A session may omit it for its own.
type QuestionListRequest struct {
	Room RoomID `json:"room,omitempty"`
}

// QuestionListResponse holds every waiting question and the newest answered ones.
type QuestionListResponse struct {
	Questions []Question `json:"questions"`
}

type QuestionAsked struct {
	ID        QuestionID `json:"id"`
	Session   SessionID  `json:"session"`
	Text      string     `json:"text"`
	Meanwhile string     `json:"meanwhile,omitempty"`
	Blocked   bool       `json:"blocked,omitempty"`
}

// QuestionAnswered is a question answered. It carries the question too, so the delivery reads alone.
type QuestionAnswered struct {
	ID       QuestionID `json:"id"`
	Session  SessionID  `json:"session"`
	Question string     `json:"question"`
	Answer   string     `json:"answer"`
}
type QuestionWithdrawn struct {
	ID      QuestionID `json:"id"`
	Session SessionID  `json:"session"`
}

func (QuestionAsked) EventType() EventType     { return "question.asked" }
func (QuestionAsked) isEventBody()             {}
func (QuestionAnswered) EventType() EventType  { return "question.answered" }
func (QuestionAnswered) isEventBody()          {}
func (QuestionWithdrawn) EventType() EventType { return "question.withdrawn" }
func (QuestionWithdrawn) isEventBody()         {}
