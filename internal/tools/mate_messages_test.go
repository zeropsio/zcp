package tools

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
)

var messagePeers = hq.PeerList{Mates: []hq.Peer{
	{ProjectID: "p-shop", ProjectName: "shop - Rhea", MateName: "Rhea", Awake: true, Receives: true, SignedIn: true},
	{ProjectID: "p-blog", ProjectName: "blog - Milo", MateName: "Milo", Receives: true},
	{ProjectID: "p-docs", ProjectName: "docs - Milo", MateName: "Milo", Awake: true, Receives: true, SignedIn: true},
}}

// hqLackingWords stands for HQ's words on a Mate some of the asker's people cannot open.
const hqLackingWords = "Dana can use this Mate but cannot open the asked Mate's project in Zerops, so this Mate cannot ask it."

// askablePeers holds one Mate the agent can ask and two it cannot, one of
// them named like the askable one.
var askablePeers = hq.PeerList{
	Mates: []hq.Peer{{ProjectID: "p-blog", MateName: "Milo", Awake: true, Receives: true, SignedIn: true}},
	Unreached: []hq.Unreached{
		{ProjectID: "p-ops", MateName: "Milo", Lacking: []string{"Dana"}, Words: hqLackingWords},
		{ProjectID: "p-pay", MateName: "Vera", Lacking: []string{"Dana"}, Words: hqLackingWords},
	},
}

// witness: internal/tools/mate_messages.go | case len(mates)+len(waits)+len(closed) > 1: → case len(mates) > 1:
// witness: internal/tools/mate_messages.go | if u.ProjectID != to { → if u.ProjectID == "" {
// witness: internal/tools/mate_messages.go | case len(closed) == 1: → case len(closed) == 9:
// witness: internal/tools/mate_messages.go | case len(peers.Unreached) > 0: → case len(peers.Unreached) > 9:
// witness: internal/tools/mate_messages.go | b.WriteString("\nNot askable from here:") → b.WriteString("")
func TestResolvePeer_MMAskable_OnlyAMateEveryoneCanOpenIsAskedAndTheRestSayWhy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, to, sent string
		refusal        []string
	}{
		{name: "askable by id", to: "p-blog", sent: "p-blog"},
		{name: "unreached by id", to: "p-ops", refusal: []string{"Milo cannot be asked from here", hqLackingWords}},
		{name: "unreached by name", to: "vera", refusal: []string{"Vera cannot be asked from here", hqLackingWords}},
		{name: "one name in both lists", to: "Milo", refusal: []string{"Several Mates", "projectId p-blog", "Milo: not askable from here; projectId p-ops"}},
		{name: "no such Mate", to: "Rhea", refusal: []string{"There is no Mate you can ask by that name", "Not askable from here:", "- Vera, projectId p-pay: " + hqLackingWords}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			peer, refusal := resolvePeer(askablePeers, tc.to, "")
			if peer.ProjectID != tc.sent {
				t.Errorf("resolvePeer(%q) sends to %q, want %q (refusal %q)", tc.to, peer.ProjectID, tc.sent, refusal)
			}
			for _, want := range tc.refusal {
				if !strings.Contains(refusal, want) {
					t.Errorf("refusal %q lacks %q", refusal, want)
				}
			}
		})
	}
	if got := listMates(hq.PeerList{Unreached: askablePeers.Unreached}, "", ""); !strings.HasPrefix(got, noneReached) {
		t.Errorf("listMates(only unreached) = %q, want it to start %q", got, noneReached)
	}
	if got := listMates(hq.PeerList{}, "", ""); got != noPeers {
		t.Errorf("listMates(none) = %q, want %q", got, noPeers)
	}
}

