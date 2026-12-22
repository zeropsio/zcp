package hq

import (
	"context"
	"fmt"
	"net/http"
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
}

// MessageAttachment is an excerpt a message carries beside its words.
type MessageAttachment struct {
	Title string `json:"title"`
	Text  string `json:"text"`
}

// MessageSend is POST /api/mate/messages's body: To is the receiving Mate's
// project id. Serving names the HQ message the sending run serves, so HQ
// chains the ask to it; nil sends none (a Mate server that says nothing of
// its runs).
type MessageSend struct {
	To         string             `json:"to"`
	Words      string             `json:"words"`
	Attachment *MessageAttachment `json:"attachment,omitempty"`
	Serving    *MessageServing    `json:"serving,omitempty"`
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
// and its hop there, whom it went to and when it gets delivered.
type SentMessage struct {
	ID       string    `json:"id"`
	ChainID  string    `json:"chainId"`
	Hop      int       `json:"hop"`
	To       MessageTo `json:"to"`
	Delivery string    `json:"delivery"`
}

// Unreached is one of the owner's other Mates this Mate cannot ask: some,
// not all, of the people who can use this Mate cannot open its project.
// Lacking names them; Words is HQ's own sentence naming them and the way on.
type Unreached struct {
	ProjectID   string   `json:"projectId"`
	ProjectName string   `json:"projectName"`
	MateName    string   `json:"mateName"`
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
