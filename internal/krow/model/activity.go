package model

import "time"

// Activity is one entry of the Activity Stream: somebody changed something.
//
// What was done and to which object, never with which values: a request body can carry key material,
// and none of it is kept.
type Activity struct {
	ID     string
	At     time.Time
	Actor  string
	Action string // the route pattern, "POST /jobs/{name}/launch"
	Kind   string // template, credential, inventory, repository, account, organisation
	Object string // the object's name when it happened
	Path   string
	Status int
}

// ActivityQuery narrows the stream. Cursor is the last ID of the previous page.
type ActivityQuery struct {
	Actor  string
	Kind   string
	Cursor string
	Limit  int
}