// witness: internal/tools/mate_messages.go | return strings.EqualFold(name, to) → return name == to
// witness: internal/tools/mate_messages.go | strings.EqualFold(name[i+len(" - "):], to) → false
// witness: internal/tools/mate_messages.go | case len(mates) == 1: → case len(mates) == 9:
func TestResolvePeer_MateNameInAnyCase_NamesThatMate(t *testing.T) {
	t.Parallel()
	peer, refusal := resolvePeer(messagePeers, " rhea ", "")
	if refusal != "" || peer.ProjectID != "p-shop" {
		t.Errorf("resolvePeer = %+v, %q; want p-shop and no refusal", peer, refusal)
	}
	// HQ holds a born Mate's name as "<project> - <mate>".
	born := hq.PeerList{Mates: []hq.Peer{{ProjectID: "p-bill", MateName: "Billing - Vera"}}}
	for _, to := range []string{"vera", "billing - vera"} {
		if peer, refusal := resolvePeer(born, to, ""); peer.ProjectID != "p-bill" {
			t.Errorf("resolvePeer(%q) = %+v, %q; want p-bill", to, peer, refusal)
		}
	}
	if peer, _ := resolvePeer(born, "Billing", ""); peer.ProjectID != "" {
		t.Errorf("resolvePeer(Billing) = %+v; want no Mate, a project is not its Mate", peer)
	}
}

// witness: internal/tools/mate_messages.go | case len(mates)+len(waits)+len(closed) > 1: → case len(mates)+len(waits)+len(closed) > 2:
func TestResolvePeer_NameSeveralMatesGoBy_SendsToNone(t *testing.T) {
	t.Parallel()
	peer, refusal := resolvePeer(messagePeers, "Milo", "")
	if !strings.Contains(refusal, "Several Mates") || peer.ProjectID != "" {
		t.Errorf("resolvePeer = %+v, %q; want no Mate and a refusal listing the candidates", peer, refusal)
	}
}

// witness: internal/tools/mate_messages.go | if chief != "" && p.ProjectID == chief { → if chief != "" && p.ProjectID != chief {
func TestListMates_PersonsChiefAmongThem_IsNamedTheChief(t *testing.T) {
	t.Parallel()
	for _, line := range strings.Split(listMates(messagePeers, "p-blog", ""), "\n")[1:] {
		if got, want := strings.Contains(line, "Chief"), strings.HasSuffix(line, "projectId p-blog"); got != want {
			t.Errorf("line %q names the Chief = %v, want %v", line, got, want)
		}
	}
}

// HQ's on-sign-in says only that no login of the owner is there; the Mate may
// still run on its project's token.
// witness: internal/tools/mate_messages.go | Where its project holds a token for Claude Code it can answer now, else it gets → It gets
// witness: internal/tools/mate_stands.go | "its owner not signed in" → "not signed in"
func TestSentWords_MMToken_AMateWithoutItsOwnersLoginMayAnswerNow(t *testing.T) {
	t.Parallel()
	said := sentWords(hq.SentMessage{To: hq.MessageTo{ProjectID: "p-api", MateName: "Finn"}, Delivery: hq.DeliveryOnSignIn})
	for _, want := range []string{"holds a token for Claude Code it can answer now", "once its owner signs in"} {
		if !strings.Contains(said, want) {
			t.Errorf("sentWords = %q, want it to say %q", said, want)
		}
	}
	if state := peerStanding(hq.Peer{Receives: true, Awake: true}).state; state != "its owner not signed in" {
		t.Errorf("state = %q, want its owner's sign-in named", state)
	}
}

