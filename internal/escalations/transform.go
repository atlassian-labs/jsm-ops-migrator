package escalations

// rulePayload is one rule of the escalation an item creates: a PagerDuty
// user, and the minutes after which the user is notified. It holds the
// PagerDuty user and not the account, which is the result of the user's item
// when apply reaches the call, so it is the one the admin approved.
type rulePayload struct {
	Delay int    `json:"delay"`
	User  string `json:"user"`
}

// repeatPayload is how the escalation an item creates repeats.
type repeatPayload struct {
	Count        int `json:"count"`
	WaitInterval int `json:"wait_interval"`
}
