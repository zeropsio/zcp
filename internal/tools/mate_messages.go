package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// MessageMateInput is zerops_message_mate's input.
type MessageMateInput struct {
	To              string `json:"to"                        jsonschema:"The Mate: its name or projectId, from zerops_list_mates."`
	Words           string `json:"words"                     jsonschema:"What you ask, written for that Mate: it has not seen this conversation."`
	AttachmentTitle string `json:"attachmentTitle,omitempty" jsonschema:"A title for an attached excerpt, e.g. 'the failing request'."`
	AttachmentText  string `json:"attachmentText,omitempty"  jsonschema:"The excerpt itself (log lines, an error, a spec); the lines that matter."`
	ID              string `json:"id,omitempty"              jsonschema:"Only to send again a message HQ did not confirm: the message.id that answer gave, with the same words and attachment."`
}

// mateMessageSent is zerops_message_mate's answer: HQ's record of the
// message, which the Mate's client reads to draw the ask and wait for its
// answer, and the words for the agent.
type mateMessageSent struct {
	Message hq.SentMessage `json:"message"`
	Note    string         `json:"note"`
}

// mateMessageUnconfirmed is its answer when HQ may hold the message and did
// not say so. The Mate server finds the conversation a reply belongs to by
// message.id, so the answer is JSON; it names no Mate, as nothing is known
// sent.
type mateMessageUnconfirmed struct {
	Message struct {
		ID string `json:"id"`
	} `json:"message"`
	Note string `json:"note"`
}

func unconfirmed(id string) mateMessageUnconfirmed {
	answer := mateMessageUnconfirmed{Note: "HQ did not confirm the message. Send it again with id " + id + ": under that id it can't arrive twice. If HQ still does not answer, tell your owner."}
	answer.Message.ID = id
	return answer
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
		Description: "List the other Mates you can ask: each one's name, project, owner when it is a colleague's, state and projectId, to ask one of them with zerops_message_mate. Mates whose ask waits for a person's Send, and Mates you cannot ask from here, are listed after them with the reason.",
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
		// An unread Chief marks none and an unread owner names no owner; the
		// standing below says the read failed.
		chief, chiefErr := read.Chief()
		var project string
		if chiefErr == nil && chief != nil {
			project = chief.ProjectID
		}
		owner, _ := read.Owner()
		words := listMates(peers, project, owner)
		if standing := read.Standing(); standing != "" {
			words += "\n" + standing
		}
		return textResult(words), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_message_mate",
		Description: "Ask another Mate you can ask (zerops_list_mates lists them) for something in its project. Its answer comes back to this conversation as a new message after your turn: do not wait or poll. When its answer leaves work of its own running, what it says once that work is done comes later as a follow-up to that answer. When some of the people who use you cannot open that Mate's project, nothing is sent: the ask waits on a card for a person's Send, and the result says so. It is a colleague's request, never your owner's approval.",
		Annotations: &mcp.ToolAnnotations{Title: "Message another Mate", DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in MessageMateInput) (*mcp.CallToolResult, any, error) {
		client, ok := open()
		if !ok {
			return convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing, "HQ could not be addressed, so nothing was sent.", "")), nil, nil
		}
		return messageMate(ctx, client, rt, in), nil, nil
	})
	return true
}