// witness: internal/tools/mate_stands.go | case platform.RunStopped: → case platform.RunGone:
func TestSentWords_MMAway_AMateWithNoLiveLinkIsNeverSaidToWake(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status        string
		receives      bool
		state, advice string
	}{
		{"STOPPED", true, "stopped", "A person must start it"},
		{"STOPPED", false, "stopped", "A person must start it"},
		{"SCALING", true, "not answering, though its computer runs", "HQ holds the message"},
		{"UPGRADING", true, "restarting", "until it returns"},
		{"RESTARTING", true, "restarting", "until it returns"},
		{"ACTIVE", false, "needs an update", "once it updates"},
	} {
		receiver := hq.MateReceiver{Computer: &hq.MateComputer{Project: "ACTIVE", Containers: []hq.MateContainer{{Status: tc.status}}}}
		delivery := hq.DeliveryOnWake
		if !tc.receives {
			delivery = hq.DeliveryOnUpdate
		}
		state := peerStanding(hq.Peer{MateReceiver: receiver, Receives: tc.receives}).state
		note := sentWords(hq.SentMessage{MateReceiver: receiver, Delivery: delivery})
		if state != tc.state || !strings.Contains(note, tc.advice) {
			t.Errorf("%s, %s gave %q and %q", tc.status, delivery, state, note)
		}
	}
}

// witness: internal/tools/mate_messages.go | 	if sent.Limit != nil { → 	if false {
// witness: internal/tools/mate_stands.go | 		case in.Limit != nil: → 	case false:
func TestSentWords_MMLimit_AMateAtItsLimitIsSaidToWaitUntilItResets(t *testing.T) {
	t.Parallel()
	resets := time.Date(2026, 3, 4, 16, 20, 0, 0, time.FixedZone("CET", 3600))
	limit := &hq.MateLimit{ResetsAt: &resets}
	const until = "at its usage limit until 2026-03-04 15:20 UTC"
	if said := sentWords(hq.SentMessage{Delivery: hq.DeliveryNow, MateReceiver: hq.MateReceiver{Limit: limit}}); !strings.Contains(said, until) {
		t.Errorf("sentWords = %q, want it to say %q", said, until)
	}
	if said := sentWords(hq.SentMessage{Delivery: hq.DeliveryNow}); strings.Contains(said, "limit") {
		t.Errorf("sentWords of a Mate at no limit = %q", said)
	}
	if said := sentWords(hq.SentMessage{Delivery: hq.DeliveryNow, MateReceiver: hq.MateReceiver{Limit: &hq.MateLimit{}}}); !strings.Contains(said, "when that resets is not known") {
		t.Errorf("sentWords of a limit without a reset = %q", said)
	}
	if state := peerStanding(hq.Peer{Awake: true, Receives: true, SignedIn: true, MateReceiver: hq.MateReceiver{Limit: limit}}).state; state != "awake, "+until {
		t.Errorf("state = %q, want it awake, %s", state, until)
	}
}

// waitingPeers are Mates of Dana's colleague Jana that the asking Mate,
// owned by u-dana, reaches as HQ answers it: Finn at once, Kai once a
// person sends the ask, Lea never, as Jana keeps her to her own Mates.
var waitingPeers = hq.PeerList{
	Mates: []hq.Peer{{ProjectID: "p-api", MateName: "Finn", OwnerUserID: "u-jana", OwnerName: "Jana", Awake: true, Receives: true, SignedIn: true}},
	Unreached: []hq.Unreached{
		{ProjectID: "p-bill", ProjectName: "Billing", MateName: "Kai", OwnerUserID: "u-jana", OwnerName: "Jana", Reason: hq.PeerWaitsForSend, Lacking: []string{"Petr"}, Words: hqLackingWords},
		{ProjectID: "p-hr", MateName: "Lea", OwnerUserID: "u-jana", OwnerName: "Jana", Reason: hq.PeerOwnerOnly, Words: "Jana lets only her own Mates ask Lea."},
		{ProjectID: "p-own", MateName: "Ivo", OwnerUserID: "u-dana", OwnerName: "Dana", Reason: hq.PeerOwnerOnly},
	},
}

