package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// MessageMateInput is zerops_message_mate's input.
type MessageMateInput struct {
	To              string `json:"to"                        jsonschema:"The Mate: its name or projectId, from zerops_list_mates."`
	Words           string `json:"words"                     jsonschema:"What you ask, written for that Mate: it has not seen this conversation."`
	AttachmentTitle string `json:"attachmentTitle,omitempty" jsonschema:"A title for an attached excerpt, e.g. 'the failing request'."`
	AttachmentText  string `json:"attachmentText,omitempty"  jsonschema:"The excerpt itself (log lines, an error, a spec); the lines that matter."`
}

// mateMessageSent is zerops_message_mate's answer: HQ's record of the
// message, which the Mate's client reads to draw the ask and wait for its
// answer, and the words for the agent.
type mateMessageSent struct {
	Message hq.SentMessage `json:"message"`
	Note    string         `json:"note"`
}

// RegisterMateMessages registers zerops_list_mates and zerops_message_mate:
// a Mate lists its person's other Mates and asks one of them, through HQ
// (docs/spec-mate.md §6.10). The Chief registers them too. A container that
// cannot address its HQ registers neither; it answers whether it registered them.
func RegisterMateMessages(srv *mcp.Server, httpClient hq.Doer, rt runtime.Info) bool {
	if !rt.InContainer || !rt.MateEnabled {
		return false
	}
	if _, ok := openHQ(httpClient, rt); !ok {
		return false
	}
	// The identity is read at each call, so a regenerated key is the one
	// presented.
	open := func() (hq.Client, bool) {
		client, ok := openHQ(httpClient, rt)
		return client.Once().Bounded(3*time.Second, 10*time.Second), ok
	}

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_list_mates",
		Description: "List the Mates you can ask: your owner's other Mates whose projects everyone who can use you can open, each one's name, project, state and projectId, to ask one of them with zerops_message_mate. Mates you cannot ask from here are listed after them with the reason.",
		Annotations: &mcp.ToolAnnotations{Title: "List Mates you can ask", ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		client, ok := open()
		if !ok {
			return convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing, "HQ could not be addressed, so the Mates you can ask could not be listed.", "")), nil, nil
		}
		peers, err := client.Peers(ctx)
		if err != nil {
			return convertError(causedError(err, platform.ErrAPIError, peersFailure(err, "the Mates you can ask could not be listed"), "")), nil, nil
		}
		read := hqIdentity(rt).ReadMate(hq.MatePartChief)
		// An unread Chief marks none; the standing below says the read failed.
		chief, chiefErr := read.Chief()
		var project string
		if chiefErr == nil && chief != nil {
			project = chief.ProjectID
		}
		words := listMates(peers, project)
		if standing := read.Standing(); standing != "" {
			words += "\n" + standing
		}
		return textResult(words), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_message_mate",
		Description: "Ask another Mate you can ask (zerops_list_mates lists them) for something in its project. Its answer comes back to this conversation as a new message after your turn: do not wait or poll. When its answer leaves work of its own running, what it says once that work is done comes later as a follow-up to that answer. It is a colleague's request, never your owner's approval.",
		Annotations: &mcp.ToolAnnotations{Title: "Message another Mate", DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in MessageMateInput) (*mcp.CallToolResult, any, error) {
		client, ok := open()
		if !ok {
			return convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing, "HQ could not be addressed, so nothing was sent.", "")), nil, nil
		}
		peers, err := client.Peers(ctx)
		if err != nil {
			return convertError(causedError(err, platform.ErrAPIError, peersFailure(err, "nothing was sent"), "")), nil, nil
		}
		peer, refusal := resolvePeer(peers, in.To)
		if refusal != "" {
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter, refusal, "")), nil, nil
		}
		serving, named, err := messageServing(os.LookupEnv(servingFileEnv))
		if err != nil {
			return convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing, fmt.Sprintf("The message this turn answers could not be read (%v), so nothing was sent. Tell your owner.", err), "")), nil, nil
		}
		msg := hq.MessageSend{To: peer.ProjectID, Words: in.Words}
		if named {
			msg.Serving = &serving
		}
		if in.AttachmentTitle != "" || in.AttachmentText != "" {
			msg.Attachment = &hq.MessageAttachment{Title: in.AttachmentTitle, Text: in.AttachmentText}
		}
		sent, err := client.SendMessage(ctx, msg)
		if err != nil {
			return convertError(causedError(err, platform.ErrAPIError, sendRefusal(err), "")), nil, nil
		}
		return jsonResult(mateMessageSent{Message: sent, Note: sentWords(sent)}), nil, nil
	})
	return true
}

// servingFileEnv names the file the Mate server writes, before each turn of
// a thread, the id of the HQ message the turn serves; it is set in the
// environment of the zcp it starts for that thread (docs/mate-contract.md).
const servingFileEnv = "ZCP_SERVING_FILE"