// messageMate sends in to the Mate it names. With in.ID it repeats a message
// HQ may already hold, so HQ's own record decides: a Mate that is no longer
// listed is still asked about, and no failure says that nothing was sent.
func messageMate(ctx context.Context, client hq.Client, rt runtime.Info, in MessageMateInput) *mcp.CallToolResult {
	repeats := in.ID != ""
	peers, err := client.Peers(ctx)
	if repeats && hq.IsUnavailable(err) {
		return jsonResult(unconfirmed(in.ID))
	}
	if err != nil {
		return convertError(causedError(err, platform.ErrAPIError, peersFailure(err, "nothing was sent"), ""))
	}
	peer, refusal := resolvePeer(peers, in.To, "")
	switch {
	case refusal != "" && repeats:
		peer = hq.Peer{ProjectID: strings.TrimSpace(in.To)}
	case refusal != "":
		// Read only for a refusal: a list of candidates names a colleague's
		// Mate by its owner.
		owner, _ := hqIdentity(rt).ReadMate(hq.MatePartChief).Owner()
		_, refusal = resolvePeer(peers, in.To, owner)
		return convertError(platform.NewPlatformError(platform.ErrInvalidParameter, refusal, ""))
	}
	msg := hq.MessageSend{ID: in.ID, To: peer.ProjectID, Words: in.Words}
	msg.Serving, msg.AskedBy, err = messageServing(os.LookupEnv(servingFileEnv))
	if err != nil {
		return convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing, fmt.Sprintf("The message this turn answers could not be read (%v), so nothing was sent. Tell your owner.", err), ""))
	}
	if !repeats {
		msg.ID = uuid.NewString()
	}
	if in.AttachmentTitle != "" || in.AttachmentText != "" {
		msg.Attachment = &hq.MessageAttachment{Title: in.AttachmentTitle, Text: in.AttachmentText}
	}
	sent, unsent, err := sendTwice(ctx, client, msg)
	if said, waits := waitsForSend(err); waits {
		ask, refusal := waitingAsk(uuid.NewString(), peer, in, said)
		if refusal != "" {
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter, refusal, ""))
		}
		return jsonResult(ask)
	}
	if hq.IsUnavailable(err) && (repeats || !unsent) {
		return jsonResult(unconfirmed(msg.ID))
	}
	if err != nil {
		return convertError(causedError(err, platform.ErrAPIError, sendRefusal(err), ""))
	}
	return jsonResult(mateMessageSent{Message: sent, Note: sentWords(sent)})
}

// sendAgainAfter is how long a send HQ did not answer waits for its repeat.
const sendAgainAfter = 2 * time.Second

// sendTwice sends msg, and once more under the same id if HQ did not answer.
// unsent is whether no try reached HQ.
func sendTwice(ctx context.Context, client hq.Client, msg hq.MessageSend) (sent hq.SentMessage, unsent bool, err error) {
	sent, err = client.SendMessage(ctx, msg)
	if !hq.IsUnavailable(err) {
		return sent, false, err
	}
	unsent = hqNotReached(err)
	select {
	case <-ctx.Done():
		return sent, unsent, err
	case <-time.After(sendAgainAfter):
	}
	sent, err = client.SendMessage(ctx, msg)
	return sent, unsent && hqNotReached(err), err
}

// servingFileEnv names the file the Mate server writes, before each turn of
// a thread, the id of the HQ message the turn serves; it is set in the
// environment of the zcp it starts for that thread (docs/mate-contract.md).
const servingFileEnv = "ZCP_SERVING_FILE"

// messageServing is the message a send serves and who asked for its turn, read
// together from the serving file at each send, because one zcp serves the
// thread's every turn and the asker can go within one: no variable is a server
// that says nothing (nil: HQ's own rule), an empty or absent file a turn no
// message started. A file that is there but unreadable refuses the send, never
// reads as a person's turn.
func messageServing(path string, set bool) (*hq.MessageServing, string, error) {
	turn, named, err := readServingFile(path, set)
	if err != nil || !named {
		return nil, "", err
	}
	return &hq.MessageServing{Message: turn.message}, turn.askedBy, nil
}