// witness: internal/tools/mate_messages.go | return waitingPeer(u), "" → return hq.Peer{}, ""
// witness: internal/tools/mate_messages.go | case u.Reason == hq.PeerWaitsForSend: → case u.Reason == "":
// witness: internal/tools/mate_messages.go | 	return ", " + ownerName + "'s Mate" → 	return ""
// witness: internal/tools/mate_messages.go | if owner == "" || ownerUserID == "" || ownerUserID == owner { → if owner == "" || ownerUserID == "" {
// witness: internal/tools/mate_messages.go | refused.Reason != "project_not_reached" → refused.Reason != "project_reached"
// witness: internal/tools/mate_messages.go | words += "\n\n" + title + ":\n" + text → words += ""
// witness: internal/tools/mate_messages.go | n > waitingWordsMax → n > 9*waitingWordsMax
// witness: internal/tools/mate_messages.go | return unaskableWords(hq.Unreached{Reason: hq.PeerOwnerOnly, Words: refused.Said}) → return refused.Said
// witness: internal/tools/mate_messages.go | When the person asks you for it again, ask again: → When the person asks you for it again, say it waits:
// witness: internal/tools/mate_messages.go | strings.TrimLeft(in.AttachmentText, "\r\n") → strings.TrimSpace(in.AttachmentText)
func TestResolvePeer_MMWaits_AColleaguesMateIsAskedAtOnceOrItsAskWaitsForASendOrItsOwnerKeepsIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, to, sent string
		refusal        []string
	}{
		{name: "at once", to: "finn", sent: "p-api"},
		{name: "waits, by id", to: "p-bill", sent: "p-bill"},
		{name: "waits, by name", to: "KAI", sent: "p-bill"},
		{name: "owner only", to: "Lea", refusal: []string{"Lea, Jana's Mate cannot be asked from here", "Jana lets only her own Mates ask Lea."}},
		{name: "owner only, no words", to: "p-own", refusal: []string{"Ivo cannot be asked from here", ownerOnlyWords}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			peer, refusal := resolvePeer(waitingPeers, tc.to, "u-dana")
			if peer.ProjectID != tc.sent {
				t.Errorf("resolvePeer(%q) asks %q, want %q (refusal %q)", tc.to, peer.ProjectID, tc.sent, refusal)
			}
			for _, want := range tc.refusal {
				if !strings.Contains(refusal, want) {
					t.Errorf("refusal %q lacks %q", refusal, want)
				}
			}
		})
	}

	list := listMates(waitingPeers, "", "u-dana")
	for _, want := range []string{
		"- Finn, Jana's Mate: awake; projectId p-api",
		"Mates whose ask waits for a person's Send.",
		"- Kai (Billing), Jana's Mate, projectId p-bill: " + hqLackingWords,
		"Not askable from here:\n- Lea, Jana's Mate, projectId p-hr: Jana lets only her own Mates ask Lea.",
		"- Ivo, projectId p-own: " + ownerOnlyWords,
	} {
		if !strings.Contains(list, want) {
			t.Errorf("list lacks %q:\n%s", want, list)
		}
	}
	if unread := listMates(waitingPeers, "", ""); strings.Contains(unread, "Jana's") {
		t.Errorf("an unread owner names owners:\n%s", unread)
	}

	refused := &hq.RefusedError{Status: 403, Code: "forbidden", Reason: "project_not_reached", Said: hqLackingWords}
	said, waits := waitsForSend(fmt.Errorf("message a Mate: %w", refused))
	if !waits || said != hqLackingWords {
		t.Fatalf("waitsForSend(project_not_reached) = %q, %v; want HQ's words, true", said, waits)
	}
	if _, waits := waitsForSend(&hq.RefusedError{Status: 403, Code: "forbidden", Reason: "owner_only"}); waits {
		t.Error("owner_only waits for a Send; want a refusal")
	}
	peer, _ := resolvePeer(waitingPeers, "Kai", "u-dana")
	in := MessageMateInput{To: "Kai", Words: "Why do invoices fail?", AttachmentTitle: "the failing request", AttachmentText: "POST /invoices 500"}
	ask, refusal := waitingAsk("prop-1", peer, in, said)
	if refusal != "" {
		t.Fatalf("waitingAsk refused: %s", refusal)
	}
	var params ops.OrgMateMessageParams
	if err := json.Unmarshal(ask.Proposal.Params, &params); err != nil {
		t.Fatal(err)
	}
	p := ask.Proposal
	if p.ID != "prop-1" || p.Kind != ops.ProposalMateMessage || p.Reason != hqLackingWords || p.ProjectID != "p-bill" || p.Summary != "Ask Kai (Billing)" ||
		params.To != (ops.OrgMateAddress{ProjectID: "p-bill", MateName: "Kai"}) || params.Words != "Why do invoices fail?\n\nthe failing request:\nPOST /invoices 500" || params.Attachment != nil {
		t.Errorf("waiting ask = %+v, params %+v", p, params)
	}
	for _, want := range []string{"Nothing was sent yet", "do not ask Kai (Billing) again", "Go on with the rest of your work", "never say later that the ask still waits", "When the person asks you for it again, ask again"} {
		if !strings.Contains(ask.Note, want) {
			t.Errorf("note %q lacks %q", ask.Note, want)
		}
	}
	in.AttachmentText = "\n    if ok:\n    return\n"
	if ask, refusal = waitingAsk("prop-3", peer, in, said); refusal != "" {
		t.Fatalf("waitingAsk refused: %s", refusal)
	}
	if err := json.Unmarshal(ask.Proposal.Params, &params); err != nil {
		t.Fatal(err)
	}
	if want := ":\n    if ok:\n    return"; !strings.HasSuffix(params.Words, want) {
		t.Errorf("waiting words %q lose the excerpt's indentation, want them to end %q", params.Words, want)
	}
	in.AttachmentText = strings.Repeat("x", waitingWordsMax)
	if _, refusal := waitingAsk("prop-2", peer, in, said); !strings.Contains(refusal, "shorter excerpt") {
		t.Errorf("an ask over %d characters = %q, want it refused", waitingWordsMax, refusal)
	}
	if got := sendRefusal(&hq.RefusedError{Status: 403, Code: "forbidden", Reason: "owner_only", Said: "Jana lets only her own Mates ask Lea."}); got != "Jana lets only her own Mates ask Lea." {
		t.Errorf("sendRefusal(owner_only) = %q, want HQ's words", got)
	}
	if got := sendRefusal(&hq.RefusedError{Status: 403, Code: "forbidden", Reason: "owner_only"}); got != ownerOnlyWords {
		t.Errorf("sendRefusal(owner_only, no words) = %q, want %q", got, ownerOnlyWords)
	}
}