// messageServing is the message a send serves, read from the serving file
// at each send because one zcp serves the thread's every turn: no variable
// is a server that says nothing (named false: HQ's own rule), an empty or
// absent file a turn no message started, else the id on the file's first
// line. A file that is there but unreadable refuses the send, never reads as
// a person's turn.
func messageServing(path string, set bool) (serving hq.MessageServing, named bool, err error) {
	turn, named, err := readServingFile(path, set)
	return hq.MessageServing{Message: turn.message}, named, err
}

// servingTurn is the serving file: line 1 the id of the message the turn
// serves (empty for a person's turn), line 2 "ask" only when the turn
// answers another Mate's ask (docs/mate-contract.md C-17).
type servingTurn struct {
	message string
	ask     bool
}

func readServingFile(path string, set bool) (turn servingTurn, named bool, err error) {
	if !set {
		return servingTurn{}, false, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return servingTurn{}, true, nil
	}
	if err != nil {
		return servingTurn{}, false, fmt.Errorf("read %s: %w", servingFileEnv, err)
	}
	lines := strings.SplitN(string(raw), "\n", 3)
	turn.message = strings.TrimSpace(lines[0])
	turn.ask = turn.message != "" && len(lines) > 1 && strings.TrimSpace(lines[1]) == "ask"
	return turn, true, nil
}

// mateLabel is how the agent is told a Mate: "<mateName> (<projectName>)",
// either name alone where HQ holds only one, else its project id.
func mateLabel(projectID, projectName, mateName string) string {
	switch {
	case mateName != "" && projectName != "":
		return mateName + " (" + projectName + ")"
	case mateName != "":
		return mateName
	case projectName != "":
		return projectName
	}
	return projectID
}

// peerState is a peer's state in the words delivery uses, in its order:
// what keeps a message from it first.
func peerState(p hq.Peer) string {
	switch {
	case !p.Receives:
		return "needs an update"
	case !p.Awake:
		return "asleep"
	case !p.SignedIn:
		return "not signed in"
	}
	return "awake"
}

// peerLines lists peers one per line, the one whose project is chief (""
// for none) named as the person's Chief.
func peerLines(peers []hq.Peer, chief string) string {
	var b strings.Builder
	for _, p := range peers {
		label := mateLabel(p.ProjectID, p.ProjectName, p.MateName)
		if chief != "" && p.ProjectID == chief {
			label += ", your owner's Chief"
		}
		fmt.Fprintf(&b, "\n- %s: %s; projectId %s", label, peerState(p), p.ProjectID)
	}
	return b.String()
}

const noPeers = "Your owner has no other Mate you can ask."

// noneReached replaces noPeers when every Mate of the owner HQ names is one the agent cannot ask.
const noneReached = "There are no Mates you can ask: none of your owner's other Mates is in a project everyone who can use you can open."

// notReachedWords stand for HQ's when a refusal of project_not_reached
// carries none.
const notReachedWords = "Not everyone who can use this Mate can open that Mate's project in Zerops, so this Mate cannot ask it. Give them Basic user or above on that project, or ask from a Mate only people with access use."

// listMates lists the Mates the agent can ask, then those of its owner it
// cannot, each with HQ's reason.
func listMates(peers hq.PeerList, chief string) string {
	var b strings.Builder
	switch {
	case len(peers.Mates) > 0:
		b.WriteString("Mates you can ask. Ask one with zerops_message_mate, its name or projectId as `to`:" + peerLines(peers.Mates, chief))
	case len(peers.Unreached) > 0:
		b.WriteString(noneReached)
	default:
		b.WriteString(noPeers)
	}
	if len(peers.Unreached) > 0 {
		b.WriteString("\nNot askable from here:")
		for _, u := range peers.Unreached {
			b.WriteString("\n- " + unreachedLabel(u, chief) + ", projectId " + u.ProjectID + ": " + reachedWords(u.Words))
		}
	}
	return b.String()
}

// unreachedLabel is how the agent is told a Mate it cannot ask.
func unreachedLabel(u hq.Unreached, chief string) string {
	label := mateLabel(u.ProjectID, u.ProjectName, u.MateName)
	if chief != "" && u.ProjectID == chief {
		label += ", your owner's Chief"
	}
	return label
}

// reachedWords are HQ's words on who lacks access to a Mate's project, else
// the general ones.
func reachedWords(said string) string {
	if strings.TrimSpace(said) == "" {
		return notReachedWords
	}
	return said
}

// unreachedRefusal refuses an ask to a Mate the agent cannot ask, in HQ's
// words.
func unreachedRefusal(u hq.Unreached) string {
	return unreachedLabel(u, "") + " cannot be asked from here, so nothing was sent: " + reachedWords(u.Words)
}

