package hq

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// A Mate messages its person's other Mates through HQ (docs/spec-mate.md
// §6.10): HQ lists them, stores each message, delivers it over the receiving
// Mate's link and sends the run's answer back the same way. zcp only lists
// and sends; the hop it lands on and the person it belongs to are HQ's.

// Peer is one of the caller's owner's other Mates in the organisation, as
// GET /api/mate/peers answers it.
type Peer struct {
	ProjectID   string `json:"projectId"`
	ProjectName string `json:"projectName"`
	MateName    string `json:"mateName"`
	// Awake: its link to HQ is open now.
	Awake bool `json:"awake"`
	// Receives: it runs a version HQ serves (docs/spec-mate.md §2.8e).
	Receives bool `json:"receives"`
	// SignedIn: a login HQ records for it has the owner as its signer.
	SignedIn bool `json:"signedIn"`
	// OwnerUserID and OwnerName are whose Mate it is: the owner's Zerops
	// user id and name ("" when Zerops lists none).
	OwnerUserID string `json:"ownerUserId"`
	OwnerName   string `json:"ownerName"`
	// Computer is a Mate's that is not Awake, nil where HQ gave none.
	Computer *MateComputer `json:"computer,omitempty"`
	// Limit is the usage limit an Awake Mate is held at now, nil for none.
	Limit *MateLimit `json:"limit,omitempty"`
}

// MateLimit is a usage limit of its agent that holds a Mate: what waits for
// it goes on once it resets.
type MateLimit struct {
	// ResetsAt is when, nil where the provider does not say.
	ResetsAt *time.Time `json:"resetsAt,omitempty"`
}

// MateComputer is what Zerops said of a Mate's computer at HQ's answer: the
// status of its project and of its containers, in Zerops' words.
type MateComputer struct {
	Project    string          `json:"project"`
	Containers []MateContainer `json:"containers"`
}

// MateContainer is one container of a Mate.
type MateContainer struct {
	Status string `json:"status"`
}

// Status is the one word a Mate's computer stands at, "" when none is known:
// its project's while that is not ACTIVE, else its container's, as Mate's
// screens read it.
func (c *MateComputer) Status() string {
	switch {
	case c == nil:
		return ""
	case c.Project != "ACTIVE":
		return c.Project
	case len(c.Containers) == 0:
		return ""
	}
	return c.Containers[0].Status
}

// MessageAttachment is an excerpt a message carries beside its words.
type MessageAttachment struct {
	Title string `json:"title"`
	Text  string `json:"text"`
}

// MessageSend is POST /api/mate/messages's body: To is the receiving Mate's
// project id. HQ keeps one message per ID, and answers a repeat of the same
// ask with the one it holds. Serving names the HQ message the sending run serves, so HQ
// chains the ask to it; nil sends none (a Mate server that says nothing of
// its runs). AskedBy is the Zerops user id of the person who asked for that
// run themselves, "" when nobody is known to have.
type MessageSend struct {
	ID         string             `json:"id,omitempty"`
	To         string             `json:"to"`
	Words      string             `json:"words"`
	Attachment *MessageAttachment `json:"attachment,omitempty"`
	Serving    *MessageServing    `json:"serving,omitempty"`
	AskedBy    string             `json:"askedBy,omitempty"`
}

// MessageServing is the message a sending run serves: Message is its HQ id,
// "" for a run no message started (a person's turn), which starts a chain
// of its own.
type MessageServing struct {
	Message string `json:"message,omitempty"`
}

// MessageTo names the Mate a message went to.
type MessageTo struct {
	ProjectID   string `json:"projectId"`
	ProjectName string `json:"projectName"`
	MateName    string `json:"mateName"`
}

// Deliveries a sent message can expect, as HQ names them.
const (
	DeliveryNow      = "now"
	DeliveryOnWake   = "on-wake"
	DeliveryOnSignIn = "on-sign-in"
	DeliveryOnUpdate = "on-update"
)

// SentMessage is HQ's record of a sent message: its id, the chain it joined
// and its hop there, whom it went to and when it gets delivered. A repeat's,
// where the caller can no longer ask that Mate, has no names and no Delivery.
type SentMessage struct {
	ID       string    `json:"id"`
	ChainID  string    `json:"chainId"`
	Hop      int       `json:"hop"`
	To       MessageTo `json:"to"`
	Delivery string    `json:"delivery"`
	// Computer is the asked Mate's, as a Peer's.
	Computer *MateComputer `json:"computer,omitempty"`
	// Limit is the asked Mate's, as a Peer's.
	Limit *MateLimit `json:"limit,omitempty"`
}

// Why HQ lists a Mate as unreached.
const (
	// PeerWaitsForSend: some, not all, of the people who can use this Mate
	// cannot open its project, so an ask goes once a person who can sends it.
	PeerWaitsForSend = "send"
	// PeerOwnerOnly: its owner lets only their own Mates ask it.
	PeerOwnerOnly = "owner_only"
)

// Unreached is a Mate this Mate cannot ask at once. Reason says why:
// PeerWaitsForSend or PeerOwnerOnly. Lacking names the people who cannot open its project; Words
// is HQ's own sentence on why and the way on.
type Unreached struct {
	ProjectID   string   `json:"projectId"`
	ProjectName string   `json:"projectName"`
	MateName    string   `json:"mateName"`
	OwnerUserID string   `json:"ownerUserId"`
	OwnerName   string   `json:"ownerName"`
	Reason      string   `json:"reason"`
	Lacking     []string `json:"lacking"`
	Words       string   `json:"words"`
}

// PeerList is GET /api/mate/peers's answer: the Mates this Mate may ask,
// and the owner's other Mates it may not, each with why.
type PeerList struct {
	Mates     []Peer      `json:"mates"`
	Unreached []Unreached `json:"unreached"`
}

// Peers lists the Mates HQ lets this Mate ask, and those of its owner it
// does not, with HQ's reason.
func (c Client) Peers(ctx context.Context) (PeerList, error) {
	var answer PeerList
	if err := c.call.json(ctx, http.MethodGet, "/api/mate/peers", c.authorization(), nil, &answer); err != nil {
		return PeerList{}, fmt.Errorf("list the Mates you can ask: %w", err)
	}
	return answer, nil
}

// SendMessage sends a message to another Mate of the person. HQ's refusals
// come back as *RefusedError, carrying its code and reason.
func (c Client) SendMessage(ctx context.Context, msg MessageSend) (SentMessage, error) {
	var sent SentMessage
	if err := c.call.json(ctx, http.MethodPost, "/api/mate/messages", c.authorization(), msg, &sent); err != nil {
		return SentMessage{}, fmt.Errorf("message a Mate: %w", err)
	}
	if sent.ID == "" {
		return SentMessage{}, fmt.Errorf("message a Mate: HQ returned no message id")
	}
	return sent, nil
}