// witness: internal/tools/mate_messages.go | errors.Is(err, fs.ErrNotExist) → errors.Is(err, fs.ErrExist)
// witness: internal/tools/mate_messages.go | turn.message = strings.TrimSpace(lines[0]) → turn.message = strings.TrimSpace(string(raw))
// witness: internal/tools/mate_messages.go | turn.askedBy = strings.TrimSpace(lines[2]) → turn.askedBy = strings.TrimSpace(lines[1])
func TestMessageServing_MMServing_TheServingFileAtTheSendNamesTheChain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, tc := range []struct {
		name    string
		path    string
		set     bool
		want    string
		refused bool
	}{
		{name: "a message's turn", path: write("served", "m-41\n"), set: true, want: `{"to":"p-shop","words":"w","serving":{"message":"m-41"}}`},
		{name: "an ask's turn", path: write("ask", "m-42\nask"), set: true, want: `{"to":"p-shop","words":"w","serving":{"message":"m-42"}}`},
		{name: "empty third line", path: write("unknown", "m-42\nask\n"), set: true, want: `{"to":"p-shop","words":"w","serving":{"message":"m-42"}}`},
		{name: "known requester", path: write("known", "m-42\nask\n u-1 \nextra"), set: true, want: `{"to":"p-shop","words":"w","serving":{"message":"m-42"},"askedBy":"u-1"}`},
		{name: "no message started the turn", path: write("person", "\n\nu-2"), set: true, want: `{"to":"p-shop","words":"w","serving":{},"askedBy":"u-2"}`},
		{name: "a person's turn", path: write("empty", ""), set: true, want: `{"to":"p-shop","words":"w","serving":{}}`},
		{name: "no file yet", path: filepath.Join(dir, "absent"), set: true, want: `{"to":"p-shop","words":"w","serving":{}}`},
		{name: "a server that says nothing", set: false, want: `{"to":"p-shop","words":"w"}`},
		{name: "an unreadable file", path: dir, set: true, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			serving, askedBy, err := messageServing(tc.path, tc.set)
			if tc.refused {
				if err == nil {
					t.Fatalf("serving = %+v, want a refusal", serving)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			msg := hq.MessageSend{To: "p-shop", Words: "w", Serving: serving, AskedBy: askedBy}
			body, err := json.Marshal(msg)
			if err != nil {
				t.Fatal(err)
			}
			if string(body) != tc.want {
				t.Errorf("body = %s, want %s", body, tc.want)
			}
		})
	}
}