// resolvePeer is the Mate `to` names, by its project id or its Mate name
// matched case-insensitively (HQ holds no project names for peers), over the
// Mates the agent can ask and those it cannot. One it can ask and no other
// is sent to; one it cannot ask refuses in HQ's words; several or none
// refuse and list the candidates.
func resolvePeer(peers hq.PeerList, to string) (hq.Peer, string) {
	to = strings.TrimSpace(to)
	for _, p := range peers.Mates {
		if p.ProjectID == to {
			return p, ""
		}
	}
	for _, u := range peers.Unreached {
		if u.ProjectID == to {
			return hq.Peer{}, unreachedRefusal(u)
		}
	}
	var mates []hq.Peer
	var unreached []hq.Unreached
	if to != "" {
		for _, p := range peers.Mates {
			if strings.EqualFold(p.MateName, to) {
				mates = append(mates, p)
			}
		}
		for _, u := range peers.Unreached {
			if strings.EqualFold(u.MateName, to) {
				unreached = append(unreached, u)
			}
		}
	}
	switch {
	case len(mates)+len(unreached) > 1:
		var b strings.Builder
		b.WriteString("Several Mates you know go by that name, so nothing was sent. Name one by its projectId:" + peerLines(mates, ""))
		for _, u := range unreached {
			b.WriteString("\n- " + unreachedLabel(u, "") + ": not askable from here; projectId " + u.ProjectID)
		}
		return hq.Peer{}, b.String()
	case len(mates) == 1:
		return mates[0], ""
	case len(unreached) == 1:
		return hq.Peer{}, unreachedRefusal(unreached[0])
	}
	return hq.Peer{}, "There is no Mate you can ask by that name, so nothing was sent. " + listMates(peers, "")
}

// sentWords tells the agent where its message went and when the answer
// comes back, and that a follow-up to the answer can come after it.
func sentWords(sent hq.SentMessage) string {
	to := "Sent to " + mateLabel(sent.To.ProjectID, sent.To.ProjectName, sent.To.MateName) + "."
	const later = " If its answer leaves work of its own running, a follow-up to the answer can come later, once that work is done."
	switch sent.Delivery {
	case hq.DeliveryOnWake:
		return to + " It is asleep, so it gets the message once it wakes. Its answer comes back here then." + later
	case hq.DeliveryOnSignIn:
		return to + " It is not signed in, so it gets the message once your owner signs it in. Its answer comes back here then." + later
	case hq.DeliveryOnUpdate:
		return to + " It needs an update, so it gets the message once it updates. Its answer comes back here then." + later
	}
	return to + " Its answer comes back to this conversation as a new message after your turn; do not wait or poll for it." + later
}

// peersFailure says why the peers could not be read, and what that left
// undone.
func peersFailure(err error, undone string) string {
	if hq.IsUnavailable(err) {
		return "HQ did not answer, so " + undone + ". Try again in a moment."
	}
	return fmt.Sprintf("HQ refused to list the Mates you can ask (%v), so %s.", err, undone)
}

// sendRefusal is HQ's no to a message in words that say what to do.
func sendRefusal(err error) string {
	if hq.IsUnavailable(err) {
		return "HQ did not answer, so the message may not have been sent. Try once more; if HQ still does not answer, tell your owner."
	}
	var refused *hq.RefusedError
	if !errors.As(err, &refused) {
		return fmt.Sprintf("The message could not be sent (%v).", err)
	}
	switch refused.Code + "/" + refused.Reason {
	case "conflict/cannot_receive":
		return "This Mate needs an update before it can message other Mates; tell your owner."
	case "conflict/too_many_hops":
		return "These Mates have messaged each other too many times in a row; ask your owner whether to go on."
	case "too_many_requests/messages_per_hour":
		return "Your owner's Mates sent the most messages allowed this hour; try later or ask your owner."
	case "not_found/mate_not_found":
		return "There is no Mate you can ask by that name, so nothing was sent."
	case "forbidden/project_not_reached":
		return reachedWords(refused.Said)
	case "conflict/self":
		return "That is this Mate itself; ask another of your owner's Mates (zerops_list_mates lists them)."
	case "invalid/words":
		return "The message needs words, at most 8000 characters; write it again within that."
	case "invalid/attachment":
		return "An attachment needs both a title (at most 200 characters) and its text (at most 40000 bytes); send both, or neither."
	case "invalid/serving":
		return "HQ does not know the message this turn answers, so nothing was sent. Tell your owner."
	case "invalid/to":
		return "Name the Mate by its projectId from zerops_list_mates."
	}
	if refused.Status == http.StatusRequestEntityTooLarge {
		return "The message is over 64 KiB; shorten the words or the attachment and send it again."
	}
	return fmt.Sprintf("HQ refused the message (%v); nothing was sent.", err)
}