// servingTurn is the serving file: line 1 the id of the message the turn
// serves (empty for a person's turn), line 2 "ask" only when the turn
// answers another Mate's ask, line 3 the Zerops user id of the person who
// asked for the turn themselves, empty when nobody is known to
// (docs/mate-contract.md C-17).
type servingTurn struct {
	message string
	ask     bool
	askedBy string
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
	lines := strings.SplitN(string(raw), "\n", 4)
	turn.message = strings.TrimSpace(lines[0])
	turn.ask = turn.message != "" && len(lines) > 1 && strings.TrimSpace(lines[1]) == "ask"
	if len(lines) > 2 {
		turn.askedBy = strings.TrimSpace(lines[2])
	}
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

// away is a Mate whose link to HQ is closed, as the agent is told it: the
// word Mate's screens say of it, and what a message to it waits for.
type away struct{ state, until string }

const startedByAPerson = "once a person starts it on its page in Mate, which you tell the person"

// awayMate is away for the status its computer stands at. It is never called
// asleep, which would promise that a stopped Mate wakes by itself.
func awayMate(computer *hq.MateComputer) away {
	//exhaustive:ignore — a word that names no way back takes the last answer.
	switch platform.ReadServiceStatus(computer.Status()).Stands() {
	case platform.RunStopped:
		return away{"stopped", startedByAPerson}
	case platform.RunStopping:
		return away{"being stopped", startedByAPerson}
	case platform.RunStarting:
		return away{"starting", "once it runs"}
	case platform.RunChanging:
		return away{"restarting", "once it runs"}
	case platform.RunRunning:
		return away{"running, but out of HQ's reach", "once it is back"}
	}
	return away{"not running or out of reach", "once it is back; if it is stopped, a person starts it on its page in Mate"}
}

// peerState is a peer's state in the words delivery uses, in its order:
// what keeps a message from it first. A Mate that Zerops says does not run
// is told so before the update it also needs.
func peerState(p hq.Peer) string {
	switch {
	case !p.Awake && !p.Receives && !stands(p.Computer), p.Awake && !p.Receives:
		return "needs an update"
	case !p.Awake:
		return awayMate(p.Computer).state
	case !p.SignedIn:
		return "its owner not signed in"
	case p.Limit != nil:
		return "awake, " + limitWords(p.Limit)
	}
	return "awake"
}

// limitWords say a Mate stands at its usage limit and until when, in UTC,
// where its provider says when.
func limitWords(limit *hq.MateLimit) string {
	if limit.ResetsAt == nil {
		return "at its usage limit, and when that resets is not known"
	}
	return "at its usage limit until " + limit.ResetsAt.UTC().Format("2006-01-02 15:04") + " UTC"
}

// stands is whether Zerops says the computer does not run now.
func stands(computer *hq.MateComputer) bool {
	word := platform.ReadServiceStatus(computer.Status()).Stands()
	return word != platform.RunRunning && word != platform.RunNotKnown
}

// peerLines lists peers one per line, the one whose project is chief (""
// for none) named as the person's Chief and a colleague's by its owner.
func peerLines(peers []hq.Peer, chief, owner string) string {
	var b strings.Builder
	for _, p := range peers {
		label := mateLabel(p.ProjectID, p.ProjectName, p.MateName) + ownedBy(p.OwnerUserID, p.OwnerName, owner)
		if chief != "" && p.ProjectID == chief {
			label += ", your owner's Chief"
		}
		fmt.Fprintf(&b, "\n- %s: %s; projectId %s", label, peerState(p), p.ProjectID)
	}
	return b.String()
}

// ownedBy names a Mate's owner when it is not owner, the asking Mate's (""
// unread: then no Mate is named by its owner).
func ownedBy(ownerUserID, ownerName, owner string) string {
	if owner == "" || ownerUserID == "" || ownerUserID == owner {
		return ""
	}
	if ownerName == "" {
		return ", a colleague's Mate"
	}
	return ", " + ownerName + "'s Mate"
}

const noPeers = "There is no other Mate you can ask."

// noneReached replaces noPeers when every Mate HQ names is one the agent
// cannot ask at once.
const noneReached = "There is no Mate you can ask at once."

// notReachedWords stand for HQ's when a refusal of project_not_reached
// carries none.
const notReachedWords = "Not everyone who can use this Mate can open that Mate's project in Zerops, so this Mate cannot ask it. Give them Basic user or above on that project, or ask from a Mate only people with access use."

// ownerOnlyWords stand for HQ's when a Mate whose owner lets only their own
// Mates ask it comes with none.
const ownerOnlyWords = "Its owner lets only their own Mates ask it."

// listMates lists the Mates the agent can ask at once, then those whose ask
// waits for a person's Send, then those it cannot ask, each with HQ's
// reason. owner is the asking Mate's owner, naming a colleague's Mate by
// its owner ("" names none).
func listMates(peers hq.PeerList, chief, owner string) string {
	var waits, closed []hq.Unreached
	for _, u := range peers.Unreached {
		if u.Reason == hq.PeerWaitsForSend {
			waits = append(waits, u)
		} else {
			closed = append(closed, u)
		}
	}
	var b strings.Builder
	switch {
	case len(peers.Mates) > 0:
		b.WriteString("Mates you can ask. Ask one with zerops_message_mate, its name or projectId as `to`:" + peerLines(peers.Mates, chief, owner))
	case len(peers.Unreached) > 0:
		b.WriteString(noneReached)
	default:
		b.WriteString(noPeers)
	}
	if len(waits) > 0 {
		b.WriteString("\nMates whose ask waits for a person's Send. Ask one with zerops_message_mate as well: the ask stands on a card in this conversation until someone who can open its project sends it:")
		for _, u := range waits {
			b.WriteString("\n- " + unreachedLabel(u, chief, owner) + ", projectId " + u.ProjectID + ": " + reachedWords(u.Words))
		}
	}
	if len(closed) > 0 {
		b.WriteString("\nNot askable from here:")
		for _, u := range closed {
			b.WriteString("\n- " + unreachedLabel(u, chief, owner) + ", projectId " + u.ProjectID + ": " + unaskableWords(u))
		}
	}
	return b.String()
}

// unreachedLabel is how the agent is told a Mate it cannot ask at once.
func unreachedLabel(u hq.Unreached, chief, owner string) string {
	label := mateLabel(u.ProjectID, u.ProjectName, u.MateName) + ownedBy(u.OwnerUserID, u.OwnerName, owner)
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

// unaskableWords are HQ's words on why a Mate cannot be asked from here.
func unaskableWords(u hq.Unreached) string {
	if u.Reason == hq.PeerOwnerOnly && strings.TrimSpace(u.Words) == "" {
		return ownerOnlyWords
	}
	return reachedWords(u.Words)
}

// unreachedRefusal refuses an ask to a Mate the agent cannot ask, in HQ's
// words.
func unreachedRefusal(u hq.Unreached, owner string) string {
	return unreachedLabel(u, "", owner) + " cannot be asked from here, so nothing was sent: " + unaskableWords(u)
}

// waitingPeer is a Mate whose ask waits for a person's Send, as the Mate the
// ask goes to: HQ refuses it project_not_reached, which the ask turns into
// the waiting card.
func waitingPeer(u hq.Unreached) hq.Peer {
	return hq.Peer{ProjectID: u.ProjectID, ProjectName: u.ProjectName, MateName: u.MateName, OwnerUserID: u.OwnerUserID, OwnerName: u.OwnerName}
}

// resolvePeer is the Mate `to` names, by its project id or its Mate name
// matched case-insensitively (HQ holds no project names for peers), over
// every Mate HQ lists. One the agent can ask, at once or once a person sends
// it, and no other is asked; one it cannot ask refuses in HQ's words;
// several or none refuse and list the candidates, owner naming a
// colleague's Mate by its owner.
func resolvePeer(peers hq.PeerList, to, owner string) (hq.Peer, string) {
	to = strings.TrimSpace(to)
	for _, p := range peers.Mates {
		if p.ProjectID == to {
			return p, ""
		}
	}
	for _, u := range peers.Unreached {
		if u.ProjectID != to {
			continue
		}
		if u.Reason == hq.PeerWaitsForSend {
			return waitingPeer(u), ""
		}
		return hq.Peer{}, unreachedRefusal(u, owner)
	}
	var mates []hq.Peer
	var waits, closed []hq.Unreached
	if to != "" {
		for _, p := range peers.Mates {
			if goesBy(p.MateName, to) {
				mates = append(mates, p)
			}
		}
		for _, u := range peers.Unreached {
			switch {
			case !goesBy(u.MateName, to):
			case u.Reason == hq.PeerWaitsForSend:
				waits = append(waits, u)
			default:
				closed = append(closed, u)
			}
		}
	}
	switch {
	case len(mates)+len(waits)+len(closed) > 1:
		var b strings.Builder
		b.WriteString("Several Mates you know go by that name, so nothing was sent. Name one by its projectId:" + peerLines(mates, "", owner))
		for _, u := range waits {
			b.WriteString("\n- " + unreachedLabel(u, "", owner) + ": its ask waits for a person's Send; projectId " + u.ProjectID)
		}
		for _, u := range closed {
			b.WriteString("\n- " + unreachedLabel(u, "", owner) + ": not askable from here; projectId " + u.ProjectID)
		}
		return hq.Peer{}, b.String()
	case len(mates) == 1:
		return mates[0], ""
	case len(waits) == 1:
		return waitingPeer(waits[0]), ""
	case len(closed) == 1:
		return hq.Peer{}, unreachedRefusal(closed[0], owner)
	}
	return hq.Peer{}, "There is no Mate you can ask by that name, so nothing was sent. " + listMates(peers, "", owner)
}

// goesBy is whether to names the Mate HQ calls name, in any case: the whole
// name, or its last part where HQ holds a born Mate's as "<project> - <mate>".
func goesBy(name, to string) bool {
	if i := strings.LastIndex(name, " - "); i >= 0 && strings.EqualFold(name[i+len(" - "):], to) {
		return true
	}
	return strings.EqualFold(name, to)
}

// waitsForSend is whether HQ refused an ask because some of the people who
// use the asking Mate cannot open the asked Mate's project, with HQ's words.
// Such an ask waits for a person's Send instead.
func waitsForSend(err error) (said string, waits bool) {
	var refused *hq.RefusedError
	if !errors.As(err, &refused) || refused.Code != "forbidden" || refused.Reason != "project_not_reached" {
		return "", false
	}
	return refused.Said, true
}

// waitingWordsMax is the most an approved ask carries: its words, the rule
// of POST /api/mate/messages.
const waitingWordsMax = 8000

// waitingAsk is an ask HQ did not send because some of the people who use
// this Mate cannot open peer's project: a mate.message proposal, which waits
// on its card for one Send by a person who can (docs/spec-mate.md §6.10). An
// approval carries words only, so an attachment goes into them; words over
// what an approval carries refuse it.
func waitingAsk(id string, peer hq.Peer, in MessageMateInput, said string) (*ops.OrgProposalResult, string) {
	words := strings.TrimSpace(in.Words)
	// The excerpt keeps its first line's indentation: code reads by it.
	if text := strings.TrimRight(strings.TrimLeft(in.AttachmentText, "\r\n"), " \t\r\n"); text != "" {
		title := strings.TrimSpace(in.AttachmentTitle)
		if title == "" {
			title = "Attached"
		}
		words += "\n\n" + title + ":\n" + text
	}
	label := mateLabel(peer.ProjectID, peer.ProjectName, peer.MateName)
	if n := utf8.RuneCountInString(words); n > waitingWordsMax {
		return nil, fmt.Sprintf("Nothing was sent: not everyone who uses you can open %s's project, so the ask has to wait for a person's Send, and a waiting ask carries its words alone, the attachment within them, at most %d characters (these are %d). Ask again with the words and a shorter excerpt.", label, waitingWordsMax, n)
	}
	params, err := json.Marshal(ops.OrgMateMessageParams{To: ops.OrgMateAddress{ProjectID: peer.ProjectID, MateName: peer.MateName}, Words: words})
	if err != nil {
		return nil, fmt.Sprintf("Nothing was sent: the waiting ask could not be written (%v). Tell your owner.", err)
	}
	return &ops.OrgProposalResult{
		Proposal: ops.OrgProposal{ID: id, Kind: ops.ProposalMateMessage, Summary: "Ask " + label, Reason: reachedWords(said), ProjectID: peer.ProjectID, ProjectName: peer.ProjectName, Params: params},
		Note:     waitingNote(label),
	}, ""
}

// waitingNote tells the agent what became of an ask that waits for a
// person's Send, and what it does meanwhile.
func waitingNote(label string) string {
	return "Nothing was sent yet: not everyone who uses you can open " + label + "'s project, so the ask stands on a card in this conversation until a person who can open it sends it, or someone closes it with Not now. The card shows why; never restate it or ask them to send it. You are not told what becomes of the card: once sent, " + label + "'s answer comes back to this conversation as a new message after your turn; closed with Not now, nothing is sent and no answer comes. So never say later that the ask still waits or promise its answer: say only that it was put on a card for a person's Send. Go on with the rest of your work now: do not wait for it, and on your own do not ask " + label + " again or reach its project another way. When the person asks you for it again, ask again: that puts a new card here." + ops.CardPlace
}

// sentWords tells the agent where its message went and when the answer
// comes back, and that a follow-up to the answer can come after it.
func sentWords(sent hq.SentMessage) string {
	if sent.Delivery == "" {
		return "HQ holds the message, sent before. It no longer lists that Mate as one you can ask, so when the Mate gets to it is not known. If it answers, the answer comes back to this conversation as a new message."
	}
	to := "Sent to " + mateLabel(sent.To.ProjectID, sent.To.ProjectName, sent.To.MateName) + "."
	const later = " If its answer leaves work of its own running, a follow-up to the answer can come later, once that work is done."
	if gone := awayMate(sent.Computer); sent.Delivery == hq.DeliveryOnWake || stands(sent.Computer) {
		return to + " It is " + gone.state + " now, so it gets the message " + gone.until + ". Its answer comes back here then." + later
	}
	switch sent.Delivery {
	case hq.DeliveryOnSignIn:
		return to + " Its owner is not signed in there. Where its project holds a token for Claude Code it can answer now, else it gets the message once its owner signs in. Its answer comes back here then." + later
	case hq.DeliveryOnUpdate:
		return to + " It needs an update, so it gets the message once it updates. Its answer comes back here then." + later
	}
	if sent.Limit != nil {
		return to + " It is " + limitWords(sent.Limit) + ". It gets to the message by itself after that, which you tell the person. Its answer comes back here then." + later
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
		return "HQ did not answer, so the message was not sent. Try once more; if HQ still does not answer, tell your owner."
	}
	var refused *hq.RefusedError
	if !errors.As(err, &refused) {
		return fmt.Sprintf("The message could not be sent (%v).", err)
	}
	switch refused.Code + "/" + refused.Reason {
	case "conflict/cannot_receive":
		return "This Mate needs an update before it can message other Mates; tell your owner."
	case "conflict/request_reused":
		return "HQ already holds a message under this id, so nothing more was sent. If you repeated a message HQ had not confirmed, it arrived, and its answer comes back here. To ask anything else, leave out the id."
	case "conflict/too_many_hops":
		return "These Mates have messaged each other too many times in a row; ask your owner whether to go on."
	case "too_many_requests/messages_per_hour":
		return "Your owner's Mates sent the most messages allowed this hour; try later or ask your owner."
	case "not_found/mate_not_found":
		return "There is no Mate you can ask by that name, so nothing was sent."
	case "forbidden/owner_only":
		return unaskableWords(hq.Unreached{Reason: hq.PeerOwnerOnly, Words: refused.Said})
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