// witness: internal/tools/mate_messages.go | if !hq.IsUnavailable(err) { → if true {
// witness: internal/tools/mate_messages.go | return sent, unsent && hqNotReached(err), err → return sent, hqNotReached(err), err
// witness: internal/tools/mate_messages.go | msg := hq.MessageSend{ID: in.ID, To → msg := hq.MessageSend{To
// witness: internal/tools/mate_messages.go | if hq.IsUnavailable(err) && (repeats || !unsent) { → if hq.IsUnavailable(err) && !unsent {
// witness: internal/tools/mate_messages.go | if repeats && hq.IsUnavailable(err) { → if false {
// witness: internal/tools/mate_messages.go | case refusal != "" && repeats: → case false:
// witness: internal/tools/mate_messages.go | if sent.Delivery == "" { → if false {
// witness: internal/tools/mate_messages.go | case "conflict/request_reused": → case "conflict/none":
func TestMessageMate_MMUnsure_ALostAnswerIsRepeatedUnderTheMessagesOwnID(t *testing.T) {
	t.Parallel()
	const kept = "0b0e7a52-3f0e-4c55-9d5e-2f4b7a1c9d10"
	const peers = `{"mates":[{"projectId":"p-shop","mateName":"Rhea","awake":true,"receives":true,"signedIn":true}],"unreached":[]}`
	type try struct {
		status int
		body   string
		err    error
	}
	receipt := func(delivery, name string) try {
		return try{status: http.StatusCreated, body: `{"id":"` + kept + `","chainId":"c","hop":1,"to":{"projectId":"p-shop","projectName":"","mateName":"` + name + `"},"delivery":"` + delivery + `"}`}
	}
	lost, unreached := try{status: http.StatusBadGateway}, try{err: syscall.ECONNREFUSED}
	for _, tc := range []struct {
		name, id, to        string
		peersDown, detailed bool
		tries               []try
		sends               int
		// asks is whether the answer names the sent id for a repeat.
		asks bool
		says string
	}{
		{name: "answered at once", to: "Rhea", tries: []try{receipt("now", "Rhea")}, sends: 1, detailed: true, says: "Sent to Rhea."},
		{name: "answered at the repeat", to: "Rhea", tries: []try{lost, receipt("now", "Rhea")}, sends: 2, detailed: true, says: "Sent to Rhea."},
		{name: "lost twice", to: "Rhea", tries: []try{lost, {err: syscall.ECONNRESET}}, sends: 2, asks: true},
		{name: "a repeat that never connected proves nothing of the first", to: "Rhea", tries: []try{lost, unreached}, sends: 2, asks: true},
		{name: "never reached", to: "Rhea", tries: []try{unreached, unreached}, sends: 2, says: "the message was not sent. Try once more"},
		{name: "sent again under its id", id: kept, to: "Rhea", tries: []try{receipt("now", "Rhea")}, sends: 1, detailed: true, says: "Sent to Rhea."},
		{name: "sent again, HQ still away", id: kept, to: "Rhea", tries: []try{unreached, unreached}, sends: 2, asks: true},
		{name: "sent again, the Mates unread", id: kept, to: "Rhea", peersDown: true, asks: true},
		{name: "sent again to a Mate no longer listed", id: kept, to: "p-gone", tries: []try{receipt("", "")}, sends: 1, says: "HQ holds the message, sent before."},
		{name: "the id holds another message", id: kept, to: "Rhea", tries: []try{{status: http.StatusConflict, body: `{"code":"conflict","reason":"request_reused"}`}}, sends: 1, says: "HQ already holds a message under this id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var ids []string
				client := previewTestHQ(t, func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet {
						if tc.peersDown {
							return previewTestRefusal(http.StatusBadGateway, ""), nil
						}
						return previewTestAnswer(peers), nil
					}
					var sent hq.MessageSend
					if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
						t.Error(err)
					}
					ids = append(ids, sent.ID)
					if len(ids) > len(tc.tries) {
						t.Fatalf("a send too many: %v", ids)
					}
					answer := tc.tries[len(ids)-1]
					if answer.err != nil {
						return nil, answer.err
					}
					return previewTestRefusal(answer.status, answer.body), nil
				}).Once()
				said := getResultText(t, messageMate(t.Context(), client, runtime.Info{}, MessageMateInput{To: tc.to, Words: "w", ID: tc.id}))
				if len(ids) != tc.sends {
					t.Fatalf("HQ got %d sends, want %d", len(ids), tc.sends)
				}
				id := tc.id
				for _, sent := range ids {
					if id == "" {
						id = sent
					}
					if sent == "" || sent != id {
						t.Errorf("sends went under %v, want one id %q", ids, tc.id)
					}
				}
				if !strings.Contains(said, tc.says) {
					t.Errorf("answer %s, want it to say %q", said, tc.says)
				}
				if tc.detailed && !strings.Contains(said, `"projectName":""`) {
					t.Errorf("detailed send lost its empty project name: %s", said)
				}
				var answer mateMessageUnconfirmed
				named := json.Unmarshal([]byte(said), &answer) == nil && answer.Message.ID == id && strings.Contains(answer.Note, "Send it again with id "+id)
				if named != tc.asks {
					t.Errorf("answer %s asks for a repeat under %s: %v, want %v", said, id, named, tc.asks)
				}
			})
		})
	}
}

// witness: internal/tools/mate_stands.go | case hq.LinkUpdate: → case "updating":
func TestMateMessages_MMUpdating_UpdateBeatsRunning(t *testing.T) {
	t.Parallel()
	line, note := receiverWords(t, `{"act":null,"link":"update","receives":true,"delivery":"on-wake","computer":{"project":"ACTIVE","containers":[{"status":"ACTIVE"}]}}`)
	if !strings.Contains(line, ": updating;") || !strings.Contains(note, "It is updating.") {
		t.Errorf("%q, %q", line, note)
	}
}

// witness: internal/tools/mate_stands.go | case platform.RunFailed: → case platform.RunEmpty:
func TestMateMessages_MMFailed_FailedComputerCanBeRestarted(t *testing.T) {
	t.Parallel()
	line, note := receiverWords(t, `{"act":null,"link":"update","receives":true,"delivery":"on-wake","computer":{"project":"ACTIVE","containers":[{"status":"CONTAINER_FAILED"}]}}`)
	if !strings.Contains(line, ": its computer failed;") || !strings.Contains(note, "A person can restart it on its page in Mate.") {
		t.Errorf("%q, %q", line, note)
	}
}

// witness: internal/tools/mate_messages.go | if sent.Delivery == "" { → if sent.ID == "" {
func TestMateMessages_MMReceipt_HeldReceiptNamesNoReceiver(t *testing.T) {
	t.Parallel()
	const receipt = `{"id":"m1","chainId":"c1","hop":1,"to":{"projectId":"p1"}}`
	var sent hq.SentMessage
	if err := json.Unmarshal([]byte(receipt), &sent); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(sent)
	if err != nil || string(raw) != `{"id":"m1","chainId":"c1","hop":1,"to":{"projectId":"p1","projectName":"","mateName":""},"delivery":""}` {
		t.Errorf("receipt %s, %v", raw, err)
	}
	if got := sentWords(sent); got != "HQ holds the message, sent before. It no longer lists that Mate as one you can ask, so when the Mate gets to it is not known. If it answers, the answer comes back to this conversation as a new message." {
		t.Error(got)
	}
}

// witness: internal/tools/mate_messages.go | to += " " + standing.condition → to += ""
func TestMateMessages_MMDelivery_AdviceFollowsWhatHQKnowsNow(t *testing.T) {
	t.Parallel()
	line, note := receiverWords(t, `{"act":null,"link":"up","receives":true,"signedIn":true,"delivery":"on-wake","computer":{"project":"ACTIVE","containers":[{"status":"STOPPED"}]}}`)
	if !strings.Contains(line, ": stopped;") || !strings.Contains(note, "A person must start it on its page in Mate.") {
		t.Errorf("stopped during reconnect grace: %q, %q", line, note)
	}
	line, note = receiverWords(t, `{"act":null,"link":"up","receives":true,"signedIn":true,"delivery":"on-wake","computer":{"project":"ACTIVE","containers":[{"status":"ACTIVE"}]}}`)
	if !strings.Contains(line, ": awake;") || !strings.Contains(note, "HQ holds the message until it can receive it.") {
		t.Errorf("during reconnect: %q, %q", line, note)
	}
	if _, note := receiverWords(t, `{"act":"stopping","link":"up","delivery":"now"}`); !strings.Contains(note, "A person must start it on its page in Mate.") || strings.Contains(note, "do not wait or poll") {
		t.Errorf("while being stopped: %q", note)
	}
	for _, tc := range []struct{ details, want string }{
		{`"delivery":"now"`, "do not wait or poll"},
		{`"delivery":"now","limit":{}`, "when that resets is not known"},
		{`"delivery":"on-sign-in"`, "once its owner signs in"},
	} {
		line, note := receiverWords(t, `{"act":"restarting","link":"up","awake":true,"receives":true,"computer":{"project":"ACTIVE","containers":[{"status":"STOPPED"}]},`+tc.details+`}`)
		if !strings.Contains(line, ": restarting;") || !strings.Contains(note, "It is restarting.") || !strings.Contains(note, tc.want) || strings.Contains(note, "HQ holds") {
			t.Errorf("%q, %q", line, note)
		}
	}
	for _, details := range []string{`"delivery":"on-sign-in"`, `"delivery":"now","limit":{}`, `"delivery":"now"`} {
		_, note := receiverWords(t, `{"act":"being_deleted","link":"up",`+details+`}`)
		if !strings.Contains(note, "It is being deleted.") || !strings.Contains(note, "Delivery is uncertain.") || strings.Contains(note, "Its answer comes back") {
			t.Errorf("%s during deletion gave %q", details, note)
		}
	}
	line, note = receiverWords(t, `{"act":"restarting","link":"down","delivery":"on-update"}`)
	if !strings.Contains(line, ": restarting;") || !strings.Contains(note, "It is restarting. HQ holds the message until it updates.") {
		t.Errorf("restart below the version floor gave %q and %q", line, note)
	}
}
